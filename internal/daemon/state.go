package daemon

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/metrics"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/store"
	"github.com/hafencity-dev/kran/internal/version"
)

// State is the full snapshot served at /api/v1/state and as the first SSE
// event.
func (d *Daemon) State() proto.State {
	snap := d.deps.Sched.Snapshot()
	nodes := []proto.NodeState{d.selfNodeState(snap)}
	nodes = append(nodes, d.peerStates(snap)...)
	nodes = append(nodes, d.viaNodes()...)
	jobs := d.jobs.snapshot()
	pos := queuePositions(snap)
	now := d.now()
	owners := map[string]*proto.OwnerStat{}
	var order []string
	for i := range jobs {
		jobs[i] = viewJob(jobs[i], snap, pos, now)
		j := &jobs[i]
		if j.State.Terminal() {
			continue
		}
		key := string(j.Spec.Owner.Kind) + "/" + j.Spec.Owner.ID + "/" + j.Spec.Owner.Name
		o := owners[key]
		if o == nil {
			o = &proto.OwnerStat{Owner: j.Spec.Owner}
			owners[key] = o
			order = append(order, key)
		}
		if j.State == proto.JobQueued {
			o.Queued++
		} else {
			o.Running++
		}
	}
	st := proto.State{
		Version: version.Info(),
		Self:    d.self,
		Nodes:   nodes,
		Jobs:    jobs,
		Queue:   snap.Queue,
		Stats:   d.stats.snapshot(),
	}
	if st.Queue == nil {
		st.Queue = []string{}
	}
	if st.Jobs == nil {
		st.Jobs = []proto.Job{}
	}
	st.Owners = []proto.OwnerStat{}
	for _, k := range order {
		st.Owners = append(st.Owners, *owners[k])
	}
	st.MeshJobs, st.MeshJobsMore = d.meshJobs()
	return st
}

// queuePositions: each queued job's place in the dispatch order, from 1.
func queuePositions(snap scheduler.Snapshot) map[string]int {
	pos := make(map[string]int, len(snap.Queue))
	for i, id := range snap.Queue {
		pos[id] = i + 1
	}
	return pos
}

// viewJob is a job as this origin shows it (kran status, the UI, and
// mesh.jobs): without its environment, a queued one with its place, why
// it waits and for what, and how long it has waited.
func viewJob(j proto.Job, snap scheduler.Snapshot, pos map[string]int, now time.Time) proto.Job {
	j = publicJob(j)
	if j.State == proto.JobQueued {
		j.QueuePos = pos[j.Spec.ID]
		if r := snap.Reasons[j.Spec.ID]; r != "" {
			j.Reason = r
		}
		j.WaitFor = snap.WaitFor[j.Spec.ID]
	}
	j.WaitedSeconds = waitedSeconds(j, now)
	// What a placed job is booked at now (SPEC §6.3), as the jobs list
	// says it: without it `kran status` shows its admission (Alloc) as
	// "booked", the ask of a job that lends most of it.
	if pl, ok := snap.Placements[j.Spec.ID]; ok && !j.State.Terminal() {
		b := pl.Booked
		j.Booked = &b
	}
	return j
}

// peerStates are the directly linked peers as this daemon sees them (what
// it also answers to mesh.nodes).
func (d *Daemon) peerStates(snap scheduler.Snapshot) []proto.NodeState {
	var nodes []proto.NodeState
	for _, p := range d.peers.list() {
		ns := p.nodeState()
		if f, ok := snap.Free[ns.Info.Name]; ok {
			ns.Free = f
			// This scheduler's view of the peer, like Free: it knows of
			// placements the peer's own report does not show yet.
			ns.FreeByRuntime = snap.FreeByRuntime[ns.Info.Name]
			ns.RuntimeGuard = snap.Guard[ns.Info.Name]
			ns.OthersCounted = snap.OthersCounted[ns.Info.Name]
			if u := holdInUse(snap, ns.Info.Name); u != nil {
				ns.HoldInUse = u
			}
		}
		if r := snap.Unavailable[ns.Info.Name]; r != "" && ns.Status == proto.NodeOnline {
			ns.Reason = r
		}
		withHoldFree(&ns)
		nodes = append(nodes, ns)
	}
	return nodes
}

