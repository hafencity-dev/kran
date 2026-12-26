package scheduler

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Tunables (SPEC §6.3 where it names them).
const (
	cpuOvercommit     = 1.25
	shortJobSeconds   = 5.0
	defaultStarvation = 2 * time.Minute
	// highLead is how much longer a high-priority job counts as having waited
	// than it did (SPEC §6.3). Replayed on seven rounds of 186 high jobs with 9
	// to 16 normal ones running beside them, ten minutes shortened a round from
	// 2442 to 2051 s and lengthened a normal job's wait from 251 to 547 s; twenty
	// minutes gave 1894 and 680 s.
	highLead            = 10 * time.Minute
	defaultMaxRemote    = 2
	breakerThreshold    = 3
	breakerBaseCooldown = 30 * time.Second
	breakerMaxCooldown  = 5 * time.Minute

	// A node that failed to start one job sits out for this job only: the
	// first failure for failBackoffBase, doubling per failure on that node,
	// capped at failBackoffMax.
	failBackoffBase = time.Minute
	failBackoffMax  = 5 * time.Minute
	// Transient capacity rejections (busy, max_jobs, slots_busy) use a short
	// retry cooldown instead of benching the node for minutes, and clear
	// immediately when fresher state arrives from that node.
	busyBackoffBase = 500 * time.Millisecond
	busyBackoffMax  = 2 * time.Second
	// Memory a new job has not touched yet: assumed fully pending for this
	// long after placement (local) when no live usage is reported.
	rampLocal  = 10 * time.Second
	rampRemote = 60 * time.Second
)

// isShort reports whether a job is too short to send elsewhere: its
// duration is under shortJobSeconds and measured (its own runs or its
// repository's family). A family default never makes a job short: unknown
// is not short (SPEC §6.6).
func isShort(est proto.Estimate) bool {
	return est.Duration < shortJobSeconds && !strings.HasPrefix(est.DurationSource, "family:")
}

var prioWeight = map[proto.Priority]float64{
	proto.PriorityHigh:   4,
	proto.PriorityNormal: 2,
	proto.PriorityLow:    1,
}

var prioRank = map[proto.Priority]int{
	proto.PriorityHigh:   2,
	proto.PriorityNormal: 1,
	proto.PriorityLow:    0,
}

// sjob is the scheduler's copy of a job: the daemon keeps mutating its own
// *proto.Job, so nothing is shared.
type sjob struct {
	id          string
	owner       string
	prio        proto.Priority
	seq         uint64
	queuedAt    time.Time
	est         proto.Estimate
	fp          string
	repo        string
	root        string // the working tree (Workspace.Root): its own breaker per node
	req         proto.Requirements
	accept      proto.AcceptJob // what an accept rule judges (SPEC §6.11)
	noFallback  bool
	interactive bool
	t           *ticket

	alloc *allocation // non-nil once placed
	// excluded remembers each node that failed to start this job: why, how
	// often, and until when the node sits out. The entry outlives its
	// backoff so the next failure backs off longer.
	excluded     map[string]*exclusion
	backoffUntil time.Time // the latest end of any exclusion above
	rejects      int
	// originOnlyNow: a start failed on the origin's own machine
	// (OriginError): no other node is tried for this job.
	originOnlyNow bool
	originFailure string
	requeued      bool
	// mayBorrow: it may run on lent memory (JobSpec.MayBorrow); attempt:
	// its attempt (Job.Attempt), a restart after kran's lending ended it
	// goes first (SPEC §6.1 step 8) and has its own ID on its target.
	mayBorrow bool
	attempt   int
	reason    string
	// waitFor is what it waits for, as a closed word (proto.WaitMemory, …).
	waitFor string
	shape   string // cached shapeKey; reset when priority changes
	// onceGone: by node, whether the job would fit once the jobs running
	// there are gone, as last estimated while some ran (holdfit.go).
	onceGone map[string]bool
}

// exclusion is one node's failed starts for one job. The node is out for
// this job only until `until` (SPEC §6.3), then competes again like for a
// new job.
type exclusion struct {
	msg       string
	fails     int // real start failures on this node
	busyFails int // consecutive transient capacity rejections
	until     time.Time
	wait      time.Duration // the backoff set at the last rejection
	busy      bool          // true for transient capacity rejection (cleared on fresh node state)
}

func (x *exclusion) active(now time.Time) bool { return now.Before(x.until) }

