package scheduler

import (
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// cand is one (node, runtime) that may run a job.
type cand struct {
	v   *nodeView
	rt  rtView
	cpu float64 // CPU need clamped to the runtime's size
	mem int64
	// needCPU and needMem are what must fit: cpu and mem plus the room
	// the node holds back from this job (held, SPEC §6.12). The job is
	// booked with cpu and mem only.
	needCPU float64
	needMem int64
	held    proto.Resources
	// ak is the job's ask (its placement alloc and cap basis) with the
	// held room, for the checks by asks; mem above is its booking, which
	// is less where the node lends it memory from admission (SPEC §6.3).
	ak        ask
	holdClass bool
	noMemLend bool
	// outside: the job is outside the node's hold class, which holds room
	// back from it (held may be nothing while the class's own jobs use
	// the hold).
	outside    bool
	hold       proto.Resources // the whole hold when outside (waitFor gives it back as class jobs end)
	fits       bool
	fitsNoHold bool
	oversize   bool    // larger than the runtime could ever hold
	run        float64 // expected run seconds there
	press      pressure
	overhead   float64 // sync + setup seconds
	wait       float64 // seconds until it fits (0 when it fits)
	// passes is the held job this candidate may go ahead of (backfill.go),
	// passFirst whether it ends before that one can start, passNote why
	// it cannot delay it.
	passes, passNote string
	passFirst        bool
	// noSlot: the node has no free workspace slot for the job's
	// repository (slots.go); the reason's words.
	noSlot string
	// capRoom: a typical-booked job (Estimate.Typical) that fits by its
	// booking but where the runtime's free memory does not hold its
	// default cap floor: why it waits (capFloorShort).
	capRoom string
	// loan: it fits only in room the node holds for a class it is not
	// of, which the node lends to it until a job of the class needs it
	// (SPEC §6.12, holdloan.go).
	loan bool
	// underReserve: a small origin-only job that fits only with the
	// origin's reserve CPUs, or half its memory reserve, given back
	// (underreserve.go).
	underReserve bool
	// underReserveMem: it needs the reserve's memory, not only its CPUs:
	// it runs under a cap of its own outside kran.slice (Placement.
	// UnderReserve).
	underReserveMem bool
	// elsewhere: the node prefers jobs outside its hold class elsewhere
	// while a job of the class runs there (accept.hold.prefer_elsewhere,
	// SPEC §6.12), and this job is outside it: the last choice.
	elsewhere bool
}

func (c *cand) total() float64 { return c.run + c.overhead }

func (c *cand) label() string {
	if c.rt.vm {
		return c.v.name + " (Linux container)"
	}
	return c.v.name
}

// dispatch places every queued job that can run now, in fair order, and
// refreshes the reasons of the rest. Callers hold s.mu.
func (s *sched) dispatch(now time.Time) {
	names := s.nodeNames()
	views := make(map[string]*nodeView, len(names))
	for _, n := range names {
		views[n] = s.view(n, now)
		views[n].seeEmpty(now)
		views[n].seeUsual(now)
	}
	queue := s.ordered(now)
	holds := map[string]hold{}
	order := s.order[:0]
	// Within a pass free resources only shrink, so a job shape that fits
	// nowhere keeps fitting nowhere until a placement or hold changes the
	// numbers its reason quotes. Deep queues of similar jobs (agent
	// bursts) then cost one evaluation per shape, not per job.
	memo := map[string][2]string{}
	anyFinal := false
	for _, v := range views {
		for _, l := range v.loans {
			anyFinal = anyFinal || l.final
		}
	}
	for _, j := range queue {
		if why := s.refusedEverywhere(j); why != "" {
			s.removeQueued(j)
			j.t.resolve(Placement{}, &UnplaceableError{Reason: why})
			continue
		}
		if j.req.Has(proto.NeedRootlessEngine) {
			// The machine it waited for read "blocked", or went to an
			// older kran: it fails now with every machine named, instead
			// of waiting for a reading that does not come (SPEC §6.15).
			if why := s.rootlessNowhere(j); why != "" {
				s.removeQueued(j)
				j.t.resolve(Placement{}, &UnplaceableError{Reason: why})
				continue
			}
		}
		key := ""
		// A final loan yields to a class job by that job's own arrival
		// (SPEC §6.12): such jobs are judged one by one.
		if anyFinal {
			key = "-"
		}
		// While a node is held, whether a job may pass the held one depends
		// on its duration and sync cost too, which the shape leaves out.
		if key == "" && len(j.excluded) == 0 && now.Sub(j.queuedAt) < s.opts.StarvationAfter && len(holds) == 0 {
			if j.shape == "" {
				j.shape = j.shapeKey()
			}
			key = j.shape
			if r, ok := memo[key]; ok {
				j.reason, j.waitFor = r[0], r[1]
				order = append(order, j.id)
				continue
			}
		}
		key = strings.TrimPrefix(key, "-")
		undo := s.yieldViews(j, views, now)
		res := s.tryByPriority(j, views, names, now, holds, false)
		placedOn := ""
		if j.alloc != nil {
			placedOn = j.alloc.node
		}
		undo(placedOn)
		switch res {
		case placedJob, heldNode:
			clear(memo)
		case noFitAnywhere:
			if key != "" {
				memo[key] = [2]string{j.reason, j.waitFor}
			}
		}
		if res == placedJob {
			continue
		}
		order = append(order, j.id)
	}
	// Told at the end: a job of a higher priority may have taken over the
	// hold of one already judged.
	s.order = order[:0]
	for _, id := range order {
		if j := s.jobs[id]; j != nil && j.alloc == nil {
			s.order = append(s.order, id)
			j.t.push(j.reason)
		}
	}
	s.holds = holds
	s.advanceVirtualTime()
}

// waitingSince is when j counts as queued among the starving jobs: one of high
// priority has its turn before the others that came up to highLead before it, and
// after every one that waited longer.
func (j *sjob) waitingSince() time.Time {
	if j.prio == proto.PriorityHigh {
		return j.queuedAt.Add(-highLead)
	}
	return j.queuedAt
}

// ordered returns queued jobs in dispatch order: starving jobs (queued
// longer than StarvationAfter) by waitingSince; then jobs re-queued after a
// failed start; then weighted fair queueing across owners, where an owner's
// k-th job (by priority, then FIFO) gets tag vt(owner) + Σ 1/weight.
func (s *sched) ordered(now time.Time) []*sjob {
	byOwner := map[string][]*sjob{}
	for _, j := range s.jobs {
		if j.alloc == nil {
			byOwner[j.owner] = append(byOwner[j.owner], j)
		}
	}
	type entry struct {
		j     *sjob
		class int
		tag   float64
	}
	var all []entry
	for owner, js := range byOwner {
		sort.Slice(js, func(a, b int) bool {
			if prioRank[js[a].prio] != prioRank[js[b].prio] {
				return prioRank[js[a].prio] > prioRank[js[b].prio]
			}
			return js[a].seq < js[b].seq
		})
		tag := s.owners[owner].vt
		for _, j := range js {
			tag += 1 / prioWeight[j.prio]
			class := 2
			switch {
			case j.attempt > 1:
				// Started again after kran's lending ended it: in front
				// (SPEC §6.1 step 8).
				class = -1
			case now.Sub(j.queuedAt) >= s.opts.StarvationAfter:
				class = 0
			case j.requeued:
				class = 1
			}
			all = append(all, entry{j, class, tag})
		}
	}
	sort.Slice(all, func(a, b int) bool {
		x, y := all[a], all[b]
		if x.class != y.class {
			return x.class < y.class
		}
		if a, b := x.j.waitingSince(), y.j.waitingSince(); x.class == 0 && !a.Equal(b) {
			return a.Before(b)
		}
		if x.class == 2 && x.tag != y.tag {
			return x.tag < y.tag
		}
		return x.j.seq < y.j.seq
	})
	out := make([]*sjob, len(all))
	for i, e := range all {
		out[i] = e.j
	}
	return out
}

func (s *sched) advanceVirtualTime() {
	minVT, maxVT := math.Inf(1), s.vnow
	for _, o := range s.owners {
		if o.queued > 0 && o.vt < minVT {
			minVT = o.vt
		}
		if o.vt > maxVT {
			maxVT = o.vt
		}
	}
	if math.IsInf(minVT, 1) {
		s.vnow = maxVT
	} else if minVT > s.vnow {
		s.vnow = minVT
	}
	for k, o := range s.owners {
		if o.queued == 0 && o.vt <= s.vnow {
			delete(s.owners, k) // would restart at vnow anyway
		}
	}
}

func (s *sched) speed(j *sjob, v *nodeView) float64 {
	if v.self {
		return 1
	}
	if s.opts.Speed != nil {
		// Exactly 1 means "unknown" in the estimator's contract; fall
		// through to the benchmark prior then.
		if sp := s.opts.Speed(j.fp, v.name); sp > 0 && sp != 1 {
			return sp
		}
	}
	if o := s.nodes[s.opts.Origin]; o != nil {
		so, sn := o.st.Info.SingleCoreScore, v.e.st.Info.SingleCoreScore
		if so > 0 && sn > 0 {
			return math.Min(5, math.Max(0.2, so/sn))
		}
	}
	return 1
}

// syncSeconds is the expected sync + setup time of the job's workspace on
// a remote node: learned per repo and node from finished jobs, else a
// cold-start guess from the link's RTT and bandwidth.
func (s *sched) syncSeconds(j *sjob, v *nodeView) float64 {
	if v.self {
		return 0
	}
	if s.opts.SyncCost != nil {
		return math.Max(0, s.opts.SyncCost(j.repo, v.name))
	}
	if c := s.syncCost[j.repo+"\x00"+v.name]; c != nil && j.repo != "" {
		return c.v
	}
	rtt := v.e.st.Link.RTTMillis / 1000
	if rtt <= 0 {
		rtt = 0.01
	}
	bw := v.e.st.Link.BandwidthBps
	if bw <= 0 {
		bw = 20e6
	}
	// First sync of a repo: ~50 MB of sources and a dependency install.
	return 1 + 10*rtt + 50e6/bw + 15
}

func (s *sched) candidate(j *sjob, v *nodeView, rt rtView, now time.Time) *cand {
	c := &cand{v: v, rt: rt, mem: j.est.Mem}
	cpus := j.est.CPUs
	if !v.e.st.MeasuredBooking {
		// A node that does not book by measurement (older) derives the
		// job's cap from its booking: there it is booked at its flag, as
		// before (SPEC §6.6).
		if j.req.Mem > 0 {
			c.mem = j.req.Mem
		}
		if j.req.CPUs > 0 {
			cpus = j.req.CPUs
		}
	}
	c.cpu = math.Min(cpus, v.capCPU(rt))
	c.held = v.heldFrom(j.accept)
	c.hold = v.e.st.AcceptRule.HeldFrom(j.accept)
	c.outside = c.hold != (proto.Resources{})
	c.oversize = c.mem > v.capMem(rt)
	// Booked at its learned need from admission where the node lends it
	// memory (SPEC §6.3); the ask stays its alloc and cap basis.
	c.holdClass = inHoldClass(v.e.st, j.accept)
	c.elsewhere = prefersElsewhere(v, j.accept)
	c.noMemLend = noMemLendOn(v.e.st, rt.rt.Kind)
	besideFixed := j.mayBorrow && rt.rt.Kind == proto.RuntimeContainer && v.fixedNative
	c.ak = ask{cpu: c.cpu, mem: c.mem, held: c.held, noBorrow: !mayBorrowOn(v.e.st, j.mayBorrow, c.holdClass, c.noMemLend) || besideFixed,
		holds: nodeHolds(v.e.st) && j.mayBorrow && !c.holdClass, besideFixed: besideFixed}
	c.mem = admissionMem(v.e.st, rt.rt.Kind, rt.vm, c.mem, admissionNeed(j.est), c.noMemLend)
	c.needCPU, c.needMem = c.cpu+c.held.CPUs, c.mem+c.held.Mem
	if !c.oversize {
		c.fits = v.fits(rt, c.needCPU, c.needMem, c.ak, false)
		c.fitsNoHold = c.fits || v.fits(rt, c.needCPU, c.needMem, c.ak, true)
		if c.outside && !c.fits && s.mayLoan(j, v) && withinHold(proto.Resources{CPUs: c.cpu, Mem: c.mem}, v.loanRoom(c.held, c.hold), c.hold) {
			// On loan: the held room may take it while no job of the class
			// needs it, never more than what is left of it (SPEC §6.12).
			ak := c.ak
			ak.held = proto.Resources{}
			if v.fits(rt, c.cpu, c.mem, ak, false) {
				c.fits, c.fitsNoHold, c.loan = true, true, true
				c.held, c.hold, c.ak, c.needCPU, c.needMem = proto.Resources{}, proto.Resources{}, ak, c.cpu, c.mem
			}
		}
	}
	if !c.fitsNoHold && !c.oversize && smallHere(j, v, c.ak) && !(isShort(j.est) && v.fitsShort(rt, c.needCPU, c.needMem, c.ak, false)) {
		// What the caller would otherwise run in its own shell may start
		// under the origin's reserve (underreserve.go). A job that fits but
		// for room held for another is mayPass's to decide, as ever, and
		// a short job the short-job rule places (tryPlace) is its own.
		if f, fnh, mem := v.fitUnderReserve(rt, c.needCPU, c.needMem, c.ak); fnh {
			c.fits, c.fitsNoHold, c.underReserve, c.underReserveMem = f, fnh, true, mem
		}
	}
	if !v.self {
		if free, capacity := v.slotsFree(j.repo, rt); free <= 0 {
			// No free workspace slot: not a candidate until one frees.
			c.fits, c.fitsNoHold, c.noSlot = false, false, noSlotReason(v.name, capacity)
		}
	}
	if (c.fits || c.fitsNoHold) && !c.underReserveMem {
		// A job under the reserve starts with a cap of its own (the
		// daemon's local envelope): the floor is not its bound.
		if why := v.capFloorShort(rt, j.est, j.req, c.mem); why != "" {
			c.fits, c.fitsNoHold, c.capRoom = false, false, why
		}
	}
	// A job squeezed onto fewer cores than it would use runs longer, and
	// so does one on a node with real CPU/memory/I/O contention. Use max of
	// convex load contention and measured PSI/load slowdown (never multiply
	// correlated penalties).
	c.press = noPressure()
	slow := 1.0
	if !s.ignorePressure {
		c.press = v.pressure(rt)
		slow = math.Max(c.press.slow, loadContention(v.effectiveUtil(rt)))
	}
	c.run = j.est.Duration * s.speed(j, v) * (j.est.CPUs / c.cpu) * slow
	c.overhead = s.syncSeconds(j, v)
	switch {
	case c.fits:
	case c.oversize:
		c.wait = math.Inf(1)
	case c.noSlot != "":
		c.wait = math.Max(v.slotWait(j.repo, rt, now), v.waitFor(rt, c.cpu, c.mem, c.hold, c.ak, now))
	case c.capRoom != "":
		// Until its cap floor fits as a booking would (an estimate).
		c.wait = v.waitFor(rt, c.cpu, max(c.mem, capFloor(rt, c.mem, v)), c.hold, c.ak, now)
	default:
		c.wait = v.waitFor(rt, c.cpu, c.mem, c.hold, c.ak, now)
	}
	return c
}

// capFloor is the free-memory admission floor for a first run booked at its
// family's typical need: twice its booking, at least min(4 GiB, half the
// runtime's usable memory), and at most the runtime's usable memory. This
// protects first-run jobs from starting on packed nodes with tight caps while
// not blocking lightweight (~500 MiB) jobs on moderate-memory peers (e.g.
// 12-16 GiB machines with 5-6 GiB free).
func capFloor(rt rtView, mem int64, v *nodeView) int64 {
	capMem := v.capMem(rt)
	base := min(4*gib, capMem/2)
	return min(max(2*mem, base), capMem)
}

// capFloorShort says why a job booked at its family's typical need
// (Estimate.Typical: a first run, no --mem) may not start in rt now, "" when
// it may: the runtime's measured free memory (its available memory less the
// owner's reserve, not less what other jobs booked) must hold its default
// cap floor. The node bounds that cap by the memory free at the job's start
// (proto.DefaultMemCap); without this a first run booked low would start
// on a packed machine with a cap near its booking and be ended where the
// family's high mark had made it wait and run (review of the family
// figure, B1). A job whose memory a cap does not bound is exempt: a native
// job on Linux runs in kran.slice there, without a cap of its own.
func (v *nodeView) capFloorShort(rt rtView, est proto.Estimate, req proto.Requirements, mem int64) string {
	if !est.Typical || req.Mem > 0 {
		return ""
	}
	if rt.rt.Kind != proto.RuntimeContainer && v.e.st.Info.OS == "linux" {
		return ""
	}
	p := &v.host
	if v.inVM(rt) {
		p = v.vm
	}
	if p.liveMem >= unlimited {
		return "" // no reading: the live bound does not apply either
	}
	room := p.liveMem + p.livePending - p.holdLive
	floor := capFloor(rt, mem, v)
	if room >= floor {
		return ""
	}
	where := v.name
	if p == v.vm {
		where += "'s Linux VM"
	}
	return fmt.Sprintf("%s has %s free (less its reserve), and a first run booked at its family's typical %s starts only where its memory cap of %s is free",
		where, fmtBytes(max(0, room)), fmtBytes(mem), fmtBytes(floor))
}

// tieHash provides a deterministic per-(jobID, node) ordering to break
// near-ties across equally idle remote peers so independent origins do not
// thundering-herd onto the alphabetically first machine.
func tieHash(jobID, node string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(jobID))
	h.Write([]byte{0})
	h.Write([]byte(node))
	return h.Sum64()
}