// selfNodeState describes this node: gross capacity, the scheduler's own
// totals (local jobs and admitted guests) and the guests themselves.
func (d *Daemon) selfNodeState(snap scheduler.Snapshot) proto.NodeState {
	info := d.nodeInfo()
	ns := proto.NodeState{
		Info:            info,
		Metrics:         d.deps.Prober.Sample(),
		Status:          proto.NodeOnline,
		Self:            true,
		Capacity:        d.target.selfCapacity(),
		Reserve:         d.reserve(),
		Accepts:         d.cfg.Accept.Enabled,
		LastSeen:        d.now(),
		Link:            proto.LinkInfo{Connected: true},
		MaxJobs:         d.cfg.Accept.MaxJobs,
		Allocated:       snap.Allocated[d.self],
		AllocatedJobs:   append([]string{}, snap.Jobs[d.self]...),
		Free:            snap.Free[d.self],
		FreeByRuntime:   snap.FreeByRuntime[d.self],
		RuntimeGuard:    snap.Guard[d.self],
		OthersCounted:   snap.OthersCounted[d.self],
		Running:         snap.Running[d.self],
		Guests:          d.target.guests(),
		Slots:           d.slotState(),
		InUse:           resourcesPtr(snap.InUse[d.self]),
		HoldInUse:       holdInUse(snap, d.self),
		MeasuredBooking: d.cfg.Accept.measuredBooking(),
		Lends:           d.cfg.Accept.lends(),
		MemByUse:        true,
		EvictedToday:    d.evictions.today(d.now()),
		RuntimeOOMToday: d.runtimeOOMs.today(d.now()),
		OwnCapToday:     d.ownCaps.today(d.now()),
		HoldLoans:       d.target.holdLoans(snap),
		KnowsHoldLoans:  true,
		Booked:          resourcesPtr(snap.Booked[d.self]),
		BookedByAsk:     bookedByAsk(snap, d.self),
	}
	ns.AskLimit = d.cfg.Accept.askLimit(ns.Capacity, ns.HoldInUse)
	ns.CPULend = d.cfg.Accept.cpuLend()
	ns.IOGate = d.ioGate.state(d.now())
	ns.AcceptRule = d.acceptRule()
	ns.ReserveBy, ns.ReserveAt = d.reserveSetBy()
	ns.OriginSpool = d.originSpool.Load()
	ns.LoopbackRefusal = d.loopback.Load()
	ns.RootlessEngine = d.rootless.Load()
	ns.Unread = d.unread(ns.Metrics, info)
	withHoldFree(&ns)
	if on, by, at := d.peers.selfDrain(); on {
		ns.Status, ns.Reason = proto.NodeDraining, drainReason(d.self, by, at)
		ns.DrainedBy, ns.DrainedAt = by, at
	} else if r := d.target.diskFloorReason(); r != "" {
		ns.Status, ns.Reason = proto.NodeDegraded, r
	} else if r := snap.Unavailable[d.self]; r != "" {
		ns.Reason = r
	}
	d.watch.annotate(&ns)
	return ns
}

// resourcesPtr is r as a field that is present (proto.NodeState.InUse).
func resourcesPtr(r proto.Resources) *proto.Resources { return &r }

// publishSelf pushes this node to the scheduler and the UI.
func (d *Daemon) publishSelf() {
	ns := d.selfNodeState(d.deps.Sched.Snapshot())
	d.deps.Sched.UpdateNode(ns)
	d.bus.publish(proto.EventNode, ns)
}

func (d *Daemon) publishState() {
	d.bus.publish(proto.EventState, d.State())
}