// activeExclusions lists the nodes (sorted) that still sit out for j.
func (j *sjob) activeExclusions(now time.Time) []string {
	var out []string
	for n, x := range j.excluded {
		if x.active(now) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

type allocation struct {
	job  string
	node string
	rt   proto.RuntimeKind
	vm   bool // counts against the node's container VM pool too
	// res is the job's ask: what it was admitted with (Placement.Alloc,
	// which its cap is derived from). book is what it counts in the
	// current pass (lend.go): res, or less while it lends what it does not
	// use. Set by view for every allocation it counts, and by place and
	// Admit for a new one.
	res  proto.Resources
	book proto.Resources
	firm bool // never lends (Requirements.Firm)
	// learnedMem is the job's learned need (Estimate.LearnedMem): its
	// memory booking's floor where memory is lent; holdClass: it is of the
	// node's hold class (never lends there); noMemLend: it never lends
	// memory there (Docker socket, macOS native); restored: placed again
	// after a restart, counts its ask until read; borrows: placed on lent
	// memory, first in the kernel's kill order (SPEC §6.3).
	learnedMem int64
	// memCurve is its family's use curve by age (Estimate.MemCurve): where
	// memory is lent the job is booked at the entry of its age (lend.go);
	// curveStart is its first reading, from which its age counts, and
	// offCurve says a reading showed more than the curve there: the run
	// is booked by its own peak from then on.
	memCurve   []int64
	curveStart time.Time
	offCurve   bool
	holdClass  bool
	noMemLend  bool
	restored   bool
	// idleKeepsAsk: an idle reading keeps the job's memory ask on its node
	// now (idleKeepsAskOn), set by each view before its booking.
	idleKeepsAsk bool
	// mayRerun: its caller lets kran start it again (JobSpec.MayBorrow);
	// unknown after a restart (restored: false, the careful reading).
	mayRerun bool
	borrows  bool
	// holdLoan: placed in room the node holds for a class it is not of,
	// lent until a job of the class needs it (SPEC §6.12); ending: since
	// when the node ends it for the class (zero: it does not).
	holdLoan bool
	// finalLoan: a loan of a job its node ended proto.MaxHoldEvictions
	// times for the class, placed while no job of the class ran or waited
	// there: not ended for the class; the class's next job waits for it
	// (SPEC §6.12).
	finalLoan bool
	// finalFrom: when the final loan was placed (lend_max_run after it,
	// the class may end it).
	finalFrom time.Time
	ending    time.Time
	// endWhy is why it is ended; endTold: EndHoldLoans returned it.
	endWhy  string
	endTold bool
	// rid is the job's ID on its node where it differs (a restarted
	// attempt, proto.AttemptJobID): what the node's report lists.
	rid string
	// facts and noDocker let booking judge the hold class and memory
	// lending against the node's current rule and OS, also for a job
	// restored before its node's state was known.
	facts    proto.AcceptJob
	noDocker bool
	at       time.Time
	end      time.Time // expected end, for wait estimates
	live     *proto.Resources
	liveAt   time.Time
	// liveSince is the first of the readings since which the job has been
	// measured without a gap; memSpans the least and most memory it used
	// per lendMemBucket of the last lendMemWindow; cpuPeaks the most CPUs
	// per lendCPUBucket, kept for cpuPeakKeep (the longest cpu_lend_window
	// a node may say), read over the node's window (lend.go).
	liveSince time.Time
	memSpans  []memSpan
	cpuPeaks  []cpuPeak
	foreign   bool // admitted for another origin (Admit), or restored (Restore)
	vmKnown   bool // vm was derived from the node's runtimes (false: restored before they were known)
	repo      string
	root      string // the job's working tree (sjob.root)
	pl        Placement
	// passed is the held job this one went ahead of (backfill.go), "" when
	// it was placed in turn; passedFirst: because it ends before that one
	// can start (else it fits in room that one does not need).
	passed      string
	passedFirst bool
}

// reportID is the ID the allocation's node lists it by.
func (a *allocation) reportID() string {
	if a.rid != "" {
		return a.rid
	}
	return a.job
}

type breaker struct {
	fails     int
	openUntil time.Time
	cooldown  time.Duration
	lastErr   string
}

type nodeEntry struct {
	st     proto.NodeState
	allocs map[string]*allocation
	brk    breaker
	// lastEnd is when a kran job was last seen to end there (this
	// scheduler's, or one the node no longer reports); emptyRoom the
	// memory each runtime had for jobs when the node was last seen running
	// none (holdfit.go). endReading is the time of the node's reading at
	// lastEnd, by its own clock.
	lastEnd    time.Time
	endReading time.Time
	emptyRoom  map[proto.RuntimeKind]emptyRoom
	// usual is what each runtime (VM or not) could book in the last hour
	// (usualroom.go).
	usual map[bool]*usualRoom
}

type ownerState struct {
	vt     float64 // virtual time (WFQ)
	queued int
}

type costEWMA struct {
	v float64
	n int
}

type sched struct {
	mu   sync.Mutex
	opts Options

	nodes   map[string]*nodeEntry
	jobs    map[string]*sjob // own jobs, queued or placed
	foreign map[string]*allocation
	owners  map[string]*ownerState
	// classQuiet: when the last job of this node's hold class here ended
	// (the scheduler's start counts as an end): the held room is lent again
	// only a quiet time after it (SPEC §6.12).
	classQuiet time.Time
	// classRefused: when this node's admission last refused a job of its
	// hold class (zero: never): such a job may still wait for it, so no
	// final loan is taken within the quiet time after it (SPEC §6.12).
	classRefused time.Time
	// finalEnded: when a final loan here last ended (zero: never): a job
	// of the class waiting at an origin this node does not hear from gets
	// the room first, for a quiet time (SPEC §6.12).
	finalEnded time.Time
	// classSeen: when this node's admission first saw each job of its hold
	// class that it refused (by ID): the arrival a final loan yields to
	// when the origin says none (SPEC §6.12). admitArrival is the arrival
	// of the job being admitted (zero outside Admit).
	classSeen    map[string]time.Time
	admitArrival time.Time
	seq          uint64
	vnow         float64 // system virtual time
	// syncCost learns seconds of sync+setup per repo\x00node.
	syncCost map[string]*costEWMA
	// treeBrk is the breaker of one working tree on one node (root\x00node):
	// failed starts that tree caused (TreeError) back its jobs off there
	// and leave the node to every other job.
	treeBrk map[string]*breaker

	// ignorePressure scores without memory/I/O contention (simulator
	// baseline only).
	ignorePressure bool

	// Results of the last dispatch pass.
	order []string
	holds map[string]hold // node → resources held for a starving job
}

type hold struct {
	job      string
	res      proto.Resources // what it would be booked at
	ask      proto.Resources // what it asks for (SPEC §6.3, the ask bounds)
	noBorrow bool            // its ask must fit without lent memory (ask.noBorrow)
	vm       bool
	// prio: the hold does not count against a job of a higher one.
	// room is what it took from the pass's views (holdfit.go).
	prio proto.Priority
	room []heldRoom
}

func newScheduler(opts Options) Scheduler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if opts.StarvationAfter <= 0 {
		opts.StarvationAfter = defaultStarvation
	}
	if opts.MaxRemoteAttempts <= 0 {
		opts.MaxRemoteAttempts = defaultMaxRemote
	}
	return &sched{
		opts:     opts,
		nodes:    map[string]*nodeEntry{},
		jobs:     map[string]*sjob{},
		foreign:  map[string]*allocation{},
		owners:   map[string]*ownerState{},
		syncCost: map[string]*costEWMA{},
		treeBrk:  map[string]*breaker{},
		holds:    map[string]hold{},

		classQuiet: opts.Now(),
	}
}

func ownerKey(o proto.Owner) string {
	id := o.ID
	if id == "" {
		id = o.Name
	}
	return string(o.Kind) + ":" + id
}

func (s *sched) Submit(job *proto.Job) Ticket {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := job.Spec.ID
	if id == "" {
		return resolvedTicket(id, Placement{}, &UnplaceableError{Reason: "job has no ID"})
	}
	if _, dup := s.jobs[id]; dup {
		return resolvedTicket(id, Placement{}, &UnplaceableError{Reason: fmt.Sprintf("job %s is already scheduled", id)})
	}
	now := s.opts.Now()
	s.seq++
	j := &sjob{
		id:          id,
		owner:       ownerKey(job.Spec.Owner),
		prio:        job.Spec.Priority,
		seq:         s.seq,
		queuedAt:    job.QueuedAt,
		est:         job.Estimate,
		fp:          job.Fingerprint,
		repo:        job.Spec.Workspace.RepoID,
		root:        job.Spec.Workspace.Root,
		req:         job.Spec.Req,
		accept:      proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner},
		noFallback:  job.Spec.NoFallback,
		interactive: job.Spec.TTY != nil,
		mayBorrow:   job.Spec.MayBorrow(),
		attempt:     job.Attempt,
		t:           newTicket(id),
	}
	if j.req.Toolchains != nil {
		tc := make(map[string]string, len(j.req.Toolchains))
		for k, v := range j.req.Toolchains {
			tc[k] = v
		}
		j.req.Toolchains = tc
	}
	if j.queuedAt.IsZero() {
		j.queuedAt = now
	} else {
		// QueuedAt is wall time (persisted across restarts). Re-anchor it on
		// now, which carries the monotonic clock in production, so queue age
		// is immune to wall-clock steps from here on; a QueuedAt in the
		// future (the clock went back) counts as age zero.
		j.queuedAt = now.Add(-max(0, now.Sub(j.queuedAt)))
	}
	if _, ok := prioWeight[j.prio]; !ok {
		// Interactive jobs have someone watching the terminal (SPEC §6.3).
		j.prio = proto.PriorityNormal
		if j.interactive {
			j.prio = proto.PriorityHigh
		}
	}
	normalizeEstimate(&j.est)
	if err := s.validate(j); err != nil {
		return resolvedTicket(id, Placement{}, err)
	}
	if why := s.neverFits(j, now); why != "" {
		return resolvedTicket(id, Placement{}, &UnplaceableError{Reason: why})
	}
	s.jobs[id] = j
	s.enqueueOwner(j)
	s.dispatch(now)
	return j.t
}

