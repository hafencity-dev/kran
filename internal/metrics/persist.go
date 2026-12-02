package metrics

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// What survives a daemon restart (SPEC §6.3): the peak, the recent
// behaviour and the rest of each container a kran job created. Docker
// reports no peak of its own, so without this a restart (an upgrade) would
// count every such container at what it holds until it peaked again, and a
// node could be booked over.
//
// The state is a small file in the daemon's state directory, written
// atomically when what a container counts at changes (its peak, its rest and
// its level, the start of its stretch of readings, the most of a bucket) and
// otherwise at most once a minute, for the containers the last stats read
// showed, at most othersStateCap of them (the largest peaks). It is read once
// at start. An entry is used only for the container it was written for: the
// same ID and the same StartedAt and creator; any other is dropped, and so is
// one whose container the first stats read does not list. A file that cannot
// be read or parsed is ignored (and logged); the containers then count from
// what they hold, as new ones.
//
// The file stays readable by older builds, so a node that goes back to one
// keeps its peaks: they ignore a file of any other version and write their
// own low peaks over it. So the version stays othersStateVer, what is new is
// added beside the old fields (which an older build skips), and no field
// changes its name or type. The file says what its figures count
// (savedState.Measure): of one without that mark, an older build's, only the
// peaks are taken: they counted page cache, so they are never below what the
// containers held, while its readings and rests are of that other measure.
const (
	othersStateFile  = "others-peaks.json"
	othersStateCap   = 256
	othersStateEvery = time.Minute
	othersStateVer   = 1
	// othersMeasure marks this build's file: its figures are of what the
	// containers hold (savedCtr.Split says where the engine told it apart).
	othersMeasure = "held"
)

type savedCtr struct {
	Started   string      `json:"started"`
	CreatedBy string      `json:"created_by"`
	Peak      int64       `json:"peak"`
	Used      int64       `json:"used"`
	Split     bool        `json:"split,omitempty"`
	Since     time.Time   `json:"since"`
	Last      time.Time   `json:"last"`
	Spans     []savedSpan `json:"spans,omitempty"`
	Rests     bool        `json:"rests,omitempty"`
	Level     int64       `json:"level,omitempty"`
	// Carried: Peak is an older kran's; HeldPeak the most this build read
	// the container hold since (SPEC §6.3). Added beside the old fields:
	// an older build skips them. A peak saved without HeldPeak is carried,
	// whatever the file's mark (adoptRestored).
	Carried  bool  `json:"carried,omitempty"`
	HeldPeak int64 `json:"held_peak,omitempty"`
}

type savedSpan struct {
	At time.Time `json:"at"`
	Hi int64     `json:"hi"`
}

type savedState struct {
	Version    int                 `json:"version"`
	Measure    string              `json:"measure,omitempty"` // othersMeasure; absent: an older build wrote it
	Containers map[string]savedCtr `json:"containers"`
}

func (d *dockerProbe) statePath() string {
	if d.p.opts.StateDir == "" {
		return ""
	}
	return filepath.Join(d.p.opts.StateDir, othersStateFile)
}

// loadOthers reads the file once, at the first stats read.
func (d *dockerProbe) loadOthers() {
	if d.restoreDone {
		return
	}
	d.restoreDone = true
	path := d.statePath()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			d.p.logf("metrics: ignoring %s: %v", path, err)
		}
		return
	}
	var st savedState
	if err := json.Unmarshal(b, &st); err != nil || st.Version != othersStateVer {
		if err == nil {
			err = os.ErrInvalid
		}
		d.p.logf("metrics: ignoring %s: unreadable (%v)", path, err)
		return
	}
	if st.Measure != othersMeasure {
		for id, c := range st.Containers {
			st.Containers[id] = savedCtr{Started: c.Started, CreatedBy: c.CreatedBy, Peak: c.Peak, Carried: true}
		}
		d.p.logf("metrics: %s is an older kran's: its peaks are kept (they counted page cache), its readings are not", path)
		d.restored = st.Containers
		return
	}
	d.restored = st.Containers
	d.saved = b
}

