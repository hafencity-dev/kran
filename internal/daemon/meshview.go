package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/transport"
)

// The whole mesh in one view, one hop (SPEC §6.10). Every MeshEvery this
// daemon asks each connected peer for the machines THAT peer links
// directly (mesh.nodes) and shows the ones it does not link itself, marked
// with the peer they are seen through. They are shown only: the scheduler
// never learns of them, so nothing is placed there. A drain or resume of
// such a machine goes through the peer (mesh.drain), which asks it as
// in §6.9; never further.
//
// In the same round it asks each peer for its own running and waiting
// jobs (mesh.jobs) and shows them beside this machine's, each with its
// origin, as that origin shows it. The same answer carries the jobs of
// the origins that peer links directly, as the peer shows them, so a
// machine linked only with gx10 still sees every job of the machines it
// sees through gx10, marked with the peer they came through: one hop, as
// with machines, served from the peer's last round (no ask fans out
// further). They too are shown only: the scheduler never learns of them,
// and nothing here cancels or changes them. An origin that stops
// answering has its jobs shown stale, with the time of its last answer,
// for proto.MeshJobsKeep; then they are left out.

// meshOldRetry: how long a peer that does not know mesh.nodes is left
// alone on the same session before it is asked again.
const meshOldRetry = time.Minute

type meshView struct {
	mu   sync.Mutex
	seen map[string]*viaEntry // linked peer → its last answer
	// sigs: what was last published per machine seen through a peer;
	// jobsSig: the other origins' jobs last published.
	sigs    map[string]string
	jobsSig string
	// skew moves the clock the jobs' age is read on (tests: an injected
	// clock, without waiting a minute).
	skew atomic.Int64
}

type viaEntry struct {
	nodes []proto.NodeState
	at    time.Time // the last answer
	old   time.Time // when it answered "unknown method" (zero: it knows it)
	// oldSess: the session that answered so; a new session (the peer
	// restarted, maybe upgraded) is asked at once.
	oldSess transport.Session

	// The same for mesh.jobs: the peer's own active jobs, how many its
	// answer left out, and when it last answered.
	jobs     []proto.Job
	jobsMore int
	jobsAt   time.Time
	// linked, linkedMore: the jobs of the origins the peer links directly,
	// as it showed them in the same answer.
	linked      []proto.MeshJob
	linkedMore  map[string]int
	jobsOld     time.Time
	jobsOldSess transport.Session
}

// meshNow is the clock the other origins' jobs are aged on.
func (d *Daemon) meshNow() time.Time {
	return d.now().Add(time.Duration(d.mesh.skew.Load()))
}

func (d *Daemon) meshLoop(ctx context.Context) {
	tk := time.NewTicker(d.t.MeshEvery)
	defer tk.Stop()
	for {
		d.refreshMesh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// refreshMesh asks every connected peer once, in parallel, each bounded
// by MeshAsk, then publishes what changed.
func (d *Daemon) refreshMesh(ctx context.Context) {
	peers := d.peers.list()
	linked := map[string]bool{}
	var wg sync.WaitGroup
	for _, p := range peers {
		linked[p.cfg.Name] = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.askMesh(ctx, p)
		}()
	}
	wg.Wait()
	now := d.meshNow()
	d.mesh.mu.Lock()
	for name, e := range d.mesh.seen {
		if !linked[name] {
			delete(d.mesh.seen, name) // unlinked since
			continue
		}
		if !e.jobsAt.IsZero() && now.Sub(e.jobsAt) > proto.MeshJobsKeep {
			e.jobs, e.jobsMore, e.linked, e.linkedMore = nil, 0, nil, nil // shown stale long enough
		}
	}
	d.mesh.mu.Unlock()
	d.publishVia()
	d.publishMeshJobs()
}

// askMesh asks one peer for the machines it links and for its own jobs,
// both at once, each bounded by MeshAsk.
func (d *Daemon) askMesh(ctx context.Context, p *peer) {
	name := p.cfg.Name
	d.mesh.mu.Lock()
	e := d.mesh.seen[name]
	if e == nil {
		e = &viaEntry{}
		d.mesh.seen[name] = e
	}
	d.mesh.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.askMeshJobs(ctx, p, e)
	}()
	d.askMeshNodes(ctx, p, e)
	<-done
}