func normalizeEstimate(e *proto.Estimate) {
	if e.CPUs <= 0 {
		e.CPUs = 1
	}
	if e.Mem <= 0 {
		e.Mem = gib
	}
	if e.Duration <= 0 {
		e.Duration = 30
	}
}

// validate rejects jobs whose flags can never be satisfied, so they fail
// fast instead of waiting forever.
func (s *sched) validate(j *sjob) error {
	r := j.req
	origin := s.opts.Origin
	local := r.Prefer == proto.PreferLocal || r.OriginOnly
	switch {
	case r.Prefer == proto.PreferRemote && r.OriginOnly:
		why := r.OriginOnlyReason
		if why == "" {
			why = "this job can only run here"
		}
		return &UnplaceableError{Reason: why + ", but --remote was given"}
	case r.Prefer == proto.PreferRemote && r.Node == origin && origin != "":
		return &UnplaceableError{Reason: fmt.Sprintf("--remote and --node %s conflict: %s is this machine", r.Node, r.Node)}
	case local && r.Node != "" && r.Node != origin:
		if r.OriginOnly && r.OriginOnlyReason != "" {
			return &UnplaceableError{Reason: fmt.Sprintf("%s, so it cannot run on %s", r.OriginOnlyReason, r.Node)}
		}
		return &UnplaceableError{Reason: fmt.Sprintf("--local and --node %s conflict", r.Node)}
	}
	if r.Node != "" {
		if _, ok := s.nodes[r.Node]; !ok {
			return &UnplaceableError{Reason: fmt.Sprintf("no machine named %q (known: %s). Link it with: kran link %s",
				r.Node, strings.Join(s.nodeNames(), ", "), r.Node)}
		}
	}
	if r.Prefer == proto.PreferRemote {
		remote := 0
		for name := range s.nodes {
			if name != origin {
				remote++
			}
		}
		if remote == 0 {
			return &UnplaceableError{Reason: "--remote was given but no other machine is linked (link one with: kran link <host>)"}
		}
	}
	if r.GPU && !local {
		known, any := 0, false
		for _, n := range s.nodes {
			if n.st.Info.CPUs == 0 {
				continue // never probed; may have a GPU
			}
			known++
			if s.gpuMatch(n) {
				any = true
			}
		}
		if known == len(s.nodes) && known > 0 && !any {
			return &UnplaceableError{Reason: "no node has " + s.gpuWord()}
		}
	}
	if why, hang := s.needsNowhere(j); why != "" {
		return &UnplaceableError{Reason: why, Hanging: hang}
	}
	return nil
}