// waitedSeconds is how long a job waited in the queue (proto.Job): so far
// while it is queued, until it was placed once it was. A restarted attempt
// counts from its job's submission.
func waitedSeconds(j proto.Job, now time.Time) float64 {
	switch {
	case j.QueuedAt.IsZero():
		return 0
	case j.State == proto.JobQueued:
		return max(0, now.Sub(j.QueuedAt).Seconds())
	case !j.PlacedAt.IsZero():
		return max(0, j.PlacedAt.Sub(j.QueuedAt).Seconds())
	}
	return 0
}

func (d *Daemon) publishQueue() {
	q := d.deps.Sched.Snapshot().Queue
	if q == nil {
		q = []string{}
	}
	d.bus.publish(proto.EventQueue, proto.QueueEvent{Queue: q})
}

// selfLoop refreshes this node's state every MetricsEvery: scheduler input,
// throttled metrics for the UI, live usage of local jobs, scheduler ticks.
func (d *Daemon) selfLoop(ctx context.Context) {
	tk := time.NewTicker(d.t.MetricsEvery)
	defer tk.Stop()
	lastSig := ""
	for {
		d.refreshInfo(false)
		d.target.sampleLive()
		d.ioGate.observeSample(d.now(), d.deps.Prober.Sample(), 3*d.t.MetricsEvery)
		ns := d.selfNodeState(d.deps.Sched.Snapshot())
		d.watch.observe(ns, nil)
		d.watch.annotate(&ns)
		d.deps.Sched.UpdateNode(ns)
		d.history.add(d.self, ns.Metrics)
		sig := fmt.Sprintf("%s|%s|%d", ns.Status, ns.Reason, ns.Running)
		if sig != lastSig {
			lastSig = sig
			d.bus.publish(proto.EventNode, ns)
		} else {
			d.bus.publishMetrics(d.self, ns.Metrics)
		}
		d.sampleLocalJobs()
		d.deps.Sched.Tick(d.now())
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// sampleLocalJobs updates Live for local jobs. A job in its own systemd
// scope (Linux) is measured by the scope's cgroup: everything it started,
// whatever process group or session it moved to, without the page cache
// the kernel can give back (metrics.CgroupUsage.MemUsed: MemAvailable
// already counts that as available). Without a scope (no
// systemd user session, macOS) its process group is measured, which
// misses children that left the group. Live is what the scheduler takes
// off a job's reservation as already used (SPEC §6.3): measured too low,
// the job's reservation is counted again on top of the memory it already
// uses, and its CPU load as load beside its CPUs.
func (d *Daemon) sampleLocalJobs() {
	for _, e := range d.jobs.list() {
		e.mu.Lock()
		pid, pgid, scope, cg, started, local := e.pid, e.pgid, e.scope, e.cgroup, e.started, e.job.Local
		e.mu.Unlock()
		if !local || !started || pgid <= 1 {
			continue
		}
		if scope != "" && cg == "" && pid > 1 {
			if cg = d.deps.ScopeCgroup(pid, scope); cg != "" {
				e.mu.Lock()
				e.cgroup = cg
				e.mu.Unlock()
			}
		}
		var r proto.Resources
		err := errors.New("no scope")
		if cg != "" {
			r, err = d.deps.Prober.JobUsage(metrics.UsageRef{CgroupPath: cg})
		}
		if err != nil {
			if r, err = d.deps.Prober.JobUsage(metrics.UsageRef{PGID: pgid}); err != nil {
				continue
			}
		}
		d.deps.Sched.UpdateJobUsage(e.id, r)
		e.update(func(j *proto.Job) { j.Live = &r })
	}
}

func (d *Daemon) sliceLoop(ctx context.Context) {
	tk := time.NewTicker(d.t.SliceEvery)
	defer tk.Stop()
	for {
		if d.deps.Slice.Available() {
			d.deps.Slice.Refresh()
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// --- stats ---

type statsTracker struct {
	mu  sync.Mutex
	now func() time.Time
	day string
	s   proto.Stats
}

func newStatsTracker(now func() time.Time) *statsTracker {
	return &statsTracker{now: now, s: proto.Stats{CPUSecondsByNode: map[string]float64{}}}
}

func (t *statsTracker) rollLocked() {
	now := t.now().Local()
	day := now.Format("2006-01-02")
	if day != t.day {
		t.day = day
		t.s = proto.Stats{CPUSecondsByNode: map[string]float64{},
			Since: time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)}
	}
}

func (t *statsTracker) record(j proto.Job) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollLocked()
	if j.EndedAt.Local().Format("2006-01-02") != t.day {
		return
	}
	t.s.JobsToday++
	offloaded := !j.Local && j.Node != "" && j.Node != j.Origin
	if offloaded {
		t.s.OffloadedToday++
		if j.State == proto.JobSucceeded || j.State == proto.JobFailed {
			saved := j.Estimate.Duration
			if j.Estimate.Samples == 0 || saved <= 0 {
				saved = j.Usage.WallSeconds
			}
			t.s.SavedSecondsToday += saved
		}
	}
	if j.Fallback {
		t.s.FallbacksToday++
	}
	if j.State == proto.JobInfraErr || j.State == proto.JobLost {
		t.s.FailedInfraToday++
	}
	if j.Node != "" && j.Usage.CPUSeconds > 0 {
		t.s.CPUSecondsByNode[j.Node] += j.Usage.CPUSeconds
	}
}

func (t *statsTracker) snapshot() proto.Stats {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollLocked()
	s := t.s
	s.CPUSecondsByNode = make(map[string]float64, len(t.s.CPUSecondsByNode))
	for k, v := range t.s.CPUSecondsByNode {
		s.CPUSecondsByNode[k] = v
	}
	return s
}

// rebuild recomputes today's stats from the history.
func (t *statsTracker) rebuild(d *Daemon) {
	now := d.now().Local()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	ctx, cancel := d.storeCtx()
	defer cancel()
	jobs, err := d.deps.Store.ListJobs(ctx, store.JobQuery{Since: midnight, Limit: 100000})
	if err != nil {
		return
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Spec.ID < jobs[j].Spec.ID })
	for _, j := range jobs {
		if j.State.Terminal() {
			t.record(j)
		}
	}
}

// bookedByAsk is what of the node's bookings its jobs book at their ask
// (proto.NodeState.BookedByAsk, SPEC §6.3), nil while nothing is booked.
func bookedByAsk(snap scheduler.Snapshot, self string) *proto.Resources {
	b, ok := snap.BookedByAsk[self]
	if !ok || snap.Booked[self] == (proto.Resources{}) {
		return nil
	}
	return &b
}

// unread is what this daemon has not read once since it started (SPEC
// §6.3, "the first reading"; proto.NodeState.Unread): its host's memory
// before the prober's first sample, and the kernel of each runtime with
// memory of its own (a Mac's Linux VM) before its first reading from inside.
// The node's own scheduler answers busy to a job it would judge by what is
// missing, so a daemon that has just started never admits on a ledger
// alone. A reading inside a VM that fails later is not "unread": the
// scheduler then keeps the host as the gate (guard), as before.
func (d *Daemon) unread(m proto.NodeMetrics, info proto.NodeInfo) []string {
	var out []string
	if m.Time.IsZero() {
		out = append(out, proto.UnreadHost)
	}
	for _, rt := range info.Runtimes {
		if !rt.Available || !rt.OwnMemory(info) {
			continue
		}
		if rm, ok := m.Runtimes[rt.Kind]; ok && rm.Inside != nil && !rm.Inside.Time.IsZero() {
			d.insideSeen.Store(rt.Kind, true)
		}
		if _, seen := d.insideSeen.Load(rt.Kind); !seen {
			out = append(out, proto.UnreadInside(rt.Kind))
		}
	}
	return out
}