// adoptRestored gives the containers inspect just named, which the probe
// does not know yet, what the file kept of them. Called with d.mu held.
func (d *dockerProbe) adoptRestored(got map[string]otherCtr) {
	for id, c := range got {
		if d.others[id] != nil {
			continue
		}
		s, ok := d.restored[id]
		if !ok || c.kran || c.createdBy == "" || s.Started != c.started || s.CreatedBy != c.createdBy || s.Peak <= 0 {
			continue
		}
		o := &otherCtr{started: c.started, createdBy: c.createdBy, peak: s.Peak, used: s.Used, split: s.Split, since: s.Since, readAt: s.Last, rests: s.Rests, level: s.Level,
			carried: s.Carried, heldPeak: s.HeldPeak}
		if s.HeldPeak <= 0 {
			// Every peak this build saves has held_peak; one without it was
			// saved by an earlier build, also one with the measure mark:
			// 79133c2 took over 289's page-cache peaks and saved them again
			// as its own (review F2). Carried, re-measured from now.
			o.carried = true
		}
		for _, sp := range s.Spans {
			o.spans = append(o.spans, span{at: sp.At, hi: sp.Hi})
		}
		if o.rests && o.level <= 0 {
			o.forget()
		}
		d.others[id] = o
	}
}

// settleRestored drops the restored entries that are used up or gone: the
// container is known now, or the stats read does not list it. One listed
// but not inspected (a failed read) waits for the next read. d.mu held.
func (d *dockerProbe) settleRestored(stats []dockerStat) {
	if len(d.restored) == 0 {
		return
	}
	listed := make(map[string]bool, len(stats))
	for _, s := range stats {
		listed[s.id] = true
	}
	for id := range d.restored {
		if d.others[id] != nil || !listed[id] {
			delete(d.restored, id)
		}
	}
}

// snapshotOthers is the state to write now: the known containers kran's
// jobs created, and the restored ones still waiting for an inspect. d.mu
// held.
func (d *dockerProbe) snapshotOthers() savedState {
	st := savedState{Version: othersStateVer, Measure: othersMeasure, Containers: map[string]savedCtr{}}
	for id, s := range d.restored {
		st.Containers[id] = s
	}
	for id, o := range d.others {
		if o.kran || o.createdBy == "" || o.peak <= 0 || o.started == "" {
			continue
		}
		s := savedCtr{Started: o.started, CreatedBy: o.createdBy, Peak: o.peak, Used: o.used, Split: o.split, Since: o.since, Last: o.readAt, Rests: o.rests, Level: o.level,
			Carried: o.carried, HeldPeak: o.heldPeak}
		for _, sp := range o.spans {
			s.Spans = append(s.Spans, savedSpan{At: sp.at, Hi: sp.hi})
		}
		st.Containers[id] = s
	}
	if len(st.Containers) > othersStateCap {
		ids := make([]string, 0, len(st.Containers))
		for id := range st.Containers {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			a, b := st.Containers[ids[i]], st.Containers[ids[j]]
			if a.Peak != b.Peak {
				return a.Peak > b.Peak
			}
			return ids[i] < ids[j]
		})
		for _, id := range ids[othersStateCap:] {
			delete(st.Containers, id)
		}
	}
	return st
}

// stateKey is what the count depends on: the peak, the rest, the start of
// the stretch of readings and the most of each bucket of it; only a repeated
// reading below its bucket's most, and the last reading and its time, are
// left out, so a restart never finds less than the daemon knew (review).
func stateKey(st savedState) string {
	ids := make([]string, 0, len(st.Containers))
	for id := range st.Containers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var b []byte
	for _, id := range ids {
		c := st.Containers[id]
		k, _ := json.Marshal([]any{id, c.Started, c.Peak, c.Split, c.Rests, c.Level, c.Since, c.Spans, c.Carried, c.HeldPeak})
		b = append(b, k...)
	}
	return string(b)
}

// saveOthers writes st when what it counts at changed, else once a minute.
// No lock is held: it is file I/O.
func (d *dockerProbe) saveOthers(st savedState, now time.Time) {
	path := d.statePath()
	if path == "" {
		return
	}
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	key := stateKey(st)
	if key == d.savedKey && now.Sub(d.savedAt) < othersStateEvery {
		return
	}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	if string(b) == string(d.saved) {
		return
	}
	if err := writeFileAtomic(path, b); err != nil {
		d.p.logOnce("others-state", "metrics: cannot save %s: %v", path, err)
		return
	}
	d.saved, d.savedKey, d.savedAt = b, key, now
}

func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
