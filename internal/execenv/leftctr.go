package execenv

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Containers jobs leave behind (SPEC §6.8): a container a job creates
// through kran's Docker proxy carries kran.created_by and outlives its job
// unless the job removes it; kran removes none by itself. The node reads
// them now and then and names those whose creator ended more than
// proto.LeftAfter ago, with what they hold and whether they look kept on
// purpose (proto.KeptOnPurpose), so `kran doctor` can name them and `kran
// trim --left-containers` can remove the ones left behind (lefttrim.go).

const (
	// leftReadEvery: how often the reaper reads them again.
	leftReadEvery = 10 * time.Minute
	// leftBudget bounds one read of them all; leftReadMax one container's.
	leftBudget  = 20 * time.Second
	leftReadMax = 2 * time.Second
)

type leftState struct {
	mu   sync.Mutex
	at   time.Time // the last read, also a failed one
	list []proto.LeftContainer
	// stuck: what the engine said when the node last could not stop a
	// container (by its ID), kept while the container exists.
	stuck map[string]string
	// touched: when each container was last used, from the engine's
	// events (lefttouch.go); eventsAt the last event read.
	touched     map[string]time.Time
	eventsAt    time.Time
	touchLoaded bool
	touchDirty  bool
	touchSaved  time.Time
	health      map[string]string // a container's health check command line, as learned (leftlearn.go)
	// lastID and lastAction name the last event read (eventsAt's).
	lastID, lastAction string
	// pending: execs not yet told from the engine's own health check, by
	// container and command, each at its latest stamp; asked: lookups
	// queued or running; healthRetry: when a failed lookup may run again;
	// learnQ: the learner's queue (leftlearn.go).
	pending     map[string]map[string]time.Time
	asked       map[string]bool
	healthRetry map[string]time.Time
	learnQ      chan string
	onLearned   func(id string) // tests: after a lookup
	// subscribed: a stream is open (the engine answered 200) since
	// followAt; only its first event makes the node listening.
	subscribed bool
	followAt   time.Time
	onFollow   func()                // tests: after the engine answered a follow
	onSave     func()                // tests: at the record's write
	listEnded  map[string]time.Time  // when the creator of each listed container ended, by its short ID
	recent     []proto.LeftContainer // foreground containers still running after their job ended
	// listening: the node follows the engine's events now and the span
	// before was either heard whole or kept as a gap (leftheard.go); while
	// false, deafFrom is when it stopped (zero: not known). gaps are the
	// spans it did not hear, oldest first. The zero value is "not
	// listening since a time not known": nothing is taken as unused.
	listening bool
	deafFrom  time.Time
	gaps      []listenGap
	onHeard   func() // tests: after heard
}