// askMeshNodes asks one peer for the machines it links.
func (d *Daemon) askMeshNodes(ctx context.Context, p *peer, e *viaEntry) {
	now := d.now()
	s, release := p.borrowActive()
	if s == nil {
		return
	}
	defer release()
	d.mesh.mu.Lock()
	skip := !e.old.IsZero() && e.oldSess == s && now.Sub(e.old) < meshOldRetry
	d.mesh.mu.Unlock()
	if skip {
		return
	}
	actx, cancel := context.WithTimeout(ctx, d.t.MeshAsk)
	defer cancel()
	var nodes []proto.NodeState
	err := peerOneShot(actx, s, proto.PeerMeshNodes, "", nil, &nodes)
	d.mesh.mu.Lock()
	defer d.mesh.mu.Unlock()
	switch {
	case err == nil:
		e.nodes, e.at, e.old, e.oldSess = nodes, d.now(), time.Time{}, nil
	case isUnknownMethod(err):
		// An older kran: it contributes nothing.
		e.nodes, e.old, e.oldSess = nil, d.now(), s
	}
	// Any other failure keeps the last answer; it goes stale by itself.
}

// askMeshJobs asks one peer for its own running and waiting jobs.
func (d *Daemon) askMeshJobs(ctx context.Context, p *peer, e *viaEntry) {
	now := d.meshNow()
	s, release := p.borrowActive()
	if s == nil {
		return
	}
	defer release()
	d.mesh.mu.Lock()
	skip := !e.jobsOld.IsZero() && e.jobsOldSess == s && now.Sub(e.jobsOld) < meshOldRetry
	d.mesh.mu.Unlock()
	if skip {
		return
	}
	actx, cancel := context.WithTimeout(ctx, d.t.MeshAsk)
	defer cancel()
	var ans proto.MeshJobsAnswer
	err := peerOneShot(actx, s, proto.PeerMeshJobs, "", nil, &ans)
	d.mesh.mu.Lock()
	defer d.mesh.mu.Unlock()
	switch {
	case err == nil:
		e.jobs, e.jobsMore, e.jobsAt, e.jobsOld, e.jobsOldSess = ans.Jobs, ans.More, d.meshNow(), time.Time{}, nil
		e.linked, e.linkedMore = ans.Linked, ans.LinkedMore
	case isUnknownMethod(err):
		// An older kran: it contributes no jobs.
		e.jobs, e.jobsMore, e.jobsAt, e.jobsOld, e.jobsOldSess = nil, 0, time.Time{}, d.meshNow(), s
		e.linked, e.linkedMore = nil, nil
	}
	// Any other failure keeps the last answer; it goes stale by itself.
}