// candKey computes a pure per-candidate sort key relative to the pass's
// minimum remote completion time (minRemoteTotal). Comparing candKeys
// lexicographically guarantees a strict weak ordering (transitive,
// antisymmetric, irreflexive) for sort.SliceStable while snapping remote peers
// within 3% of minRemoteTotal into a single near-tie band ordered by 2%
// utilization buckets, 2% load buckets, and deterministic FNV-64a tieHash.
type candKey struct {
	effTotalRound float64
	isRemote      bool
	near          bool
	utilBucket    int
	loadBucket    int
	hash          uint64
	load          float64
	isContainer   bool
	name          string
}

func makeCandKey(jobID string, minRemoteTotal float64, c *cand) candKey {
	t := c.total()
	near := !c.v.self && minRemoteTotal > 0 && t <= minRemoteTotal*1.03
	eff := t
	if near {
		eff = minRemoteTotal
	}
	k := candKey{
		effTotalRound: math.Round(eff * 100),
		isRemote:      !c.v.self,
		near:          near,
		load:          c.v.load(),
		isContainer:   c.rt.rt.Kind != proto.RuntimeNative,
		name:          c.v.name,
	}
	if near {
		k.utilBucket = int(math.Floor(c.v.effectiveUtil(c.rt) / 0.02))
		k.loadBucket = int(math.Floor(k.load / 0.02))
		k.hash = tieHash(jobID, c.v.name)
	}
	return k
}