func (s *sched) nodeNames() []string {
	names := make([]string, 0, len(s.nodes))
	for n := range s.nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func (s *sched) enqueueOwner(j *sjob) {
	o := s.owners[j.owner]
	if o == nil {
		o = &ownerState{}
		s.owners[j.owner] = o
	}
	if o.queued == 0 && o.vt < s.vnow {
		// An owner returning from idle starts at the current virtual time:
		// idling earns no credit to monopolize the queue later.
		o.vt = s.vnow
	}
	o.queued++
}

func (s *sched) dequeueOwner(j *sjob) {
	if o := s.owners[j.owner]; o != nil {
		o.queued--
		if o.queued <= 0 {
			o.queued = 0
		}
	}
}

func (s *sched) Cancel(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jobID]
	if j == nil || j.alloc != nil {
		return
	}
	s.removeQueued(j)
	j.t.resolve(Placement{}, ErrCanceled)
	s.dispatch(s.opts.Now())
}

func (s *sched) removeQueued(j *sjob) {
	delete(s.jobs, j.id)
	s.dequeueOwner(j)
	for i, id := range s.order {
		if id == j.id {
			s.order = append(s.order[:i:i], s.order[i+1:]...)
			break
		}
	}
}

func (s *sched) Release(jobID string, usage *proto.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	if a := s.foreign[jobID]; a != nil {
		delete(s.foreign, jobID)
		s.freeAlloc(a)
		s.dispatch(now)
		return
	}
	j := s.jobs[jobID]
	if j == nil {
		return
	}
	if j.alloc == nil {
		s.removeQueued(j)
		j.t.resolve(Placement{}, ErrCanceled)
		s.dispatch(now)
		return
	}
	a := j.alloc
	delete(s.jobs, jobID)
	s.freeAlloc(a)
	if usage != nil && a.node != s.opts.Origin {
		if usage.WallSeconds > 0 {
			// The job started there: the node works, and so does its tree
			// there (the first start ends either back-off).
			if n := s.nodes[a.node]; n != nil {
				n.brk = breaker{}
			}
			delete(s.treeBrk, a.root+"\x00"+a.node)
		}
		if c := usage.SyncSeconds + usage.SetupSeconds; usage.WallSeconds > 0 && c >= 0 && a.repo != "" {
			s.learnSyncCost(a.repo, a.node, c)
		}
	}
	s.dispatch(now)
}