// handleMeshJobs answers mesh.jobs: this machine's own running and
// waiting jobs as its kran status shows them, placed ones first (oldest
// first), then the waiting ones in queue order; never the jobs of other
// origins it runs as a target. Only what a job's view needs goes: no
// environment, no description of the origin's user and tools. Beside
// them, the jobs of the origins this machine links directly as it shows
// them now (from its last round: nothing is asked for this answer), never
// what it sees through others, nor the asker's own (it has them).
func (d *Daemon) handleMeshJobs(ps *peerSession, pc *peerConn) {
	snap := d.deps.Sched.Snapshot()
	pos := queuePositions(snap)
	now := d.now()
	var out []proto.Job
	for _, j := range d.jobs.snapshot() {
		if j.State.Terminal() || (j.Origin != "" && j.Origin != d.self) {
			continue
		}
		j = viewJob(j, snap, pos, now)
		if j.Origin == "" {
			j.Origin = d.self
		}
		j.Spec.OriginEnv, j.Spec.Setup, j.Spec.SyncInclude, j.Spec.SyncExclude, j.Spec.TTY, j.Spec.ClientPID = nil, nil, nil, nil, nil, 0
		out = append(out, j)
	}
	sort.SliceStable(out, func(a, b int) bool {
		qa, qb := out[a].State == proto.JobQueued, out[b].State == proto.JobQueued
		if qa != qb {
			return !qa
		}
		if qa && out[a].QueuePos != out[b].QueuePos {
			return out[a].QueuePos != 0 && (out[b].QueuePos == 0 || out[a].QueuePos < out[b].QueuePos)
		}
		return out[a].QueuedAt.Before(out[b].QueuedAt)
	})
	ans := proto.MeshJobsAnswer{Jobs: out}
	if len(out) > proto.MeshJobsMax {
		ans.Jobs, ans.More = out[:proto.MeshJobsMax], len(out)-proto.MeshJobsMax
	}
	if ans.Jobs == nil {
		ans.Jobs = []proto.Job{}
	}
	all, allMore := d.meshJobsFrom(false)
	asker := ps.name()
	var linked []proto.MeshJob
	for _, j := range all {
		if j.Origin != asker {
			linked = append(linked, j)
		}
	}
	more := map[string]int{}
	for o, n := range allMore {
		if o != asker {
			more[o] = n
		}
	}
	if len(linked) > proto.MeshJobsMax {
		for _, j := range linked[proto.MeshJobsMax:] {
			more[j.Origin]++
		}
		linked = linked[:proto.MeshJobsMax]
	}
	if len(more) == 0 {
		more = nil
	}
	ans.Linked, ans.LinkedMore = linked, more
	pc.respond(ans)
}

// meshJobs are the running and waiting jobs of the other origins this
// machine sees, as each showed them last (SPEC §6.10): those of the
// directly linked machines, and through each of them those of the
// machines it links, marked Via. Never this machine's own jobs (they are
// in State.Jobs).
func (d *Daemon) meshJobs() ([]proto.MeshJob, map[string]int) {
	return d.meshJobsFrom(true)
}

// meshJobsFrom lists the other origins' jobs; throughPeers adds those seen
// through a linked peer (a mesh.jobs answer passes on only the direct
// ones, so nothing travels further than one hop).
//
// Each origin is shown from one source: its own answer while it is live,
// else the first live peer (by name) that passes its jobs on, else the
// freshest stale one of these. A source is stale once it has not answered
// for 3 MeshEvery or is not connected, and its jobs are shown with the
// time of that answer for proto.MeshJobsKeep, then left out; jobs a peer
// passes on stale stay stale here.
func (d *Daemon) meshJobsFrom(throughPeers bool) ([]proto.MeshJob, map[string]int) {
	if d.mesh == nil {
		return nil, nil
	}
	live := map[string]bool{}
	for _, p := range d.peers.list() {
		live[p.cfg.Name] = p.active() != nil
	}
	now := d.meshNow()
	d.mesh.mu.Lock()
	defer d.mesh.mu.Unlock()
	names := make([]string, 0, len(d.mesh.seen))
	for name := range d.mesh.seen {
		names = append(names, name)
	}
	sort.Strings(names)
	type source struct {
		via   string // "" for the origin's own answer
		fresh bool
		at    time.Time
		jobs  []proto.MeshJob
		more  int
	}
	best := map[string]source{}
	rank := func(s source) int {
		switch {
		case s.fresh && s.via == "":
			return 0
		case s.fresh:
			return 1
		case s.via == "":
			return 2
		}
		return 3
	}
	offer := func(origin string, s source) {
		if origin == "" || origin == d.self {
			return
		}
		b, ok := best[origin]
		switch {
		case !ok, rank(s) < rank(b):
		case rank(s) == rank(b) && rank(s) >= 2 && s.at.After(b.at):
		default:
			return
		}
		best[origin] = s
	}
	for _, name := range names {
		e := d.mesh.seen[name]
		if e.jobsAt.IsZero() || now.Sub(e.jobsAt) > proto.MeshJobsKeep {
			continue
		}
		fresh := live[name] && now.Sub(e.jobsAt) <= 3*d.t.MeshEvery
		own := source{fresh: fresh, at: e.jobsAt, more: e.jobsMore}
		for _, j := range e.jobs {
			if j.Origin == "" {
				j.Origin = name
			}
			if j.Origin == d.self {
				continue
			}
			own.jobs = append(own.jobs, proto.MeshJob{Job: j, Stale: !fresh, SeenAt: e.jobsAt})
		}
		offer(name, own)
		if !throughPeers {
			continue
		}
		passed := map[string]source{}
		for _, j := range e.linked {
			o := j.Origin
			if o == "" || o == name || o == d.self || j.Via != "" {
				continue
			}
			s, ok := passed[o]
			if !ok {
				s = source{via: name, fresh: fresh, at: e.jobsAt, more: e.linkedMore[o]}
			}
			if j.Stale && !j.SeenAt.IsZero() && now.Sub(j.SeenAt) > proto.MeshJobsKeep {
				continue // shown stale long enough, wherever it was seen
			}
			j.Via = name
			if !fresh {
				j.Stale = true
				if j.SeenAt.IsZero() || j.SeenAt.After(e.jobsAt) {
					j.SeenAt = e.jobsAt
				}
			}
			if j.Stale {
				s.fresh = false
			}
			s.jobs = append(s.jobs, j)
			passed[o] = s
		}
		for o, n := range e.linkedMore {
			if _, ok := passed[o]; !ok && n > 0 && o != name {
				passed[o] = source{via: name, fresh: fresh, at: e.jobsAt, more: n}
			}
		}
		pnames := make([]string, 0, len(passed))
		for o := range passed {
			pnames = append(pnames, o)
		}
		sort.Strings(pnames)
		for _, o := range pnames {
			offer(o, passed[o])
		}
	}
	origins := make([]string, 0, len(best))
	for o := range best {
		origins = append(origins, o)
	}
	sort.Strings(origins)
	var out []proto.MeshJob
	var more map[string]int
	for _, o := range origins {
		s := best[o]
		out = append(out, s.jobs...)
		if s.more > 0 {
			if more == nil {
				more = map[string]int{}
			}
			more[o] = s.more
		}
	}
	return out, more
}