// betterFor orders candidates for jobID with a strict weak ordering relative
// to minRemoteTotal: expected completion time (with a transitive 3% near-tie
// band across remote peers ordered by 2% effective-utilization buckets, 2%
// load buckets, and deterministic per-job hash), origin preference on ties,
// native runtime over container, then name.
func betterFor(jobID string, minRemoteTotal float64, a, b *cand) bool {
	ka, kb := makeCandKey(jobID, minRemoteTotal, a), makeCandKey(jobID, minRemoteTotal, b)
	if ka.effTotalRound != kb.effTotalRound {
		return ka.effTotalRound < kb.effTotalRound
	}
	if ka.isRemote != kb.isRemote {
		return !ka.isRemote // origin wins exact ties
	}
	if ka.near != kb.near {
		// Compare band membership explicitly before branching on intra-band
		// vs out-of-band tie-breakers so rounding boundaries (e.g. 0.100s vs
		// 0.102s vs 0.104s all rounding to 10 cs) can never form a cycle.
		return ka.near
	}
	if ka.near {
		if ka.utilBucket != kb.utilBucket {
			return ka.utilBucket < kb.utilBucket
		}
		if ka.loadBucket != kb.loadBucket {
			return ka.loadBucket < kb.loadBucket
		}
		if ka.hash != kb.hash {
			return ka.hash < kb.hash
		}
	} else if ka.load != kb.load {
		return ka.load < kb.load
	}
	if ka.isContainer != kb.isContainer {
		return !ka.isContainer
	}
	return ka.name < kb.name
}

type outcome int

const (
	placedJob     outcome = iota
	heldNode              // not placed; a starving job now holds a node
	noFitAnywhere         // not placed; the verdict depends only on the job's shape
	deferred              // not placed; chose to wait for a better node
)