func (s *sched) freeAlloc(a *allocation) {
	if n := s.nodes[a.node]; n != nil && a.node == s.opts.Origin && ofClass(n.st, a) {
		// The held room is lent again only a quiet time after the class's
		// last job here (SPEC §6.12).
		s.classQuiet = s.opts.Now()
	}
	if a.finalLoan && a.node == s.opts.Origin {
		s.finalEnded = s.opts.Now()
	}
	if n := s.nodes[a.node]; n != nil {
		delete(n.allocs, a.job)
		n.lastEnd, n.endReading = s.opts.Now(), n.st.Metrics.Time
	}
}

func (s *sched) Reject(jobID string, node string, err error) Ticket {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	j := s.jobs[jobID]
	if j == nil {
		return resolvedTicket(jobID, Placement{}, &UnplaceableError{Reason: fmt.Sprintf("job %s is not scheduled", jobID)})
	}
	if j.alloc == nil {
		// Already queued again (double Reject): keep the live ticket.
		return j.t
	}
	s.freeAlloc(j.alloc)
	j.alloc = nil
	msg := "start failed"
	if err != nil {
		msg = err.Error()
	}
	if j.excluded == nil {
		j.excluded = map[string]*exclusion{}
	}
	x := j.excluded[node]
	if x == nil {
		x = &exclusion{}
		j.excluded[node] = x
	}
	// A node that is full (another origin got there first; our view of it
	// lags) is busy, not broken: no breaker, no used-up remote attempt, and
	// only a short capacity retry cooldown (not a 1-5m failure exclusion).
	var ae *AdmitError
	busy := errors.As(err, &ae) && (ae.Code == "busy" || ae.Code == "max_jobs")
	// A node whose accept rule refuses the job (SPEC §6.11) is not broken
	// either; the job just never goes there until the rule changes.
	refused := errors.As(err, &ae) && ae.Code == "refused"
	x.msg = msg
	if busy {
		x.busyFails++
		x.busy = true
		x.wait = busyBackoffBase << min(x.busyFails-1, 2)
		if x.wait > busyBackoffMax {
			x.wait = busyBackoffMax
		}
		x.until = now.Add(x.wait)
	} else {
		x.fails++
		x.busyFails = 0
		x.busy = false
		x.wait = failBackoffBase << min(x.fails-1, 8)
		if x.wait > failBackoffMax {
			x.wait = failBackoffMax
		}
		x.until = now.Add(x.wait)
		if !refused && x.until.After(j.backoffUntil) {
			j.backoffUntil = x.until
		}
	}
	var te *TreeError
	tree := errors.As(err, &te)
	var oe *OriginError
	if errors.As(err, &oe) {
		// Counted as the job's failed remote start (it may fall back
		// here), never against the node or the tree.
		j.originOnlyNow, j.originFailure = true, msg
		j.rejects++
	} else if node != s.opts.Origin && !busy && !refused {
		j.rejects++
		switch {
		case tree && te.Moved:
			// The tree moved under the sync: nobody's fault, not the
			// node's and not the tree's there. No breaker: the job's own
			// exclusion and backoff bound its retries, and the other jobs
			// of the tree are not benched on that node once it holds
			// still (review F-6).
		case tree:
			// The tree's own failure: it backs off there, the node stays
			// for every other job.
			key := te.Root + "\x00" + node
			b := s.treeBrk[key]
			if b == nil {
				b = &breaker{}
				s.treeBrk[key] = b
			}
			if b.trip(msg, now) {
				s.opts.Logf("scheduler: %d starts in a row of %s failed on %s (%s): that tree's jobs wait %s there; %s stays for others",
					b.fails, te.Root, node, msg, b.cooldown, node)
			}
		default:
			if n := s.nodes[node]; n != nil {
				s.tripBreaker(n, msg, now)
			}
		}
	}
	j.requeued = true
	j.shape = ""
	j.t = newTicket(jobID)
	if !s.canStillRun(j, now) {
		delete(s.jobs, jobID)
		reason := fmt.Sprintf("%s failed to start the job (%s) and no other node can run it", node, msg)
		if j.originOnlyNow {
			reason = fmt.Sprintf("%s failed to start the job (%s); no other machine is tried, because the cause is this machine's own", node, msg)
		}
		switch {
		case tree && te.Moved:
			// The working tree moved under the sync: the message says so
			// and that a run will do; no node is to blame or to avoid.
			reason = msg
		case j.req.Prefer == proto.PreferRemote:
			reason += "; rerun without --remote to run it here"
		case j.noFallback:
			reason += "; rerun without --no-fallback to run it here"
		}
		j.t.resolve(Placement{}, &UnplaceableError{Reason: reason})
		return j.t
	}
	s.enqueueOwner(j)
	s.dispatch(now)
	return j.t
}