// publishMeshJobs sends the UI the other origins' jobs when they changed
// (how long a job has waited alone is no change: the UI counts it on).
func (d *Daemon) publishMeshJobs() {
	jobs, more := d.meshJobs()
	sig := make([]proto.MeshJob, len(jobs))
	for i, j := range jobs {
		j.WaitedSeconds, j.SeenAt = 0, time.Time{}
		if j.Live != nil {
			l := *j.Live
			l.Mem = l.Mem >> 26 // 64 MiB steps
			l.CPUs = float64(int(l.CPUs*10)) / 10
			j.Live = &l
		}
		sig[i] = j
	}
	b, _ := json.Marshal(struct {
		J []proto.MeshJob
		M map[string]int
	}{sig, more})
	d.mesh.mu.Lock()
	changed := d.mesh.jobsSig != string(b)
	d.mesh.jobsSig = string(b)
	d.mesh.mu.Unlock()
	if changed {
		if jobs == nil {
			jobs = []proto.MeshJob{}
		}
		d.bus.publish(proto.EventMeshJobs, proto.MeshJobsEvent{Jobs: jobs, More: more})
	}
}

func isUnknownMethod(err error) bool {
	return peerCode(err) == codeBadRequest && strings.Contains(err.Error(), "unknown method")
}

// handleMeshNodes answers mesh.nodes: the machines this one links
// directly, as it sees them (never what it sees through others).
func (d *Daemon) handleMeshNodes(pc *peerConn) {
	nodes := d.peerStates(d.deps.Sched.Snapshot())
	for i := range nodes {
		nodes[i].Guests, nodes[i].AllocatedJobs = nil, nil
	}
	pc.respond(nodes)
}