// shapeKey identifies jobs that admission and reasons treat identically.
func (j *sjob) shapeKey() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%g|%d|%t|%s|%s|%t|%s|%t|%s|%s", j.est.CPUs, j.est.Mem, isShort(j.est),
		j.req.Prefer, j.req.Node, j.req.GPU, j.req.OS, j.req.OriginOnly, j.req.OriginOnlyReason, j.prio)
	// What an accept rule or a held room judges (SPEC §6.11, §6.12): two
	// jobs that differ there may get different verdicts on one machine.
	fmt.Fprintf(&b, "|%s:%s", j.accept.Owner.Kind, j.accept.Owner.ID)
	// Eligibility flags omitted from earlier versions: --needs, under-reserve
	// capability, no-docker, local-only fallback, --no-fallback after reject,
	// and ResultOnly.
	fmt.Fprintf(&b, "|el:%t:%t:%t:%s:%t:%t:%t",
		j.req.UnderReserveOK, j.req.NoDocker, j.originOnlyNow, j.originFailure,
		j.noFallback, j.rejects > 0, j.est.ResultOnly)
	if len(j.req.Needs) > 0 {
		needs := append([]string(nil), j.req.Needs...)
		sort.Strings(needs)
		for _, nd := range needs {
			b.WriteString("|n:" + nd)
		}
	}
	// The repository: its workspace slots on a node may be full while
	// another repository's are not (SPEC §6.7).
	b.WriteString("|r:" + j.repo)
	// The working tree: its own failed starts may back it off a node
	// that stays for other trees of the repository.
	b.WriteString("|w:" + j.root)
	// The flags: a node that does not book by measurement books them
	// instead of the estimate (SPEC §6.6).
	fmt.Fprintf(&b, "|f:%g:%d", j.req.CPUs, j.req.Mem)
	// A typical-booked first run also needs its cap floor free.
	fmt.Fprintf(&b, "|t:%t", j.est.Typical)
	// What lending judges (SPEC §6.3): the admission booking follows the
	// learned need unless the job is firm, and only a job that may be
	// started again fits on lent memory.
	fmt.Fprintf(&b, "|m:%d:%v:%t:%t", j.est.LearnedMem, j.est.MemCurve, j.req.Firm, j.mayBorrow)
	// What a loan of held room judges (SPEC §6.12): the estimated run
	// against the bound, and the ends for the class so far.
	fmt.Fprintf(&b, "|hl:%g:%d:%g", j.est.Duration, j.req.HoldEvicted, j.req.HoldEvictedRan)
	if len(j.accept.Labels) > 0 {
		keys := make([]string, 0, len(j.accept.Labels))
		for k := range j.accept.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("|l:" + k + "=" + j.accept.Labels[k])
		}
	}
	if len(j.req.Toolchains) > 0 {
		keys := make([]string, 0, len(j.req.Toolchains))
		for k := range j.req.Toolchains {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("|" + k + "@" + j.req.Toolchains[k])
		}
	}
	return b.String()
}

// tryByPriority is tryPlace with the holds of jobs of a lower priority
// lifted: they do not count against j (SPEC §6.3).
func (s *sched) tryByPriority(j *sjob, views map[string]*nodeView, names []string, now time.Time, holds map[string]hold, displaced bool) outcome {
	lifted := s.liftLower(j, holds, displaced)
	res := s.tryPlace(j, views, names, now, holds)
	for _, node := range putBack(lifted, holds) {
		// j took the node over; the job that held it looks for another.
		h := lifted[node]
		o := s.jobs[h.job]
		if o == nil || o.alloc != nil {
			continue
		}
		if s.tryByPriority(o, views, names, now, holds, true) != heldNode && o.alloc == nil {
			o.reason += fmt.Sprintf("; %s is next for %s, which goes before it", node, j.id)
		}
	}
	return res
}

// tryPlace evaluates one queued job against current views; it places the
// job (updating views) or sets j.reason.
func (s *sched) tryPlace(j *sjob, views map[string]*nodeView, names []string, now time.Time, holds map[string]hold) outcome {
	var cands []*cand
	var whys []*ineligible
	for _, name := range names {
		v := views[name]
		if inHoldClass(v.e.st, j.accept) {
			// A job of the node's hold class sees the room lent to other
			// jobs as free: they end when it needs it (SPEC §6.12).
			v = v.forClass()
		}
		rts, why := s.eligible(j, v, now)
		if why != nil {
			whys = append(whys, why)
			continue
		}
		for _, rt := range rts {
			cands = append(cands, s.candidate(j, v, rt, now))
		}
	}
	if len(cands) == 0 {
		j.reason, j.waitFor = s.ineligibleReason(j, whys), proto.WaitNode
		return noFitAnywhere
	}

	var fits []*cand
	var selfCand *cand
	for _, c := range cands {
		if !c.fits && c.fitsNoHold {
			// Held for another job: it may still go ahead when that cannot
			// delay the held job (backfill.go).
			if s.mayPass(j, c, holds, now, true) {
				c.fits = true
			}
		}
		if c.fits {
			fits = append(fits, c)
		}
		if c.v.self && selfCand == nil {
			selfCand = c
		}
	}
	starving := now.Sub(j.queuedAt) >= s.opts.StarvationAfter

	// Short jobs prefer the origin when it can run them right now (zero
	// sync cost), using the relaxed fitsShort CPU allowance. If the origin
	// cannot start the job (e.g. below memory reserve or held room), fall
	// through to normal remote placement instead of trapping a short job
	// locally indefinitely.
	if selfCand != nil && isShort(j.est) && j.req.Node == "" && !selfCand.oversize {
		short := func(ignoreHolds bool) bool {
			return !selfCand.outside && selfCand.capRoom == "" && selfCand.v.capFloorShort(selfCand.rt, j.est, j.req, selfCand.mem) == "" &&
				selfCand.v.fitsShort(selfCand.rt, selfCand.needCPU, selfCand.needMem, selfCand.ak, ignoreHolds)
		}
		ok := selfCand.fits || short(false)
		if !ok {
			ok = s.mayPass(j, selfCand, holds, now, selfCand.fitsNoHold || short(true))
		}
		if ok {
			s.place(j, selfCand, now, fmt.Sprintf("here: est. %s, too short to send elsewhere", fmtDur(j.est.Duration)))
			return placedJob
		}
	}

	if len(fits) == 0 {
		return s.noFit(j, cands, whys, views, starving, now, holds)
	}
	// Held room on loan is the last choice: a job that fits anywhere
	// without it goes there (SPEC §6.12).
	if own := slicesFilter(fits, func(c *cand) bool { return !c.loan }); len(own) > 0 {
		fits = own
	}
	// So is a node that prefers jobs outside its hold class elsewhere
	// while the class runs there: never a refusal, only where the job
	// fits elsewhere as well (SPEC §6.12).
	if rest := slicesFilter(fits, func(c *cand) bool { return !c.elsewhere }); len(rest) > 0 {
		fits = rest
	}

	minRemoteTotal := math.Inf(1)
	for _, c := range fits {
		if !c.v.self {
			if t := c.total(); t < minRemoteTotal {
				minRemoteTotal = t
			}
		}
	}
	if math.IsInf(minRemoteTotal, 1) {
		minRemoteTotal = 0
	}
	sort.SliceStable(fits, func(a, b int) bool { return betterFor(j.id, minRemoteTotal, fits[a], fits[b]) })
	best := fits[0]
	if !best.v.self && selfCand != nil && selfCand.fits && !(selfCand.elsewhere && !best.elsewhere) {
		// Offload only when it saves real time over running here.
		hyst := math.Max(1, 0.05*selfCand.total())
		if best.total()+hyst >= selfCand.total() {
			best = selfCand
		}
	}

	// Start immediately whenever a feasible node fits: do not speculatively
	// defer jobs hoping a busy node frees up sooner (wait estimates remain
	// for user explanations and backfill).

	reason := s.placeReason(j, best, selfCand, cands, fits, whys)
	if best.v.self {
		if c, note := s.relieveOrigin(j, selfCand, fits); c != nil {
			best, reason = c, s.placeReason(j, c, selfCand, cands, fits, whys)+note
		}
	}
	s.place(j, best, now, reason)
	return placedJob
}