// canStillRun reports whether any node is still allowed for the job after
// failed starts (ignoring transient state such as resources or offline).
// A node that failed counts as gone here although it is tried again after
// its backoff: a job that may run nowhere else (--remote, --no-fallback)
// fails now, so its caller can decide, instead of waiting for a node that
// just failed it.
func (s *sched) canStillRun(j *sjob, now time.Time) bool {
	for name := range s.nodes {
		if x := j.excluded[name]; x != nil && !x.busy {
			continue
		}
		if j.originOnlyNow && name == s.opts.Origin && !s.couldEverRunHere(j, now) {
			continue // it would wait here for ever
		}
		if s.policyAllows(j, name) && s.needsMet(j, name) && (name == s.opts.Origin || !s.remoteHeld(j, now)) {
			return true
		}
	}
	return false
}

// couldEverRunHere reports whether the origin lacks nothing the job needs
// for good (a GPU, a runtime of its OS, a toolchain, what it --needs).
func (s *sched) couldEverRunHere(j *sjob, now time.Time) bool {
	if s.nodes[s.opts.Origin] == nil {
		return false
	}
	_, why := s.eligible(j, s.view(s.opts.Origin, now), now)
	return why == nil || why.kind != whyGPU && why.kind != whyRuntime && why.kind != whyToolchain && why.kind != whyNeeds
}

func (s *sched) tripBreaker(n *nodeEntry, msg string, now time.Time) {
	if n.brk.trip(msg, now) {
		s.opts.Logf("scheduler: %s failed %d starts in a row (%s); not placing jobs there for %s", n.st.Info.Name, n.brk.fails, msg, n.brk.cooldown)
	}
}