// viaNodes are the machines seen through linked peers that this one does
// not link itself: each once, never this machine or a directly linked one,
// so a ring of links shows no loops. Relays that answered recently go
// first (by name among them), so a machine two peers link is shown live
// through the one that answers, and a pause goes there. A machine only
// stale relays show (not connected, or no answer for 3 MeshEvery) is
// offline ("not seen") with nothing free, naming every relay that links it.
func (d *Daemon) viaNodes() []proto.NodeState {
	if d.mesh == nil {
		return nil
	}
	direct := map[string]bool{d.self: true}
	live := map[string]bool{}
	for _, p := range d.peers.list() {
		direct[p.cfg.Name] = true
		live[p.cfg.Name] = p.active() != nil
	}
	now := d.now()
	d.mesh.mu.Lock()
	defer d.mesh.mu.Unlock()
	type relay struct {
		name  string
		e     *viaEntry
		fresh bool
	}
	var relays []relay
	for name, e := range d.mesh.seen {
		relays = append(relays, relay{name, e, live[name] && !e.at.IsZero() && now.Sub(e.at) <= 3*d.t.MeshEvery})
	}
	sort.Slice(relays, func(i, j int) bool {
		if relays[i].fresh != relays[j].fresh {
			return relays[i].fresh
		}
		return relays[i].name < relays[j].name
	})
	// Every relay that links a machine, and the latest answer among them,
	// for the "not seen" sentence.
	linkedBy := map[string][]string{}
	lastAt := map[string]time.Time{}
	for _, r := range relays {
		for _, n := range r.e.nodes {
			linkedBy[n.Info.Name] = append(linkedBy[n.Info.Name], r.name)
			if r.e.at.After(lastAt[n.Info.Name]) {
				lastAt[n.Info.Name] = r.e.at
			}
		}
	}
	added := map[string]bool{}
	var out []proto.NodeState
	for _, r := range relays {
		nodes := append([]proto.NodeState(nil), r.e.nodes...)
		sort.Slice(nodes, func(i, j int) bool { return nodes[i].Info.Name < nodes[j].Info.Name })
		for _, n := range nodes {
			name := n.Info.Name
			if name == "" || direct[name] || added[name] || n.Via != "" || n.Self {
				continue
			}
			added[name] = true
			v := n
			v.Via = r.name
			v.ViaStale = !r.fresh
			v.Link = proto.LinkInfo{}
			v.Guests, v.AllocatedJobs = nil, nil
			if !r.fresh {
				by := linkedBy[name]
				sort.Strings(by)
				since := lastAt[name].Local().Format("Jan 2 15:04:05")
				v.Reason = fmt.Sprintf("not seen: only %s links it, and it has not answered since %s", by[0], since)
				if len(by) > 1 {
					v.Reason = fmt.Sprintf("not seen: %s link it, and none has answered since %s", strings.Join(by, " and "), since)
				}
				v.Status = proto.NodeOffline
				v.Free, v.FreeByRuntime, v.RuntimeGuard, v.Running = proto.Resources{}, nil, nil, 0
				v.OthersCounted = nil
				v.LastSeen = r.e.at
			} else if n.Reason != "" {
				v.Reason = "seen through " + r.name + ": " + n.Reason
			} else {
				v.Reason = "seen through " + r.name
			}
			out = append(out, v)
		}
	}
	return out
}

// viaPeer is the linked peer a machine is seen through ("" when none).
func (d *Daemon) viaPeer(name string) string {
	for _, n := range d.viaNodes() {
		if n.Info.Name == name {
			return n.Via
		}
	}
	return ""
}

// publishVia sends the UI every machine seen through a peer whose view
// changed (status, reason, room, running jobs).
func (d *Daemon) publishVia() {
	for _, n := range d.viaNodes() {
		sig := fmt.Sprintf("%s|%s|%s|%.1f|%d|%d", n.Via, n.Status, n.Reason, n.Free.CPUs, n.Free.Mem, n.Running)
		d.mesh.mu.Lock()
		changed := d.mesh.sigs[n.Info.Name] != sig
		d.mesh.sigs[n.Info.Name] = sig
		d.mesh.mu.Unlock()
		if changed {
			d.bus.publish(proto.EventNode, n)
		}
	}
}

type meshDrainBody struct {
	On   bool   `json:"on"`
	Node string `json:"node"`
}

