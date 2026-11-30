package metrics

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The containers kran jobs left in a runtime with memory of its own (SPEC
// §6.3): one a job created through kran's Docker proxy carries the
// kran.created_by label (a test database server left running for later
// jobs, a compose service), and it uses memory nobody books. kran counts
// each at the most it used since it started, at most its memory limit, so
// that admission and lending see it. Containers no kran job created (the
// machine's own services) are not counted so: their use is in the
// runtime's live reading, as before. The peak is what kran read (every
// docker stats, dockerStatsEvery) since the container started, kept across
// a daemon restart (persist.go): Docker reports no peak of its own on
// cgroup v2.

// othersInspectEvery is how often the start time of a known container is
// read again (a restart of the container begins a new life: its peak
// starts again; a restart of the daemon does not, persist.go).
const othersInspectEvery = 30 * time.Second

// A container at rest is booked by its use (SPEC §6.3): its creator has
// not run for othersSettle, its readings came at most othersSettleGap
// apart, and the most it used over othersSettle (its level) plus the
// margin (restBooking) stays under its peak. It is then booked at that,
// and says in Lends what of its peak lies above; together the resting
// containers give back Σ Lends less the two largest (lentOf). The first
// reading above its booking ends the rest.
const (
	// othersSettle: twice the 5 minutes a job's booking and an idle
	// reading are judged by; a server used again within it never rests
	// below that use.
	othersSettle = 10 * time.Minute
	// othersSettleGap: a longer gap between two readings (failed or
	// skipped stats reads) is no evidence of rest; the 10 minutes start
	// again.
	othersSettleGap = time.Minute
	// othersRestBucket: the readings of a quiet stretch are kept as the
	// most of each such bucket, so a container keeps at most about 21.
	othersRestBucket = 30 * time.Second
	// othersRestMargin is the least margin over the level: an idle database
	// server drifts by tens of MiB without waking.
	othersRestMargin = 256 << 20
)

// restBooking is what a container resting at level is booked at: the level
// and a quarter of it, at least othersRestMargin more.
func restBooking(level int64) int64 { return level + max(level/4, othersRestMargin) }

// restSpan is the most a container used in one othersRestBucket of a quiet
// stretch.
type restSpan struct {
	at time.Time // start of the bucket
	hi int64
}

type otherCtr struct {
	name      string // as the last stats read named it
	createdBy string // its kran.created_by label: the job that created it through kran's proxy
	kran      bool   // carries kran.ns: one of kran's own
	started   string // State.StartedAt
	limit     int64  // HostConfig.Memory; 0: none
	peak      int64  // the most read since it started
	used      int64  // what the last stats read showed
	statLimit int64  // the limit the last stats read showed (0: none)
	inspected time.Time
	seen      time.Time

	// Its rest (SPEC §6.3): quiet is when its current quiet stretch began
	// (zero: none), last its last reading, spans the most it used per
	// bucket within the last othersSettle of the stretch, and, while it
	// rests, level the level it rests at (it only falls).
	quiet time.Time
	last  time.Time
	spans []restSpan
	rests bool
	level int64
}

// bound is its peak, at most its memory limit (the one inspect read, else
// the one the last stats read showed): what it counts at when it does not
// rest.
func (o *otherCtr) bound() int64 {
	b := o.peak
	if lim := o.limit; lim > 0 && b > lim {
		b = lim
	} else if lim <= 0 && o.statLimit > 0 && b > o.statLimit {
		b = o.statLimit
	}
	return b
}

// unrest ends its quiet stretch and its rest: from now on it counts at its
// peak, and the 10 minutes start again at its next reading.
func (o *otherCtr) unrest() {
	o.quiet, o.spans, o.rests, o.level = time.Time{}, nil, false, 0
}

// observe folds one reading of mem at now into its rest: a gap, its
// creator running, or a reading above its rest booking ends the stretch;
// after othersSettle of quiet with room under its peak it rests at the
// most it used in that time; while it rests the level follows that most
// down, never up.
func (o *otherCtr) observe(mem int64, now time.Time, creatorRuns bool) {
	gap := !o.last.IsZero() && now.Sub(o.last) > othersSettleGap
	o.last = now
	if creatorRuns || gap || (o.rests && mem > restBooking(o.level)) {
		o.unrest()
	}
	if creatorRuns {
		return // in its creator's reading (countOthers)
	}
	if o.quiet.IsZero() {
		o.quiet = now
	}
	if n := len(o.spans); n > 0 && now.Sub(o.spans[n-1].at) < othersRestBucket {
		o.spans[n-1].hi = max(o.spans[n-1].hi, mem)
	} else {
		o.spans = append(o.spans, restSpan{at: now, hi: mem})
	}
	// A bucket counts while any part of it is within the last othersSettle.
	for len(o.spans) > 0 && now.Sub(o.spans[0].at) > othersSettle+othersRestBucket {
		o.spans = o.spans[1:]
	}
	top := int64(0)
	for _, b := range o.spans {
		top = max(top, b.hi)
	}
	switch {
	case o.rests:
		o.level = min(o.level, top)
	case now.Sub(o.quiet) >= othersSettle && restBooking(top) < o.bound():
		o.rests, o.level = true, top
	}
}

// trackOthers updates the runtime's other containers from one docker stats
// read and sums them (othersBooked, othersUsed).
func (d *dockerProbe) trackOthers(ctx context.Context, info DockerInfo, stats []dockerStat, now time.Time) {
	d.mu.Lock()
	d.loadOthers()
	var ask []string
	for _, s := range stats {
		if s.id == "" {
			continue
		}
		o := d.others[s.id]
		if o == nil || now.Sub(o.inspected) >= othersInspectEvery {
			ask = append(ask, s.id)
		}
	}
	d.mu.Unlock()
	var got map[string]otherCtr
	if len(ask) > 0 {
		out, err := d.p.run(ctx, 10*time.Second, info.Binary, hostArgs(info.Host, append([]string{"inspect", "--format",
			`{{.Id}}{{"\t"}}{{index .Config.Labels "kran.ns"}}{{"\t"}}{{.State.StartedAt}}{{"\t"}}{{.HostConfig.Memory}}{{"\t"}}{{index .Config.Labels "kran.created_by"}}`}, ask...)...)...)
		if ctx.Err() != nil {
			return
		}
		// A container that went between the two reads makes inspect fail
		// for it alone; the others are in its output all the same.
		_ = err
		got = parseOthersInspect(string(out))
	}
	active, running := d.activeJobs(), d.runningJobs()
	d.mu.Lock()
	d.adoptRestored(got)
	d.othersBooked, d.othersUsed, d.othersList = sumOthers(d.others, got, stats, now, active, running)
	d.othersLent = lentOf(d.othersList)
	d.othersAt = now
	d.settleRestored(stats)
	st := d.snapshotOthers()
	d.mu.Unlock()
	d.saveOthers(st, now)
}

// lentOf is what the containers at rest of a count give back together
// (RuntimeMetrics.OthersLent): Σ Lends less the two largest, the room kept
// for servers waking before a reading shows it (SPEC §6.3). Wakes come
// together: the jobs placed on that room are the ones whose tests wake the
// servers, and a gate starts its lanes at once.
func lentOf(list []proto.OtherContainer) int64 {
	var sum, first, second int64
	for _, o := range list {
		sum += o.Lends
		switch {
		case o.Lends > first:
			first, second = o.Lends, first
		case o.Lends > second:
			second = o.Lends
		}
	}
	return sum - first - second
}

// sumOthers folds one stats read (and what inspect said, by ID) into the
// known containers, forgets those no longer listed, and returns what
// countOthers counts of them.
func sumOthers(known map[string]*otherCtr, inspected map[string]otherCtr, stats []dockerStat, now time.Time, active, running map[string]bool) (booked, used int64, list []proto.OtherContainer) {
	for id, c := range inspected {
		o := known[id]
		if o == nil || o.started != c.started {
			o = &otherCtr{} // new, or started again: a new life
			known[id] = o
		}
		o.kran, o.started, o.limit, o.createdBy, o.inspected = c.kran, c.started, c.limit, c.createdBy, now
	}
	for _, s := range stats {
		o := known[s.id]
		if o == nil {
			continue // not inspected yet: counted from the next read on
		}
		o.seen = now
		o.peak = max(o.peak, s.mem)
		o.name, o.used, o.statLimit = s.name, s.mem, s.limit
		if !o.kran && o.createdBy != "" {
			o.observe(s.mem, now, active[o.createdBy] || running[o.createdBy])
		}
	}
	booked, used, list = countOthers(known, now, active, running)
	for id, o := range known {
		if !o.seen.Equal(now) && now.Sub(o.seen) > othersInspectEvery {
			delete(known, id)
		}
	}
	return booked, used, list
}

// countOthers returns Σ min(peak, limit) and Σ use of the known containers
// the stats read at at showed that are not kran's. A container whose
// creator is among the active jobs keeps its peak but is not counted: it is
// in its creator's reading and booked with it (SPEC §6.3), and from the
// creator's end on it counts at its peak again. The probe counts again
// between stats reads (recountOthers), so a creator's end is seen within a
// probe tick, also while a stressed machine reads stats only every 30 s.
// A container at rest (otherCtr.observe) says in Lends what of its count
// lies above its booking; a creator seen running ends its rest.
func countOthers(known map[string]*otherCtr, at time.Time, active, running map[string]bool) (booked, used int64, list []proto.OtherContainer) {
	for _, o := range known {
		if !o.seen.Equal(at) {
			continue
		}
		if o.kran || o.createdBy == "" {
			// kran's own, or one no kran job created (the machine's own
			// services): its use is in the runtime's live reading, as it
			// always was; its kept peak, which only rises until it
			// restarts, would take room from every job there, the held
			// class's too (review, OOM round 2).
			continue
		}
		if active[o.createdBy] {
			o.unrest()
			continue // its creator's reading, booked with it
		}
		if running[o.createdBy] {
			// Its creator runs but does not read it (an older supervisor, or
			// a lapsed reading): counted at its peak, and never at rest.
			o.unrest()
		}
		b := o.bound()
		var lends int64
		if o.rests {
			lends = max(0, b-max(restBooking(o.level), o.used))
		}
		booked += b
		used += o.used
		list = append(list, proto.OtherContainer{Name: o.name, Counted: b, Used: o.used, CreatedBy: o.createdBy, Lends: lends})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Counted != list[j].Counted {
			return list[i].Counted > list[j].Counted
		}
		return list[i].Name < list[j].Name
	})
	return booked, used, list
}