// trip counts a failed start. From breakerThreshold in a row it opens for
// a cool-down: breakerBaseCooldown, doubling at every failure right after
// one (the half-open probe failed), at most breakerMaxCooldown; the first
// start that succeeds closes it (Release). It reports whether it opened.
func (b *breaker) trip(msg string, now time.Time) bool {
	b.fails++
	b.lastErr = msg
	if b.fails < breakerThreshold {
		return false
	}
	if b.cooldown == 0 {
		b.cooldown = breakerBaseCooldown
	} else if now.After(b.openUntil) {
		// Failed again right after a cool-down (half-open probe): back off.
		b.cooldown *= 2
		if b.cooldown > breakerMaxCooldown {
			b.cooldown = breakerMaxCooldown
		}
	}
	b.openUntil = now.Add(b.cooldown)
	return true
}

func (s *sched) UpdateNode(n proto.NodeState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := n.Info.Name
	if name == "" {
		return
	}
	e := s.nodes[name]
	if e == nil {
		// A new entry is judged empty only after a reading of its own, as
		// after a job's end: jobs there may not be restored yet.
		e = &nodeEntry{allocs: map[string]*allocation{}, lastEnd: s.opts.Now(), endReading: n.Metrics.Time}
		s.nodes[name] = e
	}
	prev := e.st
	if endedThere(prev, n) {
		e.lastEnd, e.endReading = s.opts.Now(), prev.Metrics.Time
	}
	e.st = n
	// Fresh state from this node (newer metrics, a finished job, or freed
	// repo slots) clears transient capacity-busy exclusions so waiting jobs
	// can reconsider the node immediately without waiting out the cooldown.
	if n.Metrics.Time.After(prev.Metrics.Time) || endedThere(prev, n) || slotsFreed(prev.Slots, n.Slots) || len(n.Unread) < len(prev.Unread) {
		for _, j := range s.jobs {
			if j.alloc == nil && j.excluded != nil {
				if x := j.excluded[name]; x != nil && x.busy {
					if x.fails == 0 {
						delete(j.excluded, name)
					} else {
						x.until = time.Time{}
						x.busy = false
						x.busyFails = 0
					}
				}
			}
		}
	}
	for _, a := range e.allocs {
		if !a.vmKnown {
			a.vm, a.vmKnown = runsInVM(n.Info, a.rt)
		}
	}
	s.dispatch(s.opts.Now())
}

// slotsFreed reports whether any repository has fewer busy slots than before.
func slotsFreed(old, cur *proto.SlotState) bool {
	if old == nil || len(old.Repos) == 0 {
		return false
	}
	curBusy := map[string]int{}
	if cur != nil {
		for _, r := range cur.Repos {
			curBusy[r.Repo+"|"+r.Loc] = r.Busy
		}
	}
	for _, r := range old.Repos {
		if curBusy[r.Repo+"|"+r.Loc] < r.Busy {
			return true
		}
	}
	return false
}

// endedThere reports whether a job the node reported before is gone from
// its report.
func endedThere(old, cur proto.NodeState) bool {
	if cur.Running < old.Running {
		return true
	}
	now := make(map[string]bool, len(cur.AllocatedJobs))
	for _, id := range cur.AllocatedJobs {
		now[id] = true
	}
	for _, id := range old.AllocatedJobs {
		if !now[id] {
			return true
		}
	}
	return false
}

func (s *sched) RemoveNode(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, name)
	delete(s.holds, name)
	s.dispatch(s.opts.Now())
}

func (s *sched) SetPriority(jobID string, p proto.Priority) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jobID]
	if j == nil || j.alloc != nil {
		return
	}
	if _, ok := prioWeight[p]; !ok {
		return
	}
	j.prio = p
	j.shape = ""
	s.dispatch(s.opts.Now())
}

func (s *sched) Kick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatch(s.opts.Now())
}

func (s *sched) Tick(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.opts.Now()
	}
	s.dispatch(now)
}

func (s *sched) UpdateJobUsage(jobID string, live proto.Resources) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.foreign[jobID]
	if a == nil {
		if j := s.jobs[jobID]; j != nil {
			a = j.alloc
		}
	}
	if a == nil {
		return
	}
	a.observe(live, s.opts.Now())
}

func (s *sched) learnSyncCost(repo, node string, sec float64) {
	k := repo + "\x00" + node
	c := s.syncCost[k]
	if c == nil {
		c = &costEWMA{}
		s.syncCost[k] = c
	}
	if c.n == 0 {
		c.v = sec
	} else {
		c.v = 0.3*sec + 0.7*c.v
	}
	c.n++
}