// ctrInspect is the part of GET /containers/{id}/json kran reads of a
// container a job created: never its environment or command.
type ctrInspect struct {
	ID      string    `json:"Id"`
	Name    string    `json:"Name"`
	Created time.Time `json:"Created"`
	Config  struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Status    string    `json:"Status"`
		Running   bool      `json:"Running"`
		Pid       int       `json:"Pid"`
		StartedAt time.Time `json:"StartedAt"`
	} `json:"State"`
	HostConfig struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct {
			NetworkID string `json:"NetworkID"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type string `json:"Type"`
		Name string `json:"Name"`
	} `json:"Mounts"`
	ExecIDs []string `json:"ExecIDs"`
}

func (d *dockerAPI) inspect(ctx context.Context, id string) (ctrInspect, error) {
	var c ctrInspect
	err := d.get(ctx, "/containers/"+url.PathEscape(id)+"/json", &c)
	return c, err
}

// leftCtr is one container a job created whose creator ended, as scanLeft
// read it.
type leftCtr struct {
	proto.LeftContainer
	in       ctrInspect
	ended    time.Time // when its creator ended; with EndedBound its creation
	endKnown bool
	// foreground: its creator attached to it (the job's attach record):
	// it was the job's foreground work and was meant to end with it.
	foreground bool
}

// creatorEnd says what the node knows of job id, the creator of a
// container: running (a job of this node that has not ended, or whose
// supervisor still runs), or ended at end (its status was written then),
// or unknown (no job dir here: pruned after a week, or never this
// node's; also a job dir without a status and without a supervisor).
func (m *manager) creatorEnd(id string) (end time.Time, known, running bool) {
	if validJobID(id) != nil {
		return time.Time{}, false, false
	}
	m.jobsMu.Lock()
	js := m.jobs[id]
	m.jobsMu.Unlock()
	if js != nil && !js.isDone() {
		return time.Time{}, false, true
	}
	dir := m.l.job(id)
	if _, err := os.Stat(filepath.Join(dir, fileSpec)); err != nil {
		return time.Time{}, false, false
	}
	if fi, err := os.Stat(filepath.Join(dir, fileStatus)); err == nil {
		return fi.ModTime(), true, false
	}
	if supervisorAlive(dir) {
		return time.Time{}, false, true
	}
	return time.Time{}, false, false
}

// scanLeft lists the containers jobs created through kran's proxy whose
// creators are not running here, with when the creator ended (or the
// container's age for a bound), what each holds and whether it is kept on
// purpose. Running creators' containers are not listed: they are that
// job's.
func (m *manager) scanLeft(ctx context.Context, api *dockerAPI, now time.Time) ([]leftCtr, map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, leftBudget)
	defer cancel()
	cs, err := api.containers(ctx, createdByLabel)
	if err != nil {
		return nil, nil, err
	}
	listed := make(map[string]bool, len(cs))
	records := map[string]attaches{} // each job's attach record, read once
	var out []leftCtr
	for _, c := range cs {
		listed[c.ID] = true
		job := c.Labels[createdByLabel]
		if job == "" {
			continue
		}
		// Its health command, learned before its exec events need it, and
		// again here after a failed lookup's wait (leftlearn.go).
		m.lc.mu.Lock()
		m.askHealthLocked(c.ID, now)
		m.lc.mu.Unlock()
		if _, mine := c.Labels["kran.ns"]; mine {
			continue // kran's own container: the reaper's
		}
		end, known, running := m.creatorEnd(job)
		if running {
			continue
		}
		rctx, rcancel := context.WithTimeout(ctx, leftReadMax)
		in, err := api.inspect(rctx, c.ID)
		rcancel()
		if err != nil {
			continue // gone between the list and the read, or slow: next time
		}
		lc := leftCtr{in: in, ended: end, endKnown: known}
		if !known {
			lc.ended, lc.EndedBound = in.Created, true
		}
		lc.Name = strings.TrimPrefix(in.Name, "/")
		lc.ID = shortID(in.ID)
		lc.CreatedBy = job
		lc.EndedS = int64(max(0, now.Sub(lc.ended)) / time.Second)
		lc.State = in.State.Status
		lc.Kept = proto.KeptOnPurpose(in.HostConfig.RestartPolicy.Name, in.Config.Labels)
		if known {
			var exit proto.Exit
			if readJSON(filepath.Join(m.l.job(job), fileStatus), &exit) == nil {
				lc.CreatorState = string(exit.State)
			}
			a, ok := records[job]
			if !ok { // once per job and scan, not per container
				b, _ := readAttachRecord(filepath.Join(m.l.job(job), attachFile))
				a = parseAttaches(b)
				records[job] = a
			}
			lc.foreground = a.attached(in.ID, strings.TrimPrefix(in.Name, "/"))
		}
		if in.State.Running {
			rctx, rcancel := context.WithTimeout(ctx, leftReadMax)
			if st, err := api.stats(rctx, in.ID); err == nil {
				lc.Held = st.need
			}
			rcancel()
		}
		out = append(out, lc)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].EndedS != out[j].EndedS {
			return out[i].EndedS > out[j].EndedS
		}
		return out[i].Name < out[j].Name
	})
	return out, listed, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// readLeftContainers is the reaper's step: every leftReadEvery it reads the
// containers jobs left and keeps those whose creator ended more than
// proto.LeftAfter ago for the node's status. A failed read keeps the last
// list.
func (m *manager) readLeftContainers(ctx context.Context) {
	dk, _ := m.docker()
	if dk == nil || dk.api == nil {
		return
	}
	now := m.now()
	m.lc.mu.Lock()
	due := m.lc.at.IsZero() || now.Sub(m.lc.at) >= leftReadEvery
	if due {
		m.lc.at = now // a failed read waits its turn too
	}
	m.lc.mu.Unlock()
	if !due {
		return
	}
	got, listed, err := m.scanLeft(ctx, dk.api, now)
	if err != nil {
		m.logf("reaper: cannot list the containers jobs created: %v", err)
		return
	}
	m.setLeft(got, now)
	m.lc.mu.Lock()
	m.pruneTouches(listed, now)
	m.lc.mu.Unlock()
}

// setLeft keeps, of a scan, the containers past proto.LeftAfter, and the
// stuck notes of those that still exist.
func (m *manager) setLeft(got []leftCtr, now time.Time) {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	exists := map[string]bool{}
	ended := map[string]time.Time{}
	var list, recent []proto.LeftContainer
	for _, c := range got {
		exists[c.in.ID] = true
		c.Stuck = m.lc.stuck[c.in.ID]
		if now.Sub(c.ended) <= proto.LeftAfter {
			// Its job ended less than a day ago: named at once only when it
			// was the job's foreground work (the job attached to it), still
			// runs and nothing keeps it on purpose (jobctrend.go). A server
			// the job started detached waits the day like any other (review
			// F-2); in a field of its own, which an older origin ignores
			// (F-6).
			if c.endKnown && c.foreground && c.in.State.Running && c.Kept == "" {
				c.Recent = true
				recent = append(recent, c.LeftContainer)
			}
			continue
		}
		ended[c.ID] = c.ended
		list = append(list, c.LeftContainer)
	}
	m.lc.recent = recent
	for id := range m.lc.stuck {
		if !exists[id] {
			delete(m.lc.stuck, id)
		}
	}
	m.lc.list, m.lc.listEnded = list, ended
}

// leftStatus is the list for the node's status (proto.Runtime.LeftContainers).
// Unheard is said as of now, not as of the last scan (review N1): a node
// that follows the events again says so at once.
func (m *manager) leftStatus() []proto.LeftContainer {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	out := append([]proto.LeftContainer(nil), m.lc.list...)
	now := m.now()
	for i := range out {
		out[i].Unheard = ""
		if end, ok := m.lc.listEnded[out[i].ID]; ok && out[i].Kept == "" && !out[i].Recent {
			out[i].Unheard = m.unheardWhyLocked(end, now, proto.LeftAfter)
		}
	}
	return out
}

// leftScanSoon makes the next reaper pass read the containers jobs left: a
// job just ended, and a container of it that still runs is named at once.
func (m *manager) leftScanSoon() {
	m.lc.mu.Lock()
	m.lc.at = time.Time{}
	m.lc.mu.Unlock()
}

// recentStatus is the foreground containers that still run after their job
// ended (proto.Runtime.RecentContainers).
func (m *manager) recentStatus() []proto.LeftContainer {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	return append([]proto.LeftContainer(nil), m.lc.recent...)
}