// noFit handles a job that fits nowhere right now.
func (s *sched) noFit(j *sjob, cands []*cand, whys []*ineligible, views map[string]*nodeView, starving bool, now time.Time, holds map[string]hold) outcome {
	allOversize := true
	for _, c := range cands {
		if !c.oversize {
			allOversize = false
		}
	}
	// Never classify a job as "larger than any node" or pick a smaller machine
	// to run an oversize job alone while a structurally eligible peer with
	// more memory capacity is merely sitting out a transient busy retry
	// cooldown (e.g. an 80 GiB job rejected as busy by a 64 GiB server must
	// wait 500ms instead of running alone on an 8 GiB laptop).
	if allOversize {
		var bestCandCap int64
		for _, c := range cands {
			if !c.outside && c.v.capMem(c.rt) > bestCandCap {
				bestCandCap = c.v.capMem(c.rt)
			}
		}
		wantOS := s.originOS()
		osAny := j.req.OS == proto.OSAny
		for _, w := range whys {
			x := j.excluded[w.node]
			if x == nil || !x.busy || !x.active(now) {
				continue
			}
			v := views[w.node]
			if v == nil || v.self {
				continue
			}
			st := v.e.st
			if st.Status != proto.NodeOnline || !st.Accepts || st.AcceptRule.Refuses(v.name, j.accept) != "" {
				continue
			}
			if !s.policyAllows(j, v.name) || (j.req.GPU && !s.gpuMatch(v.e)) || !s.needsMet(j, v.name) {
				continue
			}
			hold := st.AcceptRule.HeldFrom(j.accept)
			outside := hold != (proto.Resources{})
			for _, rt := range v.rts {
				if !osAny && wantOS != "" && rt.rt.OS != wantOS {
					continue
				}
				if j.req.GPU && rt.rt.Kind == proto.RuntimeContainer && !s.hasNvidia(v.e) {
					continue
				}
				if j.req.Has(proto.NeedRootlessEngine) && rt.rt.Kind != proto.RuntimeContainer {
					continue
				}
				if !rt.usable(st, j.accept) || missingToolchain(rt.rt, j.req.Toolchains) != "" {
					continue
				}
				capM := v.capMem(rt)
				capC := v.capCPU(rt)
				mem := j.est.Mem
				cpus := j.est.CPUs
				if !st.MeasuredBooking {
					if j.req.Mem > 0 {
						mem = j.req.Mem
					}
					if j.req.CPUs > 0 {
						cpus = j.req.CPUs
					}
				}
				admitMem := admissionMem(st, rt.rt.Kind, rt.vm, mem, admissionNeed(j.est), noMemLendOn(st, rt.rt.Kind))
				needCPU := math.Min(cpus, capC)
				if outside {
					// A peer holding room back from j cannot run an oversize
					// job alone (SPEC §6.12), but CAN run j normally when j
					// structurally fits beside the held room OR via an
					// eligible hold loan (withinHold + mayLoan).
					beside := mem <= capM && admitMem+hold.Mem <= capM && needCPU+hold.CPUs <= capC+1e-9
					loan := mem <= capM && s.mayLoan(j, v) && withinHold(proto.Resources{CPUs: needCPU, Mem: admitMem}, hold, hold)
					if beside || loan {
						allOversize = false
						break
					}
				} else if capM > bestCandCap {
					allOversize = false
					break
				}
			}
			if !allOversize {
				break
			}
		}
	}
	if allOversize {
		// Larger than any node: run alone on the largest instead of
		// queueing forever (SPEC §6.3), never on one that holds room back
		// from it (SPEC §6.12).
		var big *cand
		for _, c := range cands {
			if c.outside {
				continue
			}
			if big == nil || c.v.capMem(c.rt) > big.v.capMem(big.rt) {
				big = c
			}
		}
		if big == nil {
			j.reason = fmt.Sprintf("waiting: needs %s, more than any node has, and %s %s, so it cannot run alone there",
				fmtBytes(j.est.Mem), cands[0].v.name, cands[0].v.e.st.AcceptRule.Hold.Back())
			j.waitFor = proto.WaitHold
			return noFitAnywhere
		}
		capMem := big.v.capMem(big.rt)
		if big.v.empty(big.rt) {
			big.mem, big.ak.mem = capMem, capMem
			s.place(j, big, now, fmt.Sprintf("%s: needs %s, more than any node has; runs alone on the largest (%s)",
				big.label(), fmtBytes(j.est.Mem), fmtBytes(capMem)))
			return placedJob
		}
		j.reason = fmt.Sprintf("waiting: needs %s, more than any node has; will run alone on %s (%s) once its %d running jobs finish",
			fmtBytes(j.est.Mem), big.label(), fmtBytes(capMem), big.v.running)
		j.waitFor = proto.WaitMemory
		if starving && s.holdAll(j, big, holds) {
			j.reason += "; holding it"
			return heldNode
		}
		return noFitAnywhere
	}
	j.reason = s.resourceReason(j, cands) + otherReasons(whys)
	if s.maybeHold(j, cands, starving, now, holds) {
		return heldNode
	}
	return noFitAnywhere
}