// handleMeshDrain serves mesh.drain: a linked machine asks this one to
// drain or resume a machine this one links (on the asker's behalf).
func (d *Daemon) handleMeshDrain(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b meshDrainBody
	if err := decodeBody(req, &b); err != nil || b.Node == "" {
		pc.fail(codeBadRequest, "malformed mesh.drain")
		return
	}
	if b.Node == d.self {
		// A relay passes requests on to machines it links; a request for
		// the relay itself is node.drain, which checks pause_from (no stock
		// kran sends this; review R2).
		pc.fail(codeDrainRefused, "%s is linked with %s directly: a drain or resume of it is not passed on", d.self, ps.name())
		return
	}
	ctx, cancel := context.WithTimeout(d.lifetime(), drainAskTimeout+5*time.Second)
	defer cancel()
	res, err := d.drainAs(ctx, b.Node, b.On, false, ps.name(), false)
	if err != nil {
		pc.fail(codeDrainRefused, "%v", err)
		return
	}
	pc.respond(res)
}

// drainThrough drains or resumes a machine seen through the linked peer
// via (SPEC §6.10).
func (d *Daemon) drainThrough(ctx context.Context, name, via string, on, here bool) (proto.DrainResult, error) {
	verb := map[bool]string{true: "drain", false: "resume"}[on]
	if here {
		return proto.DrainResult{}, &drainError{409,
			fmt.Sprintf("%s is linked only with %s, so nothing goes there from here anyway; --here applies to directly linked machines", name, via), ""}
	}
	var res proto.DrainResult
	sess, release, err := d.peers.borrowSession(via)
	if err == nil {
		defer release()
		actx, cancel := context.WithTimeout(ctx, drainAskTimeout+10*time.Second)
		err = peerOneShot(actx, sess, proto.PeerMeshDrain, "", meshDrainBody{On: on, Node: name}, &res)
		cancel()
	}
	if err == nil {
		res.Node = name
		if p := d.peers.get(via); p != nil {
			d.askMesh(ctx, p) // show the new state at once
			d.publishVia()
		}
		if res.Mesh != on {
			return res, &drainError{409, fmt.Sprintf("%s did not %s (through %s): it reports draining=%v", name, verb, via, res.Mesh), ""}
		}
		return res, nil
	}
	hint := "type kran " + verb + " " + name + " on " + via + " or on " + name + " itself"
	switch {
	case isUnknownMethod(err):
		v := ""
		if p := d.peers.get(via); p != nil {
			v = p.nodeState().Info.Version
		}
		return res, &drainError{409, fmt.Sprintf("%s is linked only with %s, which runs kran %s and cannot pass a %s on yet; nothing changed", name, via, v, verb), hint}
	case peerCode(err) == codeDrainRefused:
		return res, &drainError{409, fmt.Sprintf("through %s: %v", via, err), hint}
	}
	return res, &drainError{409, fmt.Sprintf("%s is linked only with %s, which could not be asked (%v); nothing changed", name, via, err), hint}
}

// heldBy says which linked machines still hold name with a drain of their
// own, from their last mesh.nodes answers (each lists the machines a peer
// links, with held_here), and which could not say: for this machine
// itself every peer links it, so a peer without a fresh answer, or one too
// old to say held_here, is unknown; for another machine only peers whose
// last answer listed it count.
func (d *Daemon) heldBy(name string) (holders, unknown []string) {
	if d.mesh == nil {
		return nil, nil
	}
	now := d.now()
	for _, p := range d.peers.list() {
		pn := p.cfg.Name
		if pn == name {
			continue
		}
		d.mesh.mu.Lock()
		e := d.mesh.seen[pn]
		var nodes []proto.NodeState
		fresh := false
		if e != nil {
			nodes = e.nodes
			fresh = p.active() != nil && !e.at.IsZero() && now.Sub(e.at) <= 3*d.t.MeshEvery
		}
		d.mesh.mu.Unlock()
		listed, said, held := false, false, false
		for _, n := range nodes {
			if n.Info.Name == name {
				listed = true
				if n.HeldHere != nil {
					said, held = true, *n.HeldHere
				}
			}
		}
		switch {
		case fresh && said && held:
			holders = append(holders, pn)
		case fresh && said:
		case name == d.self || listed:
			unknown = append(unknown, pn)
		}
	}
	sort.Strings(holders)
	sort.Strings(unknown)
	return holders, unknown
}