// recountOthers counts the containers of the last stats read again with
// the jobs active now (countOthers), between stats reads.
func (d *dockerProbe) recountOthers() {
	active, running := d.activeJobs(), d.runningJobs()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.othersAt.IsZero() {
		return
	}
	d.othersBooked, d.othersUsed, d.othersList = countOthers(d.others, d.othersAt, active, running)
	d.othersLent = lentOf(d.othersList)
}

// activeJobs is the set Options.ActiveJobs lists (nil: none).
func (d *dockerProbe) activeJobs() map[string]bool { return jobSet(d.p.opts.ActiveJobs) }

// runningJobs is the set Options.RunningJobs lists (nil: none).
func (d *dockerProbe) runningJobs() map[string]bool { return jobSet(d.p.opts.RunningJobs) }

func jobSet(f func() []string) map[string]bool {
	if f == nil {
		return nil
	}
	ids := f()
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// parseOthersInspect parses docker inspect lines
// "ID\tkran.ns\tStartedAt\tMemory[\tkran.created_by]".
func parseOthersInspect(s string) map[string]otherCtr {
	out := map[string]otherCtr{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 4 || f[0] == "" {
			continue
		}
		by := ""
		if len(f) > 4 && strings.TrimSpace(f[4]) != "<no value>" {
			by = strings.TrimSpace(f[4])
		}
		lim, _ := strconv.ParseInt(strings.TrimSpace(f[3]), 10, 64)
		ns := strings.TrimSpace(f[1])
		out[f[0]] = otherCtr{kran: ns != "" && ns != "<no value>", started: strings.TrimSpace(f[2]), limit: lim, createdBy: by}
	}
	return out
}