func (s *sched) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	snap := Snapshot{
		Queue:         append([]string(nil), s.order...),
		Reasons:       make(map[string]string, len(s.order)),
		WaitFor:       make(map[string]string, len(s.order)),
		Allocated:     make(map[string]proto.Resources, len(s.nodes)),
		Booked:        make(map[string]proto.Resources, len(s.nodes)),
		BookedByAsk:   map[string]proto.Resources{},
		InUse:         make(map[string]proto.Resources, len(s.nodes)),
		Free:          make(map[string]proto.Resources, len(s.nodes)),
		FreeByRuntime: map[string]map[proto.RuntimeKind]proto.Resources{},
		Guard:         map[string]map[proto.RuntimeKind]string{},
		Running:       make(map[string]int, len(s.nodes)),
		Jobs:          make(map[string][]string, len(s.nodes)),
		Unavailable:   map[string]string{},
		Placements:    map[string]Placement{},
	}
	for _, id := range s.order {
		if j := s.jobs[id]; j != nil {
			snap.Reasons[id] = j.reason
			snap.WaitFor[id] = j.waitFor
		}
	}
	for _, name := range s.nodeNames() {
		v := s.view(name, now)
		// What the jobs there asked for (as before), and their bookings.
		snap.Allocated[name] = proto.Resources{CPUs: v.host.askCPU, Mem: v.host.askMem}
		snap.Booked[name] = proto.Resources{CPUs: v.host.allocCPU, Mem: v.host.allocMem}
		if v.self {
			snap.BookedByAsk[name] = v.byAsk
		}
		// Free is what a job of the node's hold class gets (SPEC §6.12):
		// room lent from its hold counts as free.
		fv := v.forClass()
		snap.Free[name] = proto.Resources{CPUs: nonNeg(fv.host.freeCPU()), Mem: max(0, fv.host.freeMem())}
		if v.vm != nil {
			snap.FreeByRuntime[name] = map[proto.RuntimeKind]proto.Resources{v.vmRT.rt.Kind: fv.room(fv.vmRT)}
			w := guardWords(v.vmGuard)
			if w == "" && v.vmWhy != "" && v.hostBoundsVM() {
				// The rule before binds: the node does not say what the VM
				// holds (SPEC §6.3).
				w = "what its VM holds is not measured: " + v.vmWhy
			}
			if w != "" {
				snap.Guard[name] = map[proto.RuntimeKind]string{v.vmRT.rt.Kind: w}
			}
			if n := v.vm.othersBooked; n > 0 {
				if snap.OthersCounted == nil {
					snap.OthersCounted = map[string]map[proto.RuntimeKind]int64{}
				}
				snap.OthersCounted[name] = map[proto.RuntimeKind]int64{v.vmRT.rt.Kind: n}
			}
		}
		snap.Running[name] = v.running
		if r := v.e.st.AcceptRule; r != nil && r.Hold != nil {
			if snap.HoldInUse == nil {
				snap.HoldInUse = map[string]proto.Resources{}
			}
			snap.HoldInUse[name] = v.classUse
		}
		if name == s.opts.Origin && (holdLend(v.e.st) != nil || len(v.loans) > 0) {
			open, why := s.holdLendState(now)
			jobs, final := v.loansReport()
			snap.HoldLoans = &proto.HoldLoans{Open: open, Why: why, Jobs: jobs, Final: final, CountsUse: true}
			snap.HoldLoans.FinalOpen, snap.HoldLoans.FinalWhy = s.finalLoanState(now)
			if room, kept, ok := v.loanRoomNow(); ok && open && (v.classUse.CPUs > 0 || v.classUse.Mem > 0) {
				n := proto.DefaultHoldClassAtOnce
				if !holdLend(v.e.st).KeepsSide() {
					n = 1
				}
				snap.HoldLoans.Beside = &proto.HoldBeside{Room: room, Kept: kept, ClassAtOnce: n}
			}
		}
		var use proto.Resources
		for _, a := range v.e.allocs {
			if a.live != nil {
				use.CPUs += a.live.CPUs
				use.Mem += a.live.Mem
			}
		}
		snap.InUse[name] = use
		ids := make([]string, 0, len(v.e.allocs))
		for id := range v.e.allocs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		snap.Jobs[name] = ids
		if r := s.breakerReason(v.e, now); r != "" {
			snap.Unavailable[name] = r
		}
	}
	for id, j := range s.jobs {
		if j.alloc != nil {
			pl := j.alloc.pl
			pl.Booked = j.alloc.book
			snap.Placements[id] = pl
		}
	}
	return snap
}

func nonNeg(x float64) float64 {
	if x < 0 {
		return 0
	}
	return x
}
