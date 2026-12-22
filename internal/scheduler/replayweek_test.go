package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/estimate"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/replay"
)

// TestReplayWeekPlacement places the jobs of a recorded history
// (KRAN_REPLAY_DB=<kran.db>) with the real scheduler and the real estimator
// on a model of the machines that ran them (KRAN_REPLAY_NODES=<`kran status
// --json`>), and reports what the jobs and their waves waited and took. Two
// builds replayed on the same record compare a change; the figures are the
// model's, not a promise.
//
// The model: a job needs the time it took, corrected by how fast its machine
// is (learned from the same record), and the CPUs and memory it used;
// a machine whose jobs want more CPUs than it has runs all of them slower.
// Arrivals are the record's (a faster mesh would in truth get more jobs).
func TestReplayWeekPlacement(t *testing.T) {
	path, nodesPath := os.Getenv(replay.Env), os.Getenv("KRAN_REPLAY_NODES")
	if path == "" || nodesPath == "" {
		t.Skip("set " + replay.Env + " to a kran.db and KRAN_REPLAY_NODES to a `kran status --json`")
	}
	b, err := os.ReadFile(nodesPath)
	if err != nil {
		t.Fatal(err)
	}
	var status struct {
		Nodes []proto.NodeState `json:"nodes"`
	}
	if err := json.Unmarshal(b, &status); err != nil {
		t.Fatal(err)
	}
	jobs, err := replay.Load(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	hours := 8.0
	if v := os.Getenv("KRAN_REPLAY_HOURS"); v != "" {
		fmt.Sscan(v, &hours)
	}
	starts := strings.Split(os.Getenv("KRAN_REPLAY_FROM"), ",") // RFC 3339, comma separated
	// How long a command takes on each machine relative to the origin, by
	// the whole record.
	origin := jobs[0].Origin
	byEnd := make([]*proto.Job, len(jobs))
	for i := range jobs {
		byEnd[i] = &jobs[i]
	}
	sort.SliceStable(byEnd, func(a, b int) bool { return byEnd[a].EndedAt.Before(byEnd[b].EndedAt) })
	whole := estimate.NewWithOptions(nil, estimate.Options{Self: origin})
	for _, j := range byEnd {
		whole.Observe(j)
	}
	speeds := map[string]float64{}
	for _, n := range status.Nodes {
		speeds[n.Info.Name] = whole.Speed("", n.Info.Name)
	}
	var wg sync.WaitGroup
	out := make([]string, len(starts))
	for i, s := range starts {
		from, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatalf("KRAN_REPLAY_FROM: %v", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := newWeekReplay(origin, speeds, status.Nodes, jobs, from, from.Add(time.Duration(hours*float64(time.Hour))))
			out[i] = r.run()
		}()
	}
	wg.Wait()
	for i := range out {
		t.Logf("%s, %g h\n%s", starts[i], hours, out[i])
	}
}

// replayMacIdle is the share of its memory a Mac in use has for jobs while
// none runs; a Linux machine has its capacity.
const replayMacIdle = 0.42

func envFloat(name string, def float64) float64 {
	if v, err := strconv.ParseFloat(os.Getenv(name), 64); err == nil {
		return v
	}
	return def
}

const (
	replayTick = 4 * time.Second
	// replayBeside: CPU a job's test database uses beside it, which its own
	// usage does not show (on mariuspc the host was 1.5 times as busy as
	// its jobs' own CPU time says).
	replayBeside = 0.5
)

type weekJob struct {
	rec      *proto.Job
	id       string
	arrive   time.Time
	tk       Ticket
	node     string
	placedAt time.Time
	startAt  time.Time
	endAt    time.Time
	left     float64 // seconds of work left on a quiet machine of speed 1
	cores    float64
	own      float64 // of them, what its usage shows
	mem      int64
}

type weekReplay struct {
	origin   string
	speeds   map[string]float64
	clk      *fakeClock
	s        *sched
	est      estimate.Estimator
	nodes    []proto.NodeState
	until    time.Time
	arrivals []*weekJob
	queued   []*weekJob
	running  map[string]*weekJob
	done     []*weekJob
	busy     map[string]float64 // CPU seconds wanted per node, at most its size
	up       func(node string, at time.Time) bool
	waiting  time.Duration
	failed   int
	reasons  []string // samples of why jobs waited
}

func newWeekReplay(origin string, speeds map[string]float64, nodes []proto.NodeState, jobs []proto.Job, from, to time.Time) *weekReplay {
	r := &weekReplay{origin: origin, speeds: speeds, clk: &fakeClock{from}, until: to, running: map[string]*weekJob{}, busy: map[string]float64{}}
	scores, repos := map[string]float64{}, map[string]bool{}
	for i := range jobs {
		repos[jobs[i].Spec.Workspace.RepoID] = true
	}
	for _, n := range nodes {
		n.Allocated, n.Running, n.AllocatedJobs, n.Guests, n.HoldInUse, n.Booked, n.BookedByAsk = proto.Resources{}, 0, nil, nil, nil, nil, nil
		n.Status, n.Accepts, n.Reason, n.DrainedBy = proto.NodeOnline, true, "", ""
		n.Metrics.MemPressure, n.Metrics.MemPressureLevel, n.Metrics.IOPressure, n.Metrics.CPUPressure = 0, "", 0, 0
		n.Metrics.MemCompressed = nil
		if n.IOGate != nil {
			n.IOGate = nil
		}
		if n.Slots != nil {
			// The machine may open as many workspaces as it has per repo.
			sl := *n.Slots
			sl.Repos = nil
			for repo := range repos {
				for _, rt := range n.Info.Runtimes {
					if rt.SlotLoc != "" {
						sl.Repos = append(sl.Repos, proto.RepoSlots{Repo: repo, Loc: rt.SlotLoc, Max: sl.PerRepo})
					}
				}
			}
			n.Slots = &sl
		}
		if n.AcceptRule != nil && os.Getenv("KRAN_REPLAY_NO_HOLD") != "" {
			a := *n.AcceptRule
			a.Hold = nil
			n.AcceptRule = &a
		}
		rts := append([]proto.Runtime(nil), n.Info.Runtimes...)
		for i := range rts {
			rts[i].Caches, rts[i].Available, rts[i].Reason = nil, rts[i].Available || rts[i].Kind == proto.RuntimeContainer, ""
		}
		n.Info.Runtimes = rts
		// What-ifs: more CPUs to book than the machine has, more memory.
		if f := envFloat("KRAN_REPLAY_CPU_BOOK", 1); f != 1 {
			n.Capacity.CPUs *= f
			for i := range rts {
				if rts[i].Kind == proto.RuntimeContainer && n.Info.OS == "darwin" {
					rts[i].CPUs = int(float64(rts[i].CPUs) * f)
				}
			}
		}
		scores[n.Info.Name] = n.Info.SingleCoreScore
		r.nodes = append(r.nodes, n)
	}
	r.est = estimate.NewWithOptions(nil, estimate.Options{Self: origin, Score: func(n string) float64 { return scores[n] }})
	r.s = New(Options{Origin: origin, Now: r.clk.Now, Speed: r.est.Speed}).(*sched)

	// The estimator knows what the record had taught it by then.
	var before []*proto.Job
	placed := map[string][]time.Time{}
	var allPlaced []time.Time
	for i := range jobs {
		j := &jobs[i]
		if !j.EndedAt.IsZero() && j.EndedAt.Before(from) {
			before = append(before, j)
		}
		if !j.PlacedAt.IsZero() {
			placed[j.Node] = append(placed[j.Node], j.PlacedAt)
			allPlaced = append(allPlaced, j.PlacedAt)
		}
		remote := !j.Local && j.Node != origin && !j.Spec.Req.OriginOnly && j.Spec.Req.Prefer != proto.PreferLocal && speeds[j.Node] > 0
		ran := (j.State == proto.JobSucceeded || j.State == proto.JobFailed) && !j.RunningAt.IsZero() && j.Usage.WallSeconds > 0
		if !remote || !ran || j.QueuedAt.Before(from) || !j.QueuedAt.Before(to) {
			continue
		}
		w := &weekJob{rec: j, id: j.Spec.ID, arrive: j.QueuedAt, left: j.Usage.WallSeconds / speeds[j.Node], mem: j.Usage.PeakMem}
		w.own = math.Max(0.05, j.Usage.CPUSeconds/j.Usage.WallSeconds)
		w.cores = w.own
		if j.Spec.Labels["ws"] == "db-tests" {
			w.cores += w.own * replayBeside
		}
		r.arrivals = append(r.arrivals, w)
	}
	sort.SliceStable(before, func(a, b int) bool { return before[a].EndedAt.Before(before[b].EndedAt) })
	for _, j := range before {
		r.est.Observe(j)
	}
	// A machine the record sent nothing to for an hour and a half while it
	// sent others plenty was off, drained or full.
	for _, v := range placed {
		sort.Slice(v, func(a, b int) bool { return v[a].Before(v[b]) })
	}
	sort.Slice(allPlaced, func(a, b int) bool { return allPlaced[a].Before(allPlaced[b]) })
	count := func(v []time.Time, a, b time.Time) int {
		lo := sort.Search(len(v), func(i int) bool { return !v[i].Before(a) })
		hi := sort.Search(len(v), func(i int) bool { return !v[i].Before(b) })
		return hi - lo
	}
	r.up = func(node string, at time.Time) bool {
		a, b := at.Add(-45*time.Minute), at.Add(45*time.Minute)
		return node == origin || count(placed[node], a, b) > 0 || count(allPlaced, a, b) < 300
	}
	return r
}

func (r *weekReplay) demand(node string) float64 {
	d := 0.5
	for _, j := range r.running {
		if j.node == node && !j.startAt.After(r.clk.t) {
			d += j.cores
		}
	}
	return d
}

// slowdown is what a job loses on a machine whose jobs want ratio times its
// CPUs: measured on the record, 1.03 at a run queue of twice the cores, 1.16
// at three; past its CPUs the jobs share them.
func replaySlowdown(ratio float64) float64 {
	return math.Max(1, ratio) * (1 + 0.1*math.Min(1, ratio)*math.Min(1, ratio))
}

func (r *weekReplay) advance(to time.Time) {
	dt := to.Sub(r.clk.t).Seconds()
	if dt <= 0 {
		return
	}
	if len(r.queued) > 0 {
		r.waiting += to.Sub(r.clk.t)
	}
	for i := range r.nodes {
		name, cpus := r.nodes[i].Info.Name, float64(r.nodes[i].Info.CPUs)
		d := r.demand(name)
		slow := replaySlowdown(d/cpus) * r.speeds[name]
		r.busy[name] += math.Min(d, cpus) * dt
		for _, j := range r.running {
			if j.node != name || j.startAt.After(to) || !j.endAt.IsZero() {
				continue
			}
			on := math.Min(dt, to.Sub(j.startAt).Seconds())
			j.left -= on / slow
			if j.left <= 0 {
				j.endAt = to.Add(time.Duration(j.left * slow * float64(time.Second)))
			}
		}
	}
	r.clk.t = to
}

func (r *weekReplay) finish() {
	var ended []*weekJob
	for _, j := range r.running {
		if !j.endAt.IsZero() {
			ended = append(ended, j)
		}
	}
	sort.Slice(ended, func(a, b int) bool { return ended[a].id < ended[b].id })
	for _, j := range ended {
		delete(r.running, j.id)
		r.done = append(r.done, j)
		wall := math.Max(0.01, j.endAt.Sub(j.startAt).Seconds())
		u := j.rec.Usage
		u.WallSeconds, u.CPUSeconds = wall, j.own*wall
		u.SyncSeconds = j.startAt.Sub(j.placedAt).Seconds()
		r.s.Release(j.id, &u)
		o := *j.rec
		o.Node, o.Usage, o.EndedAt, o.Local = j.node, u, j.endAt, false
		r.est.Observe(&o)
	}
}

func (r *weekReplay) publish() {
	now := r.clk.t
	for i := range r.nodes {
		st := r.nodes[i]
		name, cpus := st.Info.Name, float64(st.Info.CPUs)
		var mem int64
		for _, j := range r.running {
			if j.node == name && !j.startAt.After(now) {
				mem += j.mem
				r.s.UpdateJobUsage(j.id, proto.Resources{CPUs: j.own, Mem: j.mem})
			}
		}
		d := r.demand(name)
		if !r.up(name, now) {
			st.Status, st.Reason = proto.NodeOffline, "off in the record"
		}
		m := &st.Metrics
		m.Time = now
		m.CPUBusy = math.Min(1, d/cpus)
		idle := float64(st.Capacity.Mem)
		if st.Info.OS == "darwin" {
			idle = replayMacIdle * float64(st.Info.MemTotal)
		}
		idle *= envFloat("KRAN_REPLAY_MEM", 1)
		m.MemAvailable = max(0, int64(idle)-mem)
		if st.Info.OS == "darwin" {
			m.Load1 = 2.4 * d // macOS counts the VM's threads too
		} else {
			m.Load1 = d
			m.CPUPressure = math.Max(0, math.Min(100, 160*(d/cpus-0.5)))
		}
		rts := map[proto.RuntimeKind]proto.RuntimeMetrics{}
		for _, rt := range st.Info.Runtimes {
			if rt.Kind == proto.RuntimeContainer && st.Info.OS == "darwin" {
				rts[rt.Kind] = proto.RuntimeMetrics{CPUBusy: math.Min(1, d/float64(rt.CPUs)), MemAvailable: max(0, min(rt.Mem-gib, int64(idle))-mem)}
			}
		}
		m.Runtimes = rts
		r.s.UpdateNode(st)
	}
}

func (r *weekReplay) poll() {
	rest := r.queued[:0]
	for _, j := range r.queued {
		select {
		case <-j.tk.(*ticket).done:
		default:
			rest = append(rest, j)
			continue
		}
		pl, err := isPlacedErr(j.tk)
		if err != nil {
			r.failed++
			continue
		}
		j.node, j.placedAt = pl.Node, r.clk.t
		start := time.Duration(0)
		if !pl.Local {
			start = j.rec.RunningAt.Sub(j.rec.PlacedAt)
		}
		j.startAt = r.clk.t.Add(max(0, start))
		r.running[j.id] = j
	}
	r.queued = rest
}

func (r *weekReplay) run() string {
	r.publish()
	next, tick := 0, r.clk.t.Add(replayTick)
	for next < len(r.arrivals) || len(r.queued)+len(r.running) > 0 {
		if next < len(r.arrivals) && !r.arrivals[next].arrive.After(tick) {
			j := r.arrivals[next]
			next++
			r.advance(j.arrive)
			pj := *j.rec
			pj.State, pj.Node, pj.Local, pj.Alloc, pj.Usage = proto.JobQueued, "", false, proto.Resources{}, proto.Usage{}
			pj.Estimate = r.est.Estimate(&pj.Spec, pj.Fingerprint, 20)
			j.tk = r.s.Submit(&pj)
			r.queued = append(r.queued, j)
			r.poll()
			continue
		}
		r.advance(tick)
		tick = tick.Add(replayTick)
		r.finish()
		r.publish()
		r.s.Tick(r.clk.t)
		r.poll()
		if len(r.queued) > 3 && tick.Unix()/4%150 == 0 && len(r.reasons) < 6 {
			r.reasons = append(r.reasons, fmt.Sprintf("%s, %d waiting: %s", r.clk.t.Format("15:04:05"), len(r.queued), r.s.Snapshot().Reasons[r.queued[len(r.queued)-1].id]))
		}
		if r.clk.t.After(r.until.Add(6 * time.Hour)) {
			return fmt.Sprintf("did not drain: %d queued, %d running: %v", len(r.queued), len(r.running), r.s.Snapshot().Queue)
		}
	}
	return r.report()
}

// recorded is what the same jobs really waited and took.
func (r *weekReplay) recorded() string {
	var waits, finish []float64
	for _, j := range r.done {
		waits = append(waits, j.rec.PlacedAt.Sub(j.rec.QueuedAt).Seconds())
		finish = append(finish, j.rec.EndedAt.Sub(j.rec.QueuedAt).Seconds())
	}
	return fmt.Sprintf("  record (wait mean %.0f s p50 %.0f p90 %.0f, finish mean %.0f s p50 %.0f p90 %.0f)\n",
		mean(waits), percentile(waits, .5), percentile(waits, .9), mean(finish), percentile(finish, .5), percentile(finish, .9))
}

func (r *weekReplay) report() string {
	var waits, finish []float64
	share, last := map[string]int{}, map[string]int{}
	byTree := map[string][]*weekJob{}
	for _, j := range r.done {
		waits = append(waits, j.placedAt.Sub(j.arrive).Seconds())
		finish = append(finish, j.endAt.Sub(j.arrive).Seconds())
		share[j.node]++
		byTree[j.rec.Spec.Workspace.Root] = append(byTree[j.rec.Spec.Workspace.Root], j)
	}
	var waves []float64
	for _, js := range byTree {
		sort.Slice(js, func(a, b int) bool { return js[a].arrive.Before(js[b].arrive) })
		for i := 0; i < len(js); {
			k := i + 1
			for k < len(js) && js[k].arrive.Sub(js[k-1].arrive) <= 5*time.Second {
				k++
			}
			if k-i >= 4 {
				l := js[i]
				for _, j := range js[i:k] {
					if j.endAt.After(l.endAt) {
						l = j
					}
				}
				last[l.node]++
				waves = append(waves, l.endAt.Sub(js[i].arrive).Seconds())
			}
			i = k
		}
	}
	span := r.clk.t.Sub(r.arrivals[0].arrive).Seconds()
	s := fmt.Sprintf("  %d jobs (%d failed to place), someone waited %.0f%% of the time\n", len(r.done), r.failed, 100*r.waiting.Seconds()/span)
	s += r.recorded()
	s += fmt.Sprintf("  wait   mean %4.0f s  p50 %4.0f  p90 %4.0f\n", mean(waits), percentile(waits, .5), percentile(waits, .9))
	s += fmt.Sprintf("  finish mean %4.0f s  p50 %4.0f  p90 %4.0f\n", mean(finish), percentile(finish, .5), percentile(finish, .9))
	s += fmt.Sprintf("  waves  mean %4.0f s  p50 %4.0f  p90 %4.0f  (%d of 4 or more jobs)\n", mean(waves), percentile(waves, .5), percentile(waves, .9), len(waves))
	for _, n := range sortedKeys(share) {
		cpus := 0.0
		for _, st := range r.nodes {
			if st.Info.Name == n {
				cpus = float64(st.Info.CPUs)
			}
		}
		s += fmt.Sprintf("    %-17s %3.0f%% of jobs, last of %3.0f%% of waves, CPUs busy %3.0f%%\n", n, 100*float64(share[n])/float64(len(r.done)),
			100*float64(last[n])/math.Max(1, float64(len(waves))), 100*r.busy[n]/(cpus*span))
	}
	if os.Getenv("KRAN_REPLAY_REASONS") != "" {
		s += "  " + strings.Join(r.reasons, "\n  ") + "\n"
	}
	return s
}