// otherReasons lists nodes that are out for a temporary reason (status,
// failures, disk) after a resource reason: they are why the job does not
// simply go there. Permanent mismatches (no GPU, wrong OS) are left out;
// a machine the job's --needs skips is named, as the caller asked for it.
func otherReasons(whys []*ineligible) string {
	var parts []string
	// A paused runtime can have plenty of idle resources. Name it before
	// other exclusions so two offline peers cannot hide a cache pause.
	for _, w := range whys {
		if w.kind == whyCachePause && len(parts) < 2 {
			parts = append(parts, w.reason)
		}
	}
	for _, w := range whys {
		switch w.kind {
		case whyStatus, whyBreaker, whyDisk, whyFailed, whyIO, whyNeeds:
			if len(parts) < 2 {
				parts = append(parts, w.reason)
			}
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

// maybeHold makes a starving job's best node keep freed resources for it:
// later jobs in the pass see them as taken, so the starving job fits as
// soon as enough running jobs end (no starvation by a stream of small jobs).
func (s *sched) maybeHold(j *sjob, cands []*cand, starving bool, now time.Time, holds map[string]hold) bool {
	if !starving {
		return false
	}
	var target *cand
	noHold := ""
	for _, c := range cands {
		// Never a machine that holds room back from this job (SPEC §6.12):
		// it starts there only once its need plus that room is free, and
		// keeping the machine for it meanwhile would keep the class's own
		// jobs off the room held for them.
		if c.oversize || c.outside {
			continue
		}
		if _, taken := holds[c.v.name]; taken {
			continue
		}
		// Nor one where the job could not start with nothing but the jobs
		// running there gone: the machine would wait for nothing.
		if ok, room := c.couldStart(j, now); !ok {
			if noHold == "" {
				noHold = noHoldWords(c.v.name, room)
			}
			continue
		}
		if target == nil || c.wait < target.wait ||
			(c.wait == target.wait && math.IsInf(c.wait, 1) && c.v.capMem(c.rt) > target.v.capMem(target.rt)) {
			target = c
		}
	}
	if target == nil {
		j.reason += noHold
		return false
	}
	res := proto.Resources{CPUs: target.cpu, Mem: target.mem}
	// Held in the node's view and in the one its hold class is judged
	// against (holdloan.go): every later job of the pass sees it (review
	// R8).
	var took []heldRoom
	for _, w := range target.v.twins() {
		took = append(took, w.hold(target.rt, res))
	}
	holds[target.v.name] = hold{job: j.id, res: res, ask: proto.Resources{CPUs: target.cpu, Mem: target.ak.mem}, noBorrow: target.ak.noBorrow, vm: target.rt.vm,
		prio: j.prio, room: took}
	j.reason += "; next in line on " + target.v.name
	return true
}

func (s *sched) holdAll(j *sjob, c *cand, holds map[string]hold) bool {
	if _, taken := holds[c.v.name]; taken {
		return false
	}
	res := proto.Resources{CPUs: c.v.capCPU(c.rt), Mem: c.v.capMem(c.rt)}
	var took []heldRoom
	for _, w := range c.v.twins() { // both views (review R8)
		r := heldRoom{v: w}
		for _, p := range w.pools(c.rt) {
			p.holdCPU += p.capCPU
			p.holdMem += p.capMem
			p.holdLive += p.capMem
			r.pools = append(r.pools, heldPool{p, p.capCPU, p.capMem, p.capMem})
		}
		took = append(took, r)
	}
	holds[c.v.name] = hold{job: j.id, res: res, ask: res, vm: c.rt.vm, prio: j.prio, room: took}
	return true
}

// ridOf is the job's ID on its node where it differs from its own (a
// restarted attempt): "" for a first attempt.
func ridOf(j *sjob) string {
	if j.attempt <= 1 {
		return ""
	}
	return proto.AttemptJobID(j.id, j.attempt)
}

// loggedWait: placing a job that waited this long logs why it waited.
const loggedWait = 30 * time.Second

func (s *sched) place(j *sjob, c *cand, now time.Time, reason string) {
	// The ask is the job's alloc (its cap's basis); it is booked at c.mem.
	res := proto.Resources{CPUs: c.cpu, Mem: c.ak.mem}
	book := proto.Resources{CPUs: c.cpu, Mem: c.mem}
	// A fallback is the origin taking the job while the nodes that failed
	// it still sit out; once they are back, placing it anywhere is normal.
	// Transient busy cooldowns are not start failures (do not mark Fallback
	// or count against FallbacksToday), though the busy peer is still named.
	var failed, busyPeers []string
	for _, n := range j.activeExclusions(now) {
		if x := j.excluded[n]; x != nil && x.busy {
			busyPeers = append(busyPeers, n)
		} else {
			failed = append(failed, n)
		}
	}
	fallback := c.v.self && len(failed) > 0
	if fallback {
		reason = fmt.Sprintf("here: fallback after %s failed to start it (%s)", joinList(failed), j.excluded[failed[0]].msg)
	} else if c.v.self && len(busyPeers) > 0 {
		reason = fmt.Sprintf("here: %s was busy (%s)", joinList(busyPeers), j.excluded[busyPeers[0]].msg)
	}
	if c.underReserve && !fallback {
		reason += "; " + c.v.underReserveNote(j, c.needMem, c.underReserveMem)
	}
	pl := Placement{
		JobID:    j.id,
		Node:     c.v.name,
		Runtime:  c.rt.rt.Kind,
		Local:    c.v.self,
		Alloc:    res,
		Reason:   reason,
		Fallback: fallback,
		Borrows:  c.v.borrows(c.rt, res.Mem, book.Mem),
		LendsMem: lendsMem(c.v.e.st, j.req.Firm, c.holdClass, c.noMemLend),
	}
	pl.Kept = keptOn(c.v.e.st, j.req.Firm, c.holdClass) && !pl.Borrows
	pl.UnderReserve = c.underReserveMem
	end := now.Add(time.Duration((c.overhead + c.run) * float64(time.Second)))
	final := c.loan && finalLoan(j.req.HoldEvicted)
	until := now.Add(finalMaxRun(c.v.e.st)) // the class may end a final loan from then
	if c.loan {
		// On the held room until a job of the class needs it: first in
		// the kill order, like a job on lent memory (SPEC §6.12).
		pl.HoldLoan, pl.Borrows, pl.Kept = true, true, false
		if final {
			// Ended there twice for the class, while no job of it runs or
			// waits there: not ended again, the class waits for it.
			pl.Reason += fmt.Sprintf("; on room %s holds for jobs with %s, %s",
				c.v.name, strings.Join(c.v.e.st.AcceptRule.Hold.For, " or "), finalLoanWords(j.req.HoldEvicted, until, holdLend(c.v.e.st).MaxRun))
		} else {
			pl.Reason += fmt.Sprintf("; on room %s holds for jobs with %s, lent until one of them needs it",
				c.v.name, strings.Join(c.v.e.st.AcceptRule.Hold.For, " or "))
		}
	}
	a := &allocation{
		job: j.id, node: c.v.name, rt: c.rt.rt.Kind, vm: c.rt.vm, vmKnown: true, res: res, book: book, firm: j.req.Firm, at: now,
		learnedMem: j.est.LearnedMem, memCurve: j.est.MemCurve, holdClass: c.holdClass, noMemLend: c.noMemLend, borrows: pl.Borrows,
		facts: j.accept, noDocker: j.req.NoDocker, rid: ridOf(j), holdLoan: c.loan, finalLoan: final, finalFrom: now,
		end:  end,
		repo: j.repo, root: j.root, pl: pl, passed: c.passes, passedFirst: c.passFirst, mayRerun: j.mayBorrow,
	}
	if c.holdClass && c.v.self && c.v.base != nil {
		// A job of this node's hold class placed here by this node itself
		// (it runs locally): the loans it needs end, as at the admission of
		// another origin's job of the class (review R13). Its workspace is
		// the caller's own: it needs no slot.
		if victims, _, ok := c.v.base.classVictims(c.rt, book.CPUs, book.Mem, c.ak, ""); ok {
			for _, l := range victims {
				if l.a != nil && l.ending.IsZero() {
					l.a.ending = now
					l.a.endWhy = fmt.Sprintf("%s ended it to give the room it holds for jobs with %s to one of them (job %s)%s; kran's doing, not the command's",
						c.v.name, strings.Join(c.v.e.st.AcceptRule.Hold.For, " or "), j.id, finalEndWhy(l.a, c.v.e.st, j.queuedAt))
				}
			}
		}
	}
	c.v.e.allocs[j.id] = a
	// The node's view and the view its hold class is judged against
	// (holdloan.go) both take the job, except a loan, which the class
	// does not see; a final loan it sees, as it waits for it.
	for _, w := range []*nodeView{c.v, c.v.base, c.v.class} {
		if w == nil || (c.loan && !final && w.base != nil) {
			continue
		}
		w.allocs = append(w.allocs, a)
		sort.Slice(w.allocs, func(x, y int) bool { return w.allocs[x].end.Before(w.allocs[y].end) })
		w.take(c.rt, book, res)
		w.running++
	}
	if c.loan {
		l := loanRec{id: a.reportID(), booked: book, asked: res, vm: c.rt.vm && c.v.vm != nil, at: now, a: a, final: final, until: until}
		c.v.loans = append(c.v.loans, l)
		c.v.loanUse.CPUs += book.CPUs
		c.v.loanUse.Mem += book.Mem
		if final && c.v.class != nil {
			c.v.class.loans = append(c.v.class.loans, l)
			c.v.class.loanUse.CPUs += book.CPUs
			c.v.class.loanUse.Mem += book.Mem
		}
	}
	j.alloc = a
	j.requeued = false
	waited := ""
	if w := now.Sub(j.queuedAt); w >= loggedWait && j.reason != "" {
		// Why it waited is otherwise lost with the queue entry.
		waited = fmt.Sprintf(" (after waiting %s: %s)", fmtDur(w.Seconds()), strings.TrimPrefix(j.reason, "waiting: "))
	}
	if c.passes != "" {
		// The placement reason stays the job's own; the log says it went
		// ahead of a held job and why that cannot delay it.
		waited += fmt.Sprintf(" (ahead of %s, which waits for room on %s: %s)", c.passes, c.v.name, c.passNote)
	}
	j.reason, j.waitFor = "", ""
	s.dequeueOwner(j)
	if o := s.owners[j.owner]; o != nil {
		o.vt += 1 / prioWeight[j.prio]
	}
	s.opts.Logf("scheduler: placed %s on %s (%s): %s%s", j.id, c.v.name, c.rt.rt.Kind, reason, waited)
	j.t.resolve(pl, nil)
}

func (s *sched) placeReason(j *sjob, best, selfCand *cand, cands, fits []*cand, whys []*ineligible) string {
	if best.v.self {
		switch {
		case j.req.Prefer == proto.PreferLocal:
			return "here (--local)"
		case j.req.OriginOnly:
			if j.req.OriginOnlyReason != "" {
				return "here: " + j.req.OriginOnlyReason
			}
			return "here: this job can only run here"
		case j.req.Node != "":
			return "here (--node)"
		}
		var other *cand
		for _, c := range fits {
			if !c.v.self {
				other = c
				break
			}
		}
		here := "here: est. " + fmtDur(best.run) + paren(best.press.note())
		if other != nil {
			return fmt.Sprintf("%s; %s would take %s%s plus ~%s to sync", here,
				other.label(), fmtDur(other.run), paren(other.press.note()), fmtDur(other.overhead))
		}
		if why := s.elsewhereReason(j, cands, whys); why != "" {
			return here + "; " + why
		}
		return here
	}
	r := fmt.Sprintf("%s: %s free, est. %s%s", best.label(), fmtCPUs(nonNeg(best.v.freeCPUFor(best.rt))), fmtDur(best.total()),
		paren(best.press.note()))
	switch {
	case j.req.Node != "":
		r += " (--node)"
	case selfCand != nil && selfCand.fits:
		r += " vs " + fmtDur(selfCand.total()) + " here" + paren(selfCand.press.note())
	case selfCand != nil:
		r += "; here: " + strings.TrimPrefix(s.resourceReason(j, []*cand{selfCand}), "waiting: ")
	default:
		for _, w := range whys {
			if w.node == s.opts.Origin && w.kind != whyPolicy {
				r += "; " + w.reason
			}
		}
	}
	if j.req.GPU {
		if gpus := s.gpuNodes(); len(gpus) == 1 {
			r += " (only node with " + s.gpuWord() + ")"
		}
	}
	return r
}

// elsewhereReason says why no other node could take a job that runs here:
// "devmac's Linux VM has 1.5 CPUs free", "devmac: missing toolchain go@1.27".
func (s *sched) elsewhereReason(j *sjob, cands []*cand, whys []*ineligible) string {
	var parts []string
	var short []*cand
	for _, c := range cands {
		switch {
		case c.v.self || c.fits:
		case c.oversize:
			parts = append(parts, fmt.Sprintf("%s cannot hold %s", c.label(), fmtBytes(c.mem)))
		default:
			short = append(short, c)
		}
	}
	if len(short) > 0 {
		r := s.resourceReason(j, short)
		if r != "waiting: no node can take it yet" {
			parts = append(parts, strings.TrimPrefix(r, "waiting: "))
		}
	}
	for _, w := range whys {
		if w.node != s.opts.Origin && w.kind != whyPolicy {
			parts = append(parts, w.reason)
		}
	}
	return strings.Join(parts, "; ")
}

// paren wraps a non-empty note: " (note)".
func paren(note string) string {
	if note == "" {
		return ""
	}
	return " (" + note + ")"
}

func (s *sched) gpuNodes() []string {
	var out []string
	for _, n := range s.nodeNames() {
		if s.gpuMatch(s.nodes[n]) {
			out = append(out, n)
		}
	}
	return out
}

// resourceReason names the binding resource on every candidate node:
// "waiting: needs 6.0 GiB, devmac has 3.1 GiB free, gx10 has 1.2 GiB free".
func (s *sched) resourceReason(j *sjob, cands []*cand) string {
	type short struct {
		label          string
		mem, cpu       bool
		freeMem        int64
		freeCPU        float64
		note           string // after "… free": why this pool gates a job in the node's VM
		held, maxJobs  bool
		running, limit int
		noSlot         string
		holdText       string // the room the node keeps from this job (SPEC §6.12)
		final          string // the final loans a job of the class waits for (SPEC §6.12)
	}
	var shorts []short
	seen := map[string]bool{}
	anyMem, anyCPU := false, false
	for _, c := range cands {
		if c.fits || c.oversize || seen[c.v.name] {
			continue
		}
		seen[c.v.name] = true
		sh := short{label: c.v.name}
		if c.capRoom != "" {
			sh.noSlot = c.capRoom
			shorts = append(shorts, sh)
			continue
		}
		if c.noSlot != "" {
			sh.noSlot = c.noSlot
			shorts = append(shorts, sh)
			continue
		}
		if lim := c.v.e.st.MaxJobs; lim > 0 && c.v.running >= lim {
			sh.maxJobs, sh.running, sh.limit = true, c.v.running, lim
			shorts = append(shorts, sh)
			continue
		}
		if c.fitsNoHold {
			sh.held = true
			shorts = append(shorts, sh)
			continue
		}
		if x := c.v.shortage(c.rt, c.needCPU, c.needMem, c.ak, true); x.p != nil {
			// The runtime that has no room is named, not its host.
			if x.p == c.v.vm {
				sh.label = c.v.name + "'s Linux VM"
			}
			sh.mem, sh.cpu, sh.freeMem, sh.freeCPU, sh.note = x.mem, x.cpu, x.freeMem, x.freeCPU, x.note
			if c.outside {
				// The room it may not use is named (SPEC §6.12).
				sh.holdText = c.v.e.st.AcceptRule.Hold.Back() + s.loanWords(j, c)
			} else if c.holdClass {
				// A job of the class names the loans it was judged without,
				// and the final loans it waits for.
				sh.note += classLoansNote(c)
				sh.final = finalLoansNote(c.v)
			}
		}
		anyMem = anyMem || sh.mem
		anyCPU = anyCPU || sh.cpu
		shorts = append(shorts, sh)
	}
	j.waitFor = waitWord(func(yield func(string)) {
		for _, sh := range shorts {
			switch {
			case sh.holdText != "":
				yield(proto.WaitHold)
			case sh.noSlot != "":
				yield(proto.WaitSlots)
			case sh.maxJobs:
				yield(proto.WaitOther)
			case sh.held:
				yield(proto.WaitTurn)
			case sh.mem:
				yield(proto.WaitMemory)
			case sh.cpu:
				yield(proto.WaitCPUs)
			}
		}
	})
	if len(shorts) == 0 {
		j.waitFor = proto.WaitOther
		return "waiting: no node can take it yet"
	}
	var need string
	switch {
	case anyMem && anyCPU:
		need = fmtCPUs(j.est.CPUs) + " and " + fmtBytes(j.est.Mem)
	case anyCPU:
		need = fmtCPUs(j.est.CPUs)
	default:
		need = fmtBytes(j.est.Mem)
	}
	var parts []string
	for _, sh := range shorts {
		switch {
		case sh.holdText != "":
			parts = append(parts, fmt.Sprintf("%s has %s and %s free%s, but %s", sh.label, fmtCPUs(nonNeg(sh.freeCPU)), fmtBytes(sh.freeMem), sh.note, sh.holdText))
		case sh.noSlot != "":
			parts = append(parts, sh.noSlot)
		case sh.maxJobs:
			parts = append(parts, fmt.Sprintf("%s is at its limit of %d jobs (its accept.max_jobs)", sh.label, sh.limit))
		case sh.held:
			parts = append(parts, sh.label+" is held for a job that goes before it")
		case sh.mem && sh.cpu:
			parts = append(parts, fmt.Sprintf("%s has %s and %s free%s", sh.label, fmtCPUs(nonNeg(sh.freeCPU)), fmtBytes(sh.freeMem), sh.note))
		case sh.cpu && !anyMem:
			// "needs 8 CPUs, devmac has 2.5 free": the unit is already named.
			parts = append(parts, fmt.Sprintf("%s has %s free", sh.label, fmtNum(nonNeg(sh.freeCPU))))
		case sh.cpu:
			parts = append(parts, fmt.Sprintf("%s has %s free", sh.label, fmtCPUs(nonNeg(sh.freeCPU))))
		default:
			parts = append(parts, fmt.Sprintf("%s has %s free%s", sh.label, fmtBytes(sh.freeMem), sh.note))
		}
		if sh.final != "" {
			// What it waits for there, whatever the unit it is short of.
			parts[len(parts)-1] += sh.final
		}
	}
	onlyMarkers := true
	for _, sh := range shorts {
		if sh.mem || sh.cpu {
			onlyMarkers = false
		}
	}
	var r string
	if onlyMarkers {
		r = "waiting: " + strings.Join(parts, ", ")
	} else {
		sep := ", "
		if anyMem && anyCPU {
			sep = "; "
		}
		r = "waiting: needs " + need + sep + strings.Join(parts, ", ")
	}
	// Where the ask is more than the machine usually has, say so: the caller
	// can pin it elsewhere (usualroom.go).
	now, said := s.opts.Now(), map[string]bool{}
	for _, c := range cands {
		if c.fits || c.oversize || said[c.v.name] || c.capRoom != "" || c.noSlot != "" {
			continue
		}
		if peak, beyond := c.v.beyondUsual(c.rt.vm, c.startNeed(), now); beyond {
			said[c.v.name] = true
			r += fmt.Sprintf("; %s has had at most %s free in the last hour", c.v.name, fmtBytes(peak))
		}
	}
	switch {
	case j.req.Prefer == proto.PreferLocal:
		r += " (--local)"
	case j.req.OriginOnly && j.req.OriginOnlyReason != "":
		r += " (runs only here: " + j.req.OriginOnlyReason + ")"
	case j.req.GPU:
		if gpus := s.gpuNodes(); len(gpus) == 1 {
			r += " (only " + gpus[0] + " has " + s.gpuWord() + ")"
		}
	}
	return r
}

// waitWord is the bound most of the machines a job waits for name (ties:
// memory, CPUs, the hold, slots, its turn, other).
func waitWord(each func(yield func(string))) string {
	order := []string{proto.WaitMemory, proto.WaitCPUs, proto.WaitHold, proto.WaitSlots, proto.WaitTurn, proto.WaitOther}
	n := map[string]int{}
	each(func(w string) { n[w]++ })
	best := ""
	for _, w := range order {
		if n[w] > n[best] {
			best = w
		}
	}
	return best
}

// ineligibleReason explains why no node may run the job at all.
func (s *sched) ineligibleReason(j *sjob, whys []*ineligible) string {
	var shown []*ineligible
	for _, w := range whys {
		if w.kind != whyPolicy {
			shown = append(shown, w)
		}
	}
	if j.req.GPU {
		gpus := s.gpuNodes()
		if len(gpus) == 0 {
			return "no node has " + s.gpuWord()
		}
		var gpuWhys []string
		for _, w := range shown {
			for _, g := range gpus {
				if w.node == g {
					gpuWhys = append(gpuWhys, strings.TrimPrefix(w.reason, g+": "))
				}
			}
		}
		if len(gpus) == 1 {
			r := "only " + gpus[0] + " has " + s.gpuWord()
			if len(gpuWhys) > 0 {
				r += " (" + gpus[0] + ": " + gpuWhys[0] + ")"
			}
			return r
		}
	}
	if len(shown) == 0 {
		return "waiting: no node matches the job's flags"
	}
	parts := make([]string, len(shown))
	for i, w := range shown {
		parts[i] = w.reason
	}
	return strings.Join(parts, "; ")
}
