package scheduler

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// pool is one resource budget: a node's host, or a runtime with memory of
// its own (the Linux VM behind a container runtime; SPEC §6.3). Values are
// recomputed for every pass from the node state and this scheduler's
// allocations, then updated in place as the pass places jobs.
//
// Memory has two bounds: the ledger (capMem less what is allocated) and
// the live figure (what the metrics show free). A job takes the same from
// both, except a job in a runtime with memory of its own, which takes its
// full size from the host's ledger but from the host's live memory only
// its charge (nodeView.hostLive).
type pool struct {
	capCPU   float64 // schedulable (after reserve)
	capMem   int64
	allocCPU float64 // Σ the bookings of admitted kran jobs (lend.go)
	allocMem int64
	// askCPU and askMem are Σ what those jobs were admitted with (their
	// asks); askCapCPU and askCapMem the most they may ask for together
	// (the node's ask_limit; unlimited without one). SPEC §6.3.
	askCPU    float64
	askMem    int64
	askCapCPU float64
	askCapMem int64
	// askCapBesideClass: askCapCPU is the bound while a job of the node's
	// hold class is booked there (CPUAsksBesideClass), not its ask_limit.
	askCapBesideClass bool
	// liveMem is what the live metrics say is free after the reserve and
	// after memory that admitted jobs have not touched yet: liveAvail less
	// liveReserve less livePending, kept apart so a wait reason can say
	// which of them left so little.
	liveMem     int64
	liveAvail   int64
	liveReserve int64
	livePending int64
	// liveAsk is liveMem with every placed job counted at its ask instead
	// of its booking (SPEC §6.3): room that exists only because jobs lend
	// is lent room in the live figure too. A job that fits the live
	// memory only by the bookings borrows; one that may not borrow must
	// fit it by the asks.
	liveAsk int64
	// cpuPenalty is non-kran CPU load beyond the owner's reserve.
	cpuPenalty float64
	holdCPU    float64 // held for a starving job during this pass
	holdMem    int64   // its share of the ledger
	holdLive   int64   // its share of the live memory
	// press is contention beyond CPU allocation (memory, I/O, swap): how
	// much slower a job runs here (pressure.go).
	press pressure
	// othersBooked is what the containers kran jobs created and left
	// running count in this pool's ledger (their peaks), othersPending
	// what of them comes off its live memory (peaks less use now), and
	// othersNames who they are (proto.RuntimeMetrics.Others): the wait
	// reason names them rather than calling it placed jobs' room.
	othersBooked, othersPending int64
	othersNames                 []string
	othersRest                  bool // some of them rest, booked by their use: the reason says so
	// othersGiven is what those at rest give back (OthersLent, as counted):
	// capMem includes it, the held room (§6.12) never rests on it, and the
	// ask bound counts it as their asks (SPEC §6.3).
	othersGiven int64
	// measuredBusyCPU is the pool's real measured busy cores (CPUBusy * cores);
	// observedKranCPU is the sum of fresh live.CPUs across tracked jobs (floor
	// when m.CPUBusy lags); pendingCPU is unmaterialized startup CPU demand.
	measuredBusyCPU float64
	observedKranCPU float64
	pendingCPU      float64
}

const unlimited = math.MaxInt64 / 4

// ledgerFree is what the allocations leave of the pool's memory.
func (p *pool) ledgerFree() int64 { return p.capMem - p.allocMem - p.holdMem }

// liveFree is what the live metrics leave.
func (p *pool) liveFree() int64 { return p.liveMem - p.holdLive }

// liveAskFree is what the live metrics leave with every placed job at its
// ask.
func (p *pool) liveAskFree(ignoreHolds bool) int64 {
	if p.liveAsk >= unlimited {
		return unlimited
	}
	if ignoreHolds {
		return p.liveAsk
	}
	return p.liveAsk - p.holdLive
}

// freeMem is the room for a job that takes its whole size from both.
func (p *pool) freeMem() int64 { return min(p.ledgerFree(), p.liveFree()) }

func (p *pool) freeCPU() float64 {
	return p.capCPU - p.allocCPU - p.cpuPenalty - p.holdCPU
}

// take books a job: mem in the ledger, live in the live memory.
func (p *pool) take(cpus float64, mem, live int64) {
	p.allocCPU += cpus
	p.allocMem += mem
	if p.liveMem < unlimited {
		p.liveMem -= live
	}
}

// ask is what a job asks for (its ask: placement alloc, cap basis), and
// the room the node holds back from it (SPEC §6.12), for the checks of a
// pool by asks (SPEC §6.3): the asks stay within the node's ask limit, and
// a job outside a hold class needs its ask and the held room free beside
// the others' asks, so lent room never counts into the held room.
type ask struct {
	cpu  float64
	mem  int64
	held proto.Resources
	// noBorrow: the job may not run on lent memory (SPEC §6.3: it may not
	// be started again, is firm, or of the node's hold class): its ask
	// must fit beside the others' asks within what kran may book there.
	noBorrow bool
	// holds: noBorrow because the node holds room for a class (§6.12),
	// not because of the job: the reason says so.
	holds bool
	// loanWhy says, at admission, why the held room was not lent to a job
	// its origin placed there on loan (SPEC §6.12).
	loanWhy string
	// besideFixed: noBorrow because a native job that may not be started
	// again is booked on the node (fixedNativeOn), not because of the job.
	besideFixed bool
}

// borrowWords is why a job that may not borrow waits for lent room.
func (ak ask) borrowWords() string {
	if ak.holds {
		return "and no job runs on lent memory on a machine that holds room for a class of jobs"
	}
	if ak.besideFixed {
		return "and no container job runs on lent memory there while a native job that may not be started again runs there"
	}
	return "and only a job that may be started again runs on lent memory (kran run --rerun-evicted, [submit] rerun_evicted)"
}

// asksFit reports whether a job of ak fits the pool by asks, with extra
// asks (cpu, mem) given back (jobs that ended, in a look-ahead).
func (p *pool) asksFit(ak ask, backCPU float64, backMem int64) bool {
	cpu, mem := p.askCPU-backCPU, p.askMem-backMem
	if cpu+ak.cpu > p.askCapCPU+1e-9 || mem+ak.mem > p.askCapMem {
		return false
	}
	if ak.noBorrow && mem+ak.mem > p.capMem {
		return false
	}
	// The held room by asks, exact: the overcommit applies to the asks
	// beside it, never to the held CPUs (SPEC §6.12; review round 2 L2b).
	if ak.held != (proto.Resources{}) && (mem+ak.mem+ak.held.Mem > p.capMem-p.othersGiven || !cpuFits(cpu+ak.cpu+ak.held.CPUs, ak.held.CPUs, p.capCPU)) {
		return false
	}
	return true
}

// unboundedAsks is the ask limit of a node that does not say one.
const unboundedAsks = float64(unlimited)

// CPUAsksBesideClass bounds the CPUs the jobs on a node may ask for
// together, as a multiple of the CPUs kran may use there, while a job of
// the node's hold class is booked there (SPEC §6.3, §6.12): the bound
// before accept.cpu_asks rose to 3. A class job's CPU ask is booked, not a
// share of the cores, so every job beside it that wakes at once takes from
// it: on a node with 13 usable cores holding 10, the others could ask for
// 29 CPUs beside a running gate job under 3 ×, 16 under 2 ×.
const CPUAsksBesideClass = 2.0

// asksBoundCPU is the node's CPU ask limit (limit) as it binds now: at most
// CPUAsksBesideClass × the CPUs kran may use while a job of its hold class
// is booked there; beside says that bound is the one that binds (a node of
// this version already says it lowered in its ask_limit).
func (v *nodeView) asksBoundCPU(limit float64) (bound float64, beside bool) {
	if limit >= unboundedAsks || !nodeHolds(v.e.st) || (v.classUse.CPUs <= 0 && v.classUse.Mem <= 0) || v.host.capCPU <= 0 {
		return limit, false // an older node (no ask_limit) lends nothing
	}
	c := CPUAsksBesideClass * v.host.capCPU
	return math.Min(limit, c), limit >= c-1e-9
}

// boundAsksBesideClass applies asksBoundCPU to the host pool's CPU ask
// bound, once classUse is known.
func (v *nodeView) boundAsksBesideClass() {
	v.host.askCapCPU, v.host.askCapBesideClass = v.asksBoundCPU(v.host.askCapCPU)
}

type rtView struct {
	rt proto.Runtime
	vm bool // has memory of its own (proto.Runtime.OwnMemory): uses the node's VM pool
	// paused: the runtime reads unavailable only because the node pauses
	// new container jobs for a cache pass (SPEC §6.2). It is set available
	// here, for the jobs of the node's hold class, which the pause never
	// refuses; takes says whether a job may use it.
	paused bool
}

// pausedForCaches reports whether rt is unavailable only for the node's
// pause for its caches (Runtime.Hold says so; the runtime itself works).
func pausedForCaches(rt proto.Runtime) bool {
	return !rt.Available && rt.Hold != nil && rt.Hold.Reason == proto.RuntimeHoldCacheTrim
}

// newRtView is the view of rt: a runtime that is paused for the caches
// counts as available, and the job's own class decides (usable).
func newRtView(info proto.NodeInfo, rt proto.Runtime) rtView {
	rv := rtView{rt: rt, vm: rt.OwnMemory(info)}
	if pausedForCaches(rt) {
		rv.paused, rv.rt.Available = true, true
	}
	return rv
}

// usable reports whether a job of these facts may use the runtime on st:
// a pause for the caches refuses every job but those of the hold class.
func (rv rtView) usable(st proto.NodeState, j proto.AcceptJob) bool {
	return rv.rt.Available && (!rv.paused || inHoldClass(st, j))
}

// Why a job in the node's VM must fit the host's live memory in full
// (SPEC §6.3, guard).
const (
	guardNone         = ""
	guardUnmeasured   = "unmeasured"    // no good reading from inside the runtime
	guardHostShort    = "short"         // the host is short of memory
	guardPlaced       = "placed"        // what placed jobs still take would leave the host below its reserve
	guardNoPressure   = "no-pressure"   // the host's memory pressure is not measured
	guardNoCompressed = "no-compressed" // a host that compresses memory does not say how much
)

// guardNote is the guard as a wait reason's clause, after "<node> has …
// free".
func guardNote(guard, node string) string {
	switch guard {
	case guardUnmeasured:
		return fmt.Sprintf(" (its Linux VM is not measured from inside, so the job must fit %s too)", node)
	case guardHostShort:
		return fmt.Sprintf(" (%s is short of memory, so the job must fit it too)", node)
	case guardPlaced:
		return fmt.Sprintf(" (jobs placed on %s would take it below its reserve, so the job must fit it too)", node)
	case guardNoPressure:
		return fmt.Sprintf(" (%s does not report its memory pressure, so the job must fit it too)", node)
	case guardNoCompressed:
		return fmt.Sprintf(" (%s does not report its compressed memory, so the job must fit it too)", node)
	}
	return ""
}

// guardWords is the guard in a few words for status (NodeState.RuntimeGuard).
func guardWords(guard string) string {
	switch guard {
	case guardUnmeasured:
		return "not measured from inside"
	case guardHostShort:
		return proto.GuardHostShort
	case guardPlaced:
		return "placed jobs would take the host below its reserve"
	case guardNoPressure:
		return "the host's memory pressure is not reported"
	case guardNoCompressed:
		return "the host's compressed memory is not reported"
	}
	return ""
}

// hostGuard decides, for a runtime that is measured from inside, whether
// the host can stand behind a job's light charge (SPEC §6.3, guard): its
// figures must be there, and it must not be short of memory. grow is what
// of the host's memory is out of its resident form (swapped, compressed)
// and comes back when touched.
func hostGuard(m proto.NodeMetrics, info proto.NodeInfo, reserve int64) (guard string, grow int64) {
	if !m.MemPressureMeasured {
		return guardNoPressure, 0
	}
	grow = max(0, m.SwapUsed)
	if hostCompresses(info) {
		if m.MemCompressed == nil {
			return guardNoCompressed, 0
		}
		grow += max(0, *m.MemCompressed)
	}
	if hostShortOfMemory(m, info, reserve) {
		return guardHostShort, 0
	}
	return guardNone, grow
}

// hostCompresses reports whether the host OS keeps memory compressed in
// RAM without showing it as used swap (macOS). Linux compresses into swap
// devices (zram) or a swap cache (zswap): both read as used swap.
func hostCompresses(info proto.NodeInfo) bool { return info.OS == "darwin" }

type nodeView struct {
	name    string
	e       *nodeEntry
	self    bool
	host    pool
	vm      *pool
	vmRT    rtView // the runtime behind vm
	running int
	// fixedNative: a native kran job that may not be started again is
	// booked on this Linux node (fixedNativeOn): no container job borrows
	// here.
	fixedNative bool
	// byAsk is what of its bookings jobs book at their ask (self only).
	byAsk  proto.Resources
	rts    []rtView
	allocs []*allocation // sorted by expected end
	// vmGuard says why jobs in the VM count against the host's live memory
	// in full; guardNone: they count with their charge. vmGrow is then the
	// VM's free memory plus what the host holds swapped out or compressed,
	// as far as no admitted job has claimed it yet: all a further job in the
	// VM can newly take from the host. vmHeldGrow is the part of it a hold
	// of this pass took.
	vmGuard    string
	vmGrow     int64
	vmHeldGrow int64
	// vmReuse is what loans this view is without left in the node's VM
	// that its pending jobs do not take (liveInputs.reuse): a further job
	// in the VM takes that much of its memory from the VM's own pages,
	// not newly from the host. vmHeldReuse is the part a hold took.
	vmReuse, vmHeldReuse int64
	// vmWhy says, while the node does not read what the host holds for its
	// VM (so all free memory inside counts as new), why; "" when it does,
	// or without a reading from inside.
	vmWhy string
	// vmMeasured: vmGrow comes from the node's reading of what the VM holds.
	vmMeasured bool
	// vmShare is, where vmMeasured, how vmGrow splits into the pages the VM
	// never touched (charged as a share of a job's memory) and the
	// compressed ones (charged in full): see vmShare.
	vmShare vmShare
	// vmClaimed is the memory of the jobs in the VM whose pages the share
	// charges together (the pending ones and those placed in this pass);
	// vmHeldClaimed the part of it a hold took.
	vmClaimed, vmHeldClaimed int64
	// classUse is what the jobs of the node's hold class booked there
	// (SPEC §6.12): the hold is held only beyond it (heldFrom).
	classUse proto.Resources
	// loans are the jobs on the node's held room, lent until a job of the
	// class needs it, and loanUse what they booked: they count inside the
	// held room (heldFrom). class is the view a job of the class is judged
	// against (the node without its loans), base the view it was made from
	// (holdloan.go).
	loans   []loanRec
	loanUse proto.Resources
	class   *nodeView
	base    *nodeView
	// liveIn: what the host's live figure, the VM's guard and its growth
	// claim were computed from (liveInputs).
	liveIn liveInputs
	// slotsGiven: workspace slots of loans this view does not count, by
	// repository and location ("repo\x00loc"): they are free to a job of
	// the class (slotsFree).
	slotsGiven map[string]int
}

// heldFrom is the room the node holds back from a job of these facts now
// (SPEC §6.12): its hold, less what the class's jobs already booked there,
// never below nothing; nothing for a job of the class.
func (v *nodeView) heldFrom(j proto.AcceptJob) proto.Resources {
	h := v.e.st.AcceptRule.HeldFrom(j)
	if h == (proto.Resources{}) {
		return h
	}
	// Loans of the held room sit inside it: what they booked is not held
	// from other jobs a second time.
	return proto.Resources{CPUs: math.Max(0, h.CPUs-v.classUse.CPUs-v.loanUse.CPUs), Mem: max(0, h.Mem-v.classUse.Mem-v.loanUse.Mem)}
}

// prefersElsewhere reports whether v's node prefers a job of these facts
// elsewhere now: its hold says so (prefer_elsewhere), the job is outside
// the class, and a job of the class is booked there (classUse).
func prefersElsewhere(v *nodeView, j proto.AcceptJob) bool {
	r := v.e.st.AcceptRule
	if r == nil || r.Hold == nil || !r.Hold.PreferElsewhere || r.Hold.Matches(j) {
		return false
	}
	return v.classUse.CPUs > 0 || v.classUse.Mem > 0
}

// inHoldClass reports whether a job of these facts is of the node's hold
// class: the node holds nothing back from it while it holds room.
func inHoldClass(st proto.NodeState, j proto.AcceptJob) bool {
	r := st.AcceptRule
	return r != nil && r.Hold != nil && r.HeldFrom(j) == (proto.Resources{})
}

func (v *nodeView) pools(rt rtView) []*pool {
	if rt.vm && v.vm != nil {
		return []*pool{&v.host, v.vm}
	}
	return []*pool{&v.host}
}

// inVM reports whether a job of rt is admitted against the node's VM pool.
func (v *nodeView) inVM(rt rtView) bool { return rt.vm && v.vm != nil }

// hostLive is what a job of mem in rt takes from the host's live memory:
// all of it, except in a runtime with memory of its own that the node
// measures from inside while the host is not short of memory. There the
// runtime serves the job from memory it already holds, and only its free
// memory can be new to the host (SPEC §6.3).
func (v *nodeView) hostLive(rt rtView, mem int64, ignoreHolds bool) int64 {
	if !v.inVM(rt) {
		return mem
	}
	// Pages loans left in the VM serve it first (SPEC §6.12).
	reuse := v.vmReuse
	if ignoreHolds {
		reuse += v.vmHeldReuse
	}
	mem = max(0, mem-reuse)
	if v.vmGuard != guardNone {
		return mem
	}
	if v.vmMeasured {
		claimed := v.vmClaimed
		if ignoreHolds {
			claimed -= v.vmHeldClaimed
		}
		return withVMMOverhead(v.vmShare.next(claimed, mem), true)
	}
	grow := v.vmGrow
	if ignoreHolds {
		grow += v.vmHeldGrow
	}
	return min(mem, max(0, grow))
}

// vmShare is how the jobs in a VM whose touched pages the node reads are
// charged the host's memory (SPEC §6.3). The VM's free and cached memory is
// mostly resident on the host already, so a job served from it costs the
// host nothing new. Of the VM's free memory F (MemFree less its own
// overhead) untouched (U, at most MemFree) is what the VM never touched and
// the rest, T = F - U, are free pages it touched before and holds. The
// guest takes touched pages first (measured, SPEC §6.3), so jobs of x
// together take new pages only beyond T. The charge is
//
//	charge(x) = max(min(old(x), part(x) + c), old(x) - slack)
//	part(x)   = min(U, max(0, x - T))
//	old(x)    = min(x, U + c)
//
// with c what the host holds of the VM compressed or swapped out (it comes
// back when touched; charged once for the VM, as a part of the sum), old
// the rule before (never-touched pages first, the worst case) and slack half
// the node's memory reserve: the expectation is untested beyond T and for
// other allocations, and the reserve takes the rest, but never more than
// slack beyond it. The zero value (free 0: not read) charges all that can
// be new, as the rule before.
type vmShare struct {
	untouched, free, compressed, slack int64
}

// total is the most the VM's jobs can claim: all never-touched pages and
// the compressed ones.
func (sh vmShare) total() int64 { return sh.untouched + sh.compressed }

// touchedFree is T: the free pages the VM touched before and holds.
func (sh vmShare) touchedFree() int64 { return max(0, sh.free-sh.untouched) }

// part is the never-touched pages the first x bytes of jobs take.
func (sh vmShare) part(x int64) int64 {
	return min(sh.untouched, max(0, x-sh.touchedFree()))
}

// charge is what jobs of x bytes together take newly from the host.
func (sh vmShare) charge(x int64) int64 {
	if x <= 0 {
		return 0
	}
	old := min(x, sh.total())
	return max(min(old, sh.part(x)+sh.compressed), old-max(0, sh.slack))
}

// next is what one more job of m takes when jobs of claimed bytes are
// counted already.
func (sh vmShare) next(claimed, m int64) int64 {
	claimed = max(0, claimed)
	return sh.charge(claimed+max(0, m)) - sh.charge(claimed)
}

// fits is the largest m with next(claimed, m) <= limit: the largest job
// the host's live memory limit lets through.
func (sh vmShare) fits(limit, claimed int64) int64 {
	claimed = max(0, claimed)
	y := max(0, limit) + sh.charge(claimed)
	t := sh.total()
	if y >= t {
		return math.MaxInt64
	}
	// The largest x with charge(x) <= y, of the two arms of the maximum
	// the smaller bound. old - slack is a line: x <= y + slack. The other
	// arm admits x <= y and the x whose never-touched part, x - T, leaves
	// room beside c: x <= T + y - c.
	slack := max(0, sh.slack)
	x := y + slack
	if y >= t-slack {
		x = math.MaxInt64
	}
	if w := y - sh.compressed; w >= 0 {
		x = min(x, max(y, sh.touchedFree()+w))
	} else {
		x = min(x, y)
	}
	if x == math.MaxInt64 {
		return x
	}
	for i := 0; i < 8 && x > 0 && sh.charge(x) > y; i++ {
		x--
	}
	for i := 0; i < 8 && sh.charge(x+1) <= y; i++ {
		x++
	}
	return max(0, x-claimed)
}

// vmmOverhead is the hypervisor's own memory for each page a VM newly
// touches (its page tables): one part in vmmOverhead. Filling freshly
// started VMs, the host lost 0.3 % less than the VM newly touched on a quiet
// machine and 0.9 % and 2.1 % more on two laptops whose own programs move
// their memory by tens of MiB (SPEC §6.3): the share covers the quiet
// machine, the owner's reserve the rest. It is charged
// where the node reads what the VM holds; the rule before leaves it to the
// owner's reserve.
const vmmOverhead = 128

func withVMMOverhead(newPages int64, measured bool) int64 {
	if !measured || newPages <= 0 {
		return newPages
	}
	return newPages + (newPages+vmmOverhead-1)/vmmOverhead
}

// lacks reports whether a pool's live memory cannot give what a job takes
// from it. A job that takes nothing (its runtime serves it from memory it
// already holds) is not kept out by a pool that has nothing left.
func lacks(take, have int64) bool { return take > 0 && take > have }

// charge is what a job takes from one pool.
type charge struct {
	p    *pool
	mem  int64 // from the ledger
	live int64 // from the live memory
}

// charges lists what a job of mem in rt takes from each of its pools, the
// runtime's own pool first: it is the one a reason names when both are short.
func (v *nodeView) charges(rt rtView, mem int64, ignoreHolds bool) []charge {
	if !v.inVM(rt) {
		return []charge{{&v.host, mem, mem}}
	}
	return []charge{{v.vm, mem, mem}, {&v.host, mem, v.hostLive(rt, mem, ignoreHolds)}}
}

// heldRuntime is the runtime a hold was made for (holds record only
// whether it was the node's VM).
func (v *nodeView) heldRuntime(h hold) rtView {
	if h.vm && v.vm != nil {
		return v.vmRT
	}
	return rtView{}
}

// returnsLive reports whether allocation a, when its job ends, gives its
// memory back to pool p's live figure. A job in the VM gives it back to the
// VM, not to the host's live memory, unless it was charged there in full.
func (v *nodeView) returnsLive(p *pool, a *allocation) bool {
	return p != &v.host || !a.vm || v.vm == nil || v.vmGuard != guardNone
}

// take books a placed job in the runtime's pools: its booking r, its ask
// in the ask sums.
func (v *nodeView) take(rt rtView, r, ak proto.Resources) {
	// What its ask takes from each pool's live memory by asks, judged
	// before its booking claims the VM's growth below.
	askCh := v.charges(rt, ak.Mem, false)
	reused := v.reused(rt, r.Mem)
	for i, c := range v.charges(rt, r.Mem, false) {
		if c.p.liveAsk < unlimited {
			c.p.liveAsk -= askCh[i].live
		}
		c.p.take(r.CPUs, c.mem, c.live)
		c.p.askCPU += ak.CPUs
		c.p.askMem += ak.Mem
		c.p.pendingCPU += ak.CPUs
		if c.p == &v.host && v.inVM(rt) && v.vmGuard == guardNone {
			v.vmGrow -= c.live
			v.vmClaimed += c.mem - reused
		}
	}
	v.vmReuse -= reused
}

// reused is what of a job of mem in rt the pages loans left in the VM
// serve (vmReuse): taken by the job that is placed or held first.
func (v *nodeView) reused(rt rtView, mem int64) int64 {
	if !v.inVM(rt) {
		return 0
	}
	return min(max(0, v.vmReuse), max(0, mem))
}

// hold keeps room for a starving job in the runtime's pools for the rest
// of the pass.
func (v *nodeView) hold(rt rtView, r proto.Resources) heldRoom {
	took := heldRoom{v: v}
	reused := v.reused(rt, r.Mem)
	for _, c := range v.charges(rt, r.Mem, false) {
		c.p.holdCPU += r.CPUs
		c.p.holdMem += c.mem
		c.p.holdLive += c.live
		took.pools = append(took.pools, heldPool{c.p, r.CPUs, c.mem, c.live})
		if c.p == &v.host && v.inVM(rt) && v.vmGuard == guardNone {
			v.vmGrow -= c.live
			v.vmHeldGrow += c.live
			v.vmClaimed += c.mem - reused
			v.vmHeldClaimed += c.mem - reused
			took.grow, took.vmMem = c.live, c.mem-reused
		}
	}
	v.vmReuse -= reused
	v.vmHeldReuse += reused
	took.reuse = reused
	return took
}

// shortage is the pool that keeps a job out of a runtime, and what it has.
type shortage struct {
	p        *pool // nil: every pool has room
	mem, cpu bool  // what is short
	freeMem  int64
	freeCPU  float64
	// note explains a host that keeps a job out of its VM although the VM
	// has room (SPEC §6.3): the guard, or the job's charge.
	note string
}

// shortage finds the first pool, the runtime's own first, that cannot
// take a job of cpu and mem in rt (ak.held of it is held back from it,
// SPEC §6.12: cpuFits).
func (v *nodeView) shortage(rt rtView, cpu float64, mem int64, ak ask, ignoreHolds bool) shortage {
	heldCPU := ak.held.CPUs
	for _, c := range v.charges(rt, mem, ignoreHolds) {
		ledger, live, freeCPU := c.p.ledgerFree(), c.p.liveFree(), c.p.freeCPU()
		if ignoreHolds {
			ledger += c.p.holdMem
			live += c.p.holdLive
			freeCPU += c.p.holdCPU
		}
		sh := shortage{p: c.p, mem: c.mem > ledger || lacks(c.live, live), cpu: !cpuFits(cpu, heldCPU, freeCPU),
			freeMem: min(ledger, live), freeCPU: freeCPU}
		if !sh.mem && !sh.cpu {
			if !c.p.asksFit(ak, 0, 0) {
				// Bookings leave room, the asks do not (SPEC §6.3).
				return shortage{p: c.p, mem: true, freeMem: min(ledger, live), freeCPU: freeCPU, note: askNote(c.p, ak)}
			}
			continue
		}
		if sh.mem {
			sh.note = boundNote(c.p, ledger, live, ignoreHolds)
		}
		if c.p == &v.host && v.inVM(rt) && c.mem <= ledger && lacks(c.live, live) {
			// The VM has room; the host's live memory is what is missing.
			if g := guardNote(v.vmGuard, v.name); g != "" {
				sh.note += g
			} else {
				sh.note += fmt.Sprintf(" and its Linux VM would take %s more of it", fmtBytes(c.live))
				if v.vmWhy != "" {
					sh.note += " (what the VM holds is not measured: " + v.vmWhy + ")"
				}
			}
		}
		return sh
	}
	if ak.noBorrow {
		if p := v.lacksByAsks(rt, ak.mem+ak.held.Mem, ignoreHolds); p != nil {
			// Its live memory has room only because jobs there lend.
			free := p.liveFree()
			if ignoreHolds {
				free += p.holdLive
			}
			return shortage{p: p, mem: true, freeMem: free, freeCPU: p.freeCPU(),
				note: fmt.Sprintf(" by its bookings, but that room is lent (with every job there at its ask, its live memory leaves %s), %s",
					fmtBytes(max(0, p.liveAskFree(ignoreHolds))), ak.borrowWords())}
		}
	}
	cpus := math.Inf(1)
	for _, p := range v.pools(rt) {
		cpus = math.Min(cpus, p.freeCPU())
	}
	return shortage{freeMem: v.room(rt).Mem, freeCPU: cpus}
}

// boundNote says which bound left a pool's memory so small, after "<pool>
// has … free": what kran has booked there (the ledger), or its live memory,
// with the figures it is made of.
//
// It names the bound whose figure the reason shows (the smaller of the
// two: ledger and live are those the reason was judged by), and its parts
// add up to that figure: what is booked is the ledger's size less what it
// leaves, and on the live side whatever placed (or, where counted, held)
// jobs claim, in this pass too, is what the available memory less the
// reserve does not leave.
func boundNote(p *pool, ledger, live int64, ignoreHolds bool) string {
	if ledger <= live || p.liveMem >= unlimited {
		note := fmt.Sprintf(" of what kran may book there (%s, %s of it booked", fmtBytes(p.capMem), fmtBytes(p.capMem-ledger))
		if p.othersBooked > 0 {
			note += fmt.Sprintf("; %s more are %s", fmtBytes(p.othersBooked), othersWords(p.othersNames, p.othersRest))
		}
		return note + ")"
	}
	out := " of its live memory (" + fmtBytes(p.liveAvail) + " available"
	var less []string
	if p.liveReserve > 0 {
		less = append(less, "the "+fmtBytes(p.liveReserve)+" reserve")
	}
	held := int64(0)
	if !ignoreHolds {
		held = p.holdLive
	}
	if claimed := p.liveAvail - p.liveReserve - live - held; claimed > 0 {
		others := min(claimed, max(0, p.othersPending))
		if jobs := claimed - others; jobs > 0 {
			less = append(less, fmtBytes(jobs)+" placed jobs have not used yet")
		}
		if others > 0 {
			less = append(less, fmtBytes(others)+" that "+othersWords(p.othersNames, p.othersRest)+", may take again")
		}
	}
	if held > 0 {
		less = append(less, fmtBytes(held)+" held for a job that has waited longer")
	}
	if len(less) > 0 {
		out += ", less " + strings.Join(less, " and ")
	}
	return out + ")"
}

// borrows reports whether a job asking for mem in rt, booked at book,
// would run on lent memory: what the jobs of a pool its memory is booked
// in asked for, its own included, exceeds what kran may book there, or its
// booking fits that pool's live memory only by the other jobs' bookings,
// not by their asks (review A, B1).
func (v *nodeView) borrows(rt rtView, mem, book int64) bool {
	for _, p := range v.pools(rt) {
		if p.askMem+mem > p.capMem {
			return true
		}
	}
	return v.lacksByAsks(rt, book, false) != nil
}

// lacksByAsks is the first pool whose live memory, with every placed job at
// its ask (pool.liveAsk), cannot hold a job booked at mem in rt: the job
// would sit on room other jobs lent (SPEC §6.3). nil when every pool can.
// The job itself counts at its own booking: its own growth beyond its
// learned need is its own, as for any job beyond its estimate.
func (v *nodeView) lacksByAsks(rt rtView, mem int64, ignoreHolds bool) *pool {
	for _, c := range v.charges(rt, mem, ignoreHolds) {
		if lacks(c.live, c.p.liveAskFree(ignoreHolds)) {
			return c.p
		}
	}
	return nil
}

// askNote says why a pool whose bookings leave room keeps a job out by
// asks (SPEC §6.3): the ask limit, or a hold measured against asks.
func askNote(p *pool, ak ask) string {
	if ak.noBorrow && p.askMem+ak.mem > p.capMem && p.askCPU+ak.cpu <= p.askCapCPU+1e-9 && p.askMem+ak.mem <= p.askCapMem {
		return fmt.Sprintf(" by its bookings, but that room is lent (the jobs there asked for %s of the %s kran may book), %s",
			fmtBytes(p.askMem), fmtBytes(p.capMem), ak.borrowWords())
	}
	if p.askCPU+ak.cpu > p.askCapCPU+1e-9 || p.askMem+ak.mem > p.askCapMem {
		why := "its accept.cpu_asks, mem_asks"
		if p.askCapBesideClass && p.askCPU+ak.cpu > p.askCapCPU+1e-9 {
			why = fmt.Sprintf("%g × its CPUs while a job of its hold class runs there; mem_asks", CPUAsksBesideClass)
		}
		return fmt.Sprintf(" by its bookings, but the jobs there asked for %s CPUs and %s of the %s CPUs and %s they may ask for together (%s)",
			fmtNum(p.askCPU), fmtBytes(p.askMem), fmtNum(p.askCapCPU), fmtBytes(p.askCapMem), why)
	}
	return fmt.Sprintf(" by its bookings, but the jobs there asked for %s, so the room it holds back would be lent", fmtBytes(p.askMem))
}

// room is the largest job the runtime would admit now: CPUs of its
// tightest pool, and the most memory that passes every bound.
func (v *nodeView) room(rt rtView) proto.Resources {
	cpu := math.Inf(1)
	for _, p := range v.pools(rt) {
		cpu = math.Min(cpu, p.freeCPU())
	}
	mem := v.host.freeMem()
	if v.inVM(rt) {
		mem = min(v.vm.freeMem(), v.host.ledgerFree())
		// The host's live memory bounds the job when it is charged in full,
		// or when the VM's free memory exceeds it: then any job larger than
		// the host's room would take more than that from the host. With
		// nothing free in the VM a job takes nothing from the host.
		if live := v.host.liveFree(); v.vmGuard != guardNone || (v.vmGrow > 0 && live < withVMMOverhead(v.vmGrow, v.vmMeasured)) {
			if v.vmGuard == guardNone && v.vmMeasured {
				// A job of m takes m and the hypervisor's share for it.
				live -= (live + vmmOverhead) / (vmmOverhead + 1)
			}
			// Pages loans left in the VM serve a job first (hostLive).
			reuse := max(0, v.vmReuse)
			if v.vmGuard == guardNone && v.vmMeasured {
				if f := v.vmShare.fits(live, v.vmClaimed); f < math.MaxInt64-reuse {
					mem = min(mem, f+reuse)
				}
			} else {
				mem = min(mem, max(0, live)+reuse)
			}
		}
	}
	return proto.Resources{CPUs: nonNeg(cpu), Mem: max(0, mem)}
}

// hostBoundsVM reports whether the host's live memory, not the VM's own
// room or the host's ledger, is what bounds a job in the VM now.
func (v *nodeView) hostBoundsVM() bool {
	if v.vm == nil {
		return false
	}
	return v.room(v.vmRT).Mem < max(0, min(v.vm.freeMem(), v.host.ledgerFree()))
}

// view computes the schedulable state of a node. Callers hold s.mu.
func (s *sched) view(name string, now time.Time) *nodeView {
	e := s.nodes[name]
	st := e.st
	info := st.Info
	v := &nodeView{name: name, e: e, self: name == s.opts.Origin}

	capCPU, capMem := st.Capacity.CPUs, st.Capacity.Mem
	if capCPU <= 0 {
		capCPU = float64(info.CPUs) - st.Reserve.CPUs
	}
	if capMem <= 0 {
		capMem = info.MemTotal - st.Reserve.Mem
	}
	v.host = pool{capCPU: math.Max(0, capCPU), capMem: max(0, capMem), liveMem: unlimited, liveAsk: unlimited,
		press: hostPressure(st.Metrics, info)}

	// Allocations: this scheduler's own (and, on the self node, foreign
	// admits). A peer's report also counts jobs other origins placed there.
	// Each counts its booking (lend.go) in the ledger and the live bound,
	// and its ask in the ask bounds.
	keep := idleKeepsAskOn(st, e.allocs)
	v.fixedNative = fixedNativeOn(st, e.allocs)
	for _, a := range e.allocs {
		a.idleKeepsAsk = keep
		a.book = a.booking(st, now)
	}
	var ownCPU, vmCPU, ownAskCPU, vmAskCPU float64
	var ownMem, vmMem, ownAskMem, vmAskMem int64
	ownCount := 0
	inReport := map[string]bool{}
	for _, id := range st.AllocatedJobs {
		inReport[id] = true
	}
	var notReportedCPU, notReportedAskCPU float64
	var notReportedMem, notReportedAskMem int64
	notReported := 0
	// The class's bookings (SPEC §6.12): this scheduler's own, and those
	// of them the node's report does not list yet.
	var ownClass, unreportedClass proto.Resources
	for _, a := range e.allocs {
		if inHoldClass(st, a.facts) {
			ownClass.CPUs += a.res.CPUs
			ownClass.Mem += a.res.Mem
			if !inReport[a.reportID()] {
				unreportedClass.CPUs += a.res.CPUs
				unreportedClass.Mem += a.res.Mem
			}
		}
	}
	for _, a := range e.allocs {
		v.allocs = append(v.allocs, a)
		if a.book.Mem == a.res.Mem {
			v.byAsk.Mem += a.book.Mem
		}
		if a.book.CPUs == a.res.CPUs {
			v.byAsk.CPUs += a.book.CPUs
		}
		ownCPU += a.book.CPUs
		ownMem += a.book.Mem
		ownAskCPU += a.res.CPUs
		ownAskMem += a.res.Mem
		ownCount++
		if a.vm {
			vmCPU += a.book.CPUs
			vmMem += a.book.Mem
			vmAskCPU += a.res.CPUs
			vmAskMem += a.res.Mem
		}
		if !inReport[a.reportID()] {
			notReportedCPU += a.book.CPUs
			notReportedMem += a.book.Mem
			notReportedAskCPU += a.res.CPUs
			notReportedAskMem += a.res.Mem
			notReported++
		}
	}
	sort.Slice(v.allocs, func(i, k int) bool {
		if !v.allocs[i].end.Equal(v.allocs[k].end) {
			return v.allocs[i].end.Before(v.allocs[k].end)
		}
		return v.allocs[i].job < v.allocs[k].job
	})
	// A peer reports what its jobs asked for (Allocated) and, when it lends,
	// their bookings (Booked); an older one only Allocated.
	reportedBooked := st.Allocated
	if st.Booked != nil {
		reportedBooked = *st.Booked
	}
	if !lendsMemory(st) {
		// Memory is lent there by no rule this scheduler knows (an older
		// node): every job's memory counts at its ask (SPEC §6.3).
		reportedBooked.Mem = st.Allocated.Mem
	}
	switch {
	case v.self:
		v.host.allocCPU, v.host.allocMem, v.running = ownCPU, ownMem, ownCount
		v.host.askCPU, v.host.askMem = ownAskCPU, ownAskMem
	case st.AllocatedJobs != nil:
		v.host.allocCPU = reportedBooked.CPUs + notReportedCPU
		v.host.allocMem = reportedBooked.Mem + notReportedMem
		v.host.askCPU = st.Allocated.CPUs + notReportedAskCPU
		v.host.askMem = st.Allocated.Mem + notReportedAskMem
		v.running = st.Running + notReported
	default:
		// Without job IDs the report and our placements may overlap; the
		// target's own admission check catches what this misses.
		v.host.allocCPU = math.Max(reportedBooked.CPUs, ownCPU)
		v.host.allocMem = max(reportedBooked.Mem, ownMem)
		v.host.askCPU = math.Max(st.Allocated.CPUs, ownAskCPU)
		v.host.askMem = max(st.Allocated.Mem, ownAskMem)
		v.running = max(st.Running, ownCount)
	}
	v.host.askCapCPU, v.host.askCapMem = unboundedAsks, unlimited
	if l := st.AskLimit; l != nil {
		v.host.askCapCPU, v.host.askCapMem = l.CPUs, l.Mem
	}
	foreignCPU := v.host.allocCPU - ownCPU // kran jobs of other origins on a peer
	switch u := st.HoldInUse; {
	case v.self || u == nil:
		// The node itself, or one that does not say (older): what this
		// scheduler knows of.
		v.classUse = ownClass
	case st.AllocatedJobs != nil:
		v.classUse = proto.Resources{CPUs: u.CPUs + unreportedClass.CPUs, Mem: u.Mem + unreportedClass.Mem}
	default:
		// Without job IDs the report and our placements may overlap.
		v.classUse = proto.Resources{CPUs: math.Max(u.CPUs, ownClass.CPUs), Mem: max(u.Mem, ownClass.Mem)}
	}
	v.boundAsksBesideClass()

	// Runtimes this node offers to this origin.
	if v.self {
		// The origin runs its jobs itself, natively (the CLI executes them).
		v.rts = []rtView{{rt: proto.Runtime{Kind: proto.RuntimeNative, OS: info.OS, Arch: info.Arch,
			CPUs: info.CPUs, Mem: info.MemTotal, Available: true}}}
	} else if len(info.Runtimes) == 0 {
		// Peer did not report runtimes: assume its native runtime.
		v.rts = []rtView{{rt: proto.Runtime{Kind: proto.RuntimeNative, OS: info.OS, Arch: info.Arch,
			CPUs: info.CPUs, Mem: info.MemTotal, Available: true}}}
	} else {
		for _, rt := range info.Runtimes {
			v.rts = append(v.rts, newRtView(info, rt))
		}
	}
	m := st.Metrics
	// The VM pool exists whenever a runtime of the node has memory of its
	// own, also on the self node (foreign jobs are admitted into it).
	v.vmGuard = guardUnmeasured
	var othersVM int64 // what the VM's other containers may still take (othersOf)
	var othersVMNames []string
	othersVMRest := false
	// shortRest: the resting containers give back on a host that reads
	// short (restOnAShortHost); the host then keeps a tenth of the machine
	// available below every job admitted on it (below).
	shortRest := false
	for _, rt := range info.Runtimes {
		rv := newRtView(info, rt)
		if !rv.vm || !rv.rt.Available || v.vm != nil {
			continue
		}
		// The VM keeps some memory for its own kernel and Docker.
		overhead := proto.RuntimeHeadroom(rv.rt.Mem)
		// The runtime's other containers (not kran's: a test database a
		// job left running, the owner's own) at the most each used since it
		// started: booked by nobody, so kran's ledger there is that much
		// smaller, and what they do not use now they may take again (SPEC
		// §6.3). Those at rest are booked by their use, less what the node
		// keeps for one of them waking, where the node books by use and the
		// VM is not short. othersVM keeps it for the host's live figure
		// below.
		stop := lendStop(st, rt.Kind, true)
		rest := lendsMemory(st) && (!stop || restOnAShortHost(st, rt.Kind))
		shortRest = rest && stop
		others, othersPending, rested, othersNames := othersOf(m, rt.Kind, rest, shortRest)
		given := int64(0)
		if rested {
			given = m.Runtimes[rt.Kind].OthersBooked - others
		}
		othersVM, othersVMNames, othersVMRest = othersPending, othersNames, rested
		vp := &pool{capCPU: float64(rv.rt.CPUs), capMem: max(0, rv.rt.Mem-overhead-others), liveMem: unlimited, liveAsk: unlimited,
			allocCPU: vmCPU, allocMem: vmMem, askCPU: vmAskCPU, askMem: vmAskMem,
			askCapCPU: unboundedAsks, askCapMem: unlimited, press: vmPressure(v.host.press, 0),
			othersBooked: others, othersPending: othersPending, othersNames: othersNames, othersRest: rested, othersGiven: given}
		if l := st.AskLimit; l != nil && v.host.capCPU > 0 && v.host.capMem > 0 {
			// The node's ask bounds, as the same multiples of the VM's room
			// (the CPUs' bound as the host's is now: boundAsksBesideClass).
			b, beside := v.asksBoundCPU(l.CPUs)
			vp.askCapCPU, vp.askCapBesideClass = vp.capCPU*b/v.host.capCPU, beside
			vp.askCapMem = int64(float64(vp.capMem) * float64(l.Mem) / float64(v.host.capMem))
			// What the containers at rest give back counts as their asks
			// (their peaks), as a lender's ask counts beside its booking: a
			// wave of jobs growing into their asks while the servers wake
			// loses the same share as for lent job room (SPEC §6.3).
			vp.askCapMem -= given
		}
		if rm, ok := m.Runtimes[rt.Kind]; ok && !m.Time.IsZero() {
			pending, pendingAsk := othersPending, othersPending
			visible := 0.0
			for _, a := range e.allocs {
				if a.vm {
					pending += pendingMem(a, m.Time, false)
					pendingAsk += pendingAskMem(a, m.Time, false)
					visible += visibleCPUOf(a, m.Time)
				}
			}
			if rm.MemAvailable > 0 {
				vp.liveMem = rm.MemAvailable - pending
				vp.liveAsk = rm.MemAvailable - pendingAsk
			}
			if in := rm.Inside; in.Good(m.Time) {
				// The runtime's own kernel is the better witness of what a
				// job can get there; the other figure still bounds it.
				vp.liveMem = min(vp.liveMem, in.MemAvailable-overhead-pending)
				vp.liveAsk = min(vp.liveAsk, in.MemAvailable-overhead-pendingAsk)
				// What a job there can newly take from the host: memory
				// free inside (perhaps never handed over), and pages the
				// host swapped out or compressed (perhaps the runtime's;
				// they return when touched, also long after a shortage
				// has passed).
				var grow int64
				if v.vmGuard, grow = hostGuard(m, info, st.Reserve.Mem); v.vmGuard == guardNone {
					v.vmGrow = in.MemFree + grow
					// Where the node reads what the VM holds, only the pages
					// it never touched and those the host compressed of it
					// can be new to the host (SPEC §6.3).
					if u, c, ok := in.VMNewToHostParts(overhead); ok {
						v.vmGrow, v.vmMeasured = u+c, true
						v.vmShare = vmShare{untouched: u, free: max(0, in.MemFree-overhead), compressed: c, slack: st.Reserve.Mem / 2}
					} else if m.MemPressureLevel == proto.MemLevelNormal {
						// What the VM holds is not measured, but the host's
						// own OS says its pressure is normal (warn and
						// critical are short, hostGuard): the VM's own room,
						// read inside it, decides, and the VM's jobs not
						// read yet are bounded together by what the host
						// has available above its reserve, a real figure:
						// the most they can take from it before macOS's
						// verdict can change. Charging the VM's free memory,
						// the host's swap and all it compressed (much of it
						// the VM's own idle pages), and the containers jobs
						// left running at their peaks, kept a nearly empty
						// 37.75-GB VM at about 2 GB of room on 2026-11-26
						// (SPEC §6.3).
						// Every byte they may still take counts in full
						// against the host's live memory (no growth bound).
						v.vmGrow = unlimited
						othersVM = 0 // in the VM's own pool, not the host's
					}
				}
				if _, ok := in.VMNewToHost(overhead); !ok {
					v.vmWhy = in.VMWhy
					if v.vmWhy == "" {
						v.vmWhy = "the node does not report it"
					}
				}
			}
			if vp.liveMem < unlimited {
				vp.liveAvail, vp.livePending = vp.liveMem+pending, pending
			}
			vp.cpuPenalty = math.Max(0, rm.CPUBusy*float64(rv.rt.CPUs)-visible)
			vp.measuredBusyCPU = rm.CPUBusy * float64(rv.rt.CPUs)
			for _, a := range e.allocs {
				if a.vm {
					if a.live != nil && now.Sub(a.liveAt) <= lendStale {
						vp.observedKranCPU += a.live.CPUs
					}
					vp.pendingCPU += startupPendingCPU(a, now, m.Time)
				}
			}
			vp.press = vmPressure(v.host.press, rm.CPUBusy)
		}
		v.vm, v.vmRT = vp, rv
	}

	if !m.Time.IsZero() {
		// Memory admitted jobs have not touched yet still comes off the
		// host's live figure: in full for jobs on the host, and for jobs in
		// the VM with what they can newly take from the host (SPEC §6.3).
		var pending, pendingAsk int64
		pendingVM, pendingVMAsk := othersVM, othersVM
		visibleCPU := math.Max(0, foreignCPU)
		var hostPendingCPU, hostObservedCPU float64
		for _, a := range e.allocs {
			if a.vm && v.vm != nil {
				pendingVM += pendingMem(a, m.Time, v.self)
				pendingVMAsk += pendingAskMem(a, m.Time, v.self)
			} else {
				pending += pendingMem(a, m.Time, v.self)
				pendingAsk += pendingAskMem(a, m.Time, v.self)
			}
			visibleCPU += visibleCPUOf(a, m.Time)
			if a.live != nil && now.Sub(a.liveAt) <= lendStale {
				hostObservedCPU += a.live.CPUs
			}
			hostPendingCPU += startupPendingCPU(a, now, m.Time)
		}
		v.liveIn = liveInputs{ok: true, mt: m.Time, avail: m.MemAvailable, reserve: st.Reserve.Mem, pending: pending, pendingVM: pendingVM,
			pendingAsk: pendingAsk, pendingVMAsk: pendingVMAsk, grow: v.vmGrow, guard: v.vmGuard, measured: v.vmMeasured, share: v.vmShare}
		lo := v.liveIn.compute()
		v.vmGuard, v.vmGrow, v.vmClaimed = lo.guard, lo.grow, lo.claimed
		v.host.liveMem, v.host.liveAsk = lo.live, lo.liveAsk
		if shortRest {
			// On a host the OS already calls pressed, the job the exception
			// admits never takes its available memory below a tenth of the
			// machine, where kran calls it short by memory itself
			// (hostShortOfMemory): the same reading, not a new figure.
			floor := max(0, m.MemAvailable-st.Info.MemTotal/10)
			v.host.liveMem, v.host.liveAsk = min(v.host.liveMem, floor), min(v.host.liveAsk, floor)
		}
		v.host.liveAvail, v.host.liveReserve, v.host.livePending = m.MemAvailable, st.Reserve.Mem, lo.pending
		if othersVM > 0 && lo.guard == guardNone {
			// What of the host's live figure those containers claim through
			// the VM's growth (liveInputs.compute): named in a wait reason.
			v.host.othersPending, v.host.othersNames = min(othersVM, lo.pending), othersVMNames
		} else if othersVM > 0 {
			v.host.othersPending, v.host.othersNames = othersVM, othersVMNames
		}
		v.host.othersRest = othersVMRest
		busy := m.CPUBusy * float64(info.CPUs)
		nonKran := math.Max(0, busy-visibleCPU)
		v.host.cpuPenalty = math.Max(0, nonKran-st.Reserve.CPUs)
		v.host.measuredBusyCPU = busy
		v.host.observedKranCPU = hostObservedCPU
		v.host.pendingCPU = hostPendingCPU
	} else {
		for _, a := range e.allocs {
			v.host.pendingCPU += startupPendingCPU(a, now, time.Time{})
			if a.vm && v.vm != nil {
				v.vm.pendingCPU += startupPendingCPU(a, now, time.Time{})
			}
		}
	}
	var arrival time.Time
	if v.self {
		arrival = s.admitArrival
	}
	v.collectLoans(now, arrival)
	if len(v.endable()) > 0 {
		// A final loan stays in the class's view: the class waits for it
		// (SPEC §6.12).
		v.class = v.without(notFinal)
		v.class.base = v
	}
	return v
}

// othersOf is what the runtime's other containers (not kran's) count in a
// runtime with memory of its own (proto.RuntimeMetrics.OthersBooked, SPEC
// §6.3): booked, the most each used since it started, or, with rest, less
// what the node says those at rest give back (OthersLent; rested: some
// did); pending, the part of that they do not use now. A container at rest
// is never counted below its use. short: the host reads short and they
// give back by restOnAShortHost; then the room kept for their wakes is only
// what the node measured them hold (OthersLentMeasured), never a peak an
// older kran recorded.
func othersOf(m proto.NodeMetrics, kind proto.RuntimeKind, rest, short bool) (booked, pending int64, rested bool, names []string) {
	rm, ok := m.Runtimes[kind]
	if !ok || m.Time.IsZero() || rm.OthersBooked <= 0 {
		return 0, 0, false, nil
	}
	for _, o := range rm.Others {
		names = append(names, o.Name)
	}
	used := min(max(0, rm.OthersUsed), rm.OthersBooked)
	booked = rm.OthersBooked
	lent := rm.OthersLent
	if short {
		lent = max(lent, rm.OthersLentMeasured)
	}
	if lent := min(max(0, lent), booked-used); rest && lent > 0 {
		booked, rested = booked-lent, true
	}
	return booked, booked - used, rested, names
}

// othersWords names the containers kran jobs created and left running, for
// a wait reason: "containers jobs created, counted at their peak (a, b, c
// and 2 more)"; with rest, where the node counts some of them below their
// peak, it says that those count at their recent use and a margin (SPEC
// §6.3).
func othersWords(names []string, rest bool) string {
	s := "containers jobs created, counted at their peak"
	if rest {
		s += " or, where they give room back, at their recent use and a margin"
	}
	if len(names) == 0 {
		return s
	}
	shown := names
	more := ""
	if len(names) > 3 {
		shown, more = names[:3], fmt.Sprintf(" and %d more", len(names)-3)
	}
	return s + " (" + strings.Join(shown, ", ") + more + ")"
}

// pendingMem is the part of an allocation's booking the node's live
// metrics (sampled at mt) do not show as used yet: the job may still grow
// into it.
func pendingMem(a *allocation, mt time.Time, local bool) int64 {
	if !a.at.Before(mt) {
		return a.book.Mem // placed after the sample
	}
	if a.live != nil {
		return max(0, a.book.Mem-a.live.Mem)
	}
	ramp := rampRemote
	if local {
		ramp = rampLocal
	}
	if mt.Sub(a.at) < ramp {
		return a.book.Mem
	}
	return 0
}

// pendingAskMem is pendingMem with the allocation counted at its ask: what
// the job may still grow into without lending (pool.liveAsk).
func pendingAskMem(a *allocation, mt time.Time, local bool) int64 {
	b := *a
	b.book.Mem = a.res.Mem
	return pendingMem(&b, mt, local)
}

// visibleCPUOf is the kran CPU load of an allocation as the sample at mt saw it.
func visibleCPUOf(a *allocation, mt time.Time) float64 {
	if !a.at.Before(mt) {
		return 0
	}
	if a.live != nil {
		return a.live.CPUs
	}
	return a.book.CPUs
}

// cpuFits reports whether a job of cpu CPUs fits free CPUs, heldCPU of
// cpu being room held back from it (SPEC §6.12). The overcommit applies to
// the job's own CPUs only: the held room must be free in full, so the job
// fits while own ≤ (free − held) × cpuOvercommit.
func cpuFits(cpu, heldCPU, free float64) bool {
	return cpu-heldCPU <= (free-heldCPU)*cpuOvercommit+1e-9
}

// fits reports whether need fits the runtime's pools now. cpu is the
// clamped CPU need, ak.held the part of it held back (cpuFits).
func (v *nodeView) fits(rt rtView, cpu float64, mem int64, ak ask, ignoreHolds bool) bool {
	heldCPU := ak.held.CPUs
	if ak.noBorrow && v.lacksByAsks(rt, ak.mem+ak.held.Mem, ignoreHolds) != nil {
		// It fits only on room other jobs lent; it counts at its ask, as
		// without memory lending (review A delta, D2).
		return false
	}
	for _, c := range v.charges(rt, mem, ignoreHolds) {
		if !c.p.asksFit(ak, 0, 0) {
			return false
		}
		ledger, live, freeCPU := c.p.ledgerFree(), c.p.liveFree(), c.p.freeCPU()
		if ignoreHolds {
			ledger += c.p.holdMem
			live += c.p.holdLive
			freeCPU += c.p.holdCPU
		}
		if c.mem > ledger || lacks(c.live, live) || !cpuFits(cpu, heldCPU, freeCPU) {
			return false
		}
	}
	if max := v.e.st.MaxJobs; max > 0 && v.running >= max {
		return false
	}
	return true
}

// pressure is the contention a job in the runtime would run under.
func (v *nodeView) pressure(rt rtView) pressure {
	if rt.vm && v.vm != nil {
		return v.vm.press
	}
	return v.host.press
}

// capMem is the largest job memory the runtime can ever take.
func (v *nodeView) capMem(rt rtView) int64 {
	c := v.host.capMem
	if rt.vm && v.vm != nil && v.vm.capMem < c {
		c = v.vm.capMem
	}
	return c
}

func (v *nodeView) capCPU(rt rtView) float64 {
	c := v.host.capCPU
	if rt.vm && v.vm != nil && v.vm.capCPU < c {
		c = v.vm.capCPU
	}
	if c <= 0 {
		c = 1
	}
	return c
}

// empty reports whether no kran job holds resources in the runtime's pools.
func (v *nodeView) empty(rt rtView) bool {
	for _, p := range v.pools(rt) {
		if p.allocMem > 0 || p.allocCPU > 0 || p.holdMem > 0 {
			return false
		}
	}
	return v.running == 0
}

// waitFor estimates seconds until need fits on the runtime, assuming
// running jobs end as estimated and nothing else arrives. +Inf when it
// would not fit even with every known job gone (non-kran load, foreign
// jobs with unknown ends).
//
// cpu and mem are the job's own need and ak its asks; hold is the node's
// whole hold when the job is outside its class (SPEC §6.12), else
// nothing. What is held at each step is the hold less what the class's
// jobs still running then booked: a class job that ends gives the hold
// back.
func (v *nodeView) waitFor(rt rtView, cpu float64, mem int64, hold proto.Resources, ak ask, now time.Time) float64 {
	classLeft := v.classUse
	heldNow := func() proto.Resources {
		if hold == (proto.Resources{}) {
			return hold
		}
		return proto.Resources{CPUs: math.Max(0, hold.CPUs-classLeft.CPUs), Mem: max(0, hold.Mem-classLeft.Mem)}
	}
	h := heldNow()
	akh := ak
	akh.held = h
	if v.fits(rt, cpu+h.CPUs, mem+h.Mem, akh, false) {
		return 0
	}
	type state struct {
		freeCPU      float64
		ledger, live int64
		// asks given back by the jobs that ended so far
		backCPU float64
		backMem int64
	}
	cs := v.charges(rt, mem+h.Mem, false)
	cur := make([]state, len(cs))
	for i, c := range cs {
		cur[i] = state{freeCPU: c.p.freeCPU(), ledger: c.p.ledgerFree(), live: c.p.liveFree()}
	}
	running := v.running
	for _, a := range v.allocs {
		for i, c := range cs {
			if c.p == v.vm && !a.vm {
				continue
			}
			cur[i].freeCPU += a.book.CPUs
			cur[i].ledger += a.book.Mem
			cur[i].backCPU += a.res.CPUs
			cur[i].backMem += a.res.Mem
			if v.returnsLive(c.p, a) {
				cur[i].live += a.book.Mem
			}
		}
		running--
		if inHoldClass(v.e.st, a.facts) {
			classLeft.CPUs -= a.res.CPUs
			classLeft.Mem -= a.res.Mem
		}
		// What is held now: the charges for the job's need with it (the
		// same pools, in the same order).
		h := heldNow()
		ok := true
		akh.held = h
		for i, c := range v.charges(rt, mem+h.Mem, false) {
			if c.mem > cur[i].ledger || lacks(c.live, cur[i].live) || !cpuFits(cpu+h.CPUs, h.CPUs, cur[i].freeCPU) ||
				!c.p.asksFit(akh, cur[i].backCPU, cur[i].backMem) {
				ok = false
			}
		}
		if mx := v.e.st.MaxJobs; mx > 0 && running >= mx {
			ok = false
		}
		if ok {
			left := a.end.Sub(now).Seconds()
			if left < 5 {
				// Overdue or nearly done: estimates run late; assume a bit more.
				left = 5
			}
			return left
		}
	}
	return math.Inf(1)
}

// load is a tie-break measure: the fraction of the host in use.
// startupPendingCPU returns unmaterialized startup CPU demand for a recently
// placed job, decaying linearly over cpuRampWindow (20s) once live readings
// arrive. Age is bounded first so lagging host timestamps or clock skew can
// never hold startup demand indefinitely, and fresh live CPU usage is always
// subtracted so observedKranCPU + pendingCPU never double-counts a running job.
func startupPendingCPU(a *allocation, now, mt time.Time) float64 {
	if !a.ending.IsZero() {
		return 0
	}
	age := now.Sub(a.at)
	if age >= cpuRampWindow {
		return 0
	}
	remaining := a.res.CPUs
	if a.live != nil && !a.liveAt.IsZero() && now.Sub(a.liveAt) <= lendStale {
		remaining = math.Max(0, a.res.CPUs-a.live.CPUs)
	}
	if mt.IsZero() || !a.at.Before(mt) || age < 0 {
		return remaining
	}
	decay := 1.0 - float64(age)/float64(cpuRampWindow)
	return remaining * decay
}

// effectiveUtil returns real CPU utilization plus unmaterialized startup demand
// divided by the pool's total CPU width (matching CPUBusy's denominator),
// taking the max across VM and host when running inside a VM.
func (v *nodeView) effectiveUtil(rt rtView) float64 {
	hostWidth := float64(v.e.st.Info.CPUs)
	if hostWidth <= 0 {
		hostWidth = v.host.capCPU
	}
	poolUtil := func(p *pool, width float64) float64 {
		if p == nil || width <= 0 {
			return 0
		}
		realBusy := math.Max(p.measuredBusyCPU, p.observedKranCPU)
		eff := math.Max(realBusy+p.pendingCPU, p.pendingCPU+p.cpuPenalty)
		return eff / width
	}
	u := poolUtil(&v.host, hostWidth)
	if v.inVM(rt) {
		vmWidth := float64(rt.rt.CPUs)
		if vmWidth <= 0 && v.vm != nil {
			vmWidth = v.vm.capCPU
		}
		if vu := poolUtil(v.vm, vmWidth); vu > u {
			u = vu
		}
	}
	return u
}

func (v *nodeView) load() float64 {
	if v.host.capCPU <= 0 {
		return 1
	}
	return (v.host.allocCPU + v.host.cpuPenalty) / v.host.capCPU
}

// freeCPUFor is the free CPU of the runtime's tightest pool.
func (v *nodeView) freeCPUFor(rt rtView) float64 {
	f := math.Inf(1)
	for _, p := range v.pools(rt) {
		f = math.Min(f, p.freeCPU())
	}
	return f
}

// shortCPUOvercommit bounds how far short local jobs may push allocated
// CPU past capacity (they are admitted on memory alone).
const shortCPUOvercommit = 2.0

// fitsShort is the admission check for short local jobs: memory must fit,
// CPU only within shortCPUOvercommit × capacity. ignoreHolds leaves room
// held for a starving job out (backfill.go decides whether that is fine).
func (v *nodeView) fitsShort(rt rtView, cpu float64, mem int64, ak ask, ignoreHolds bool) bool {
	if ak.noBorrow && v.lacksByAsks(rt, ak.mem+ak.held.Mem, ignoreHolds) != nil {
		return false
	}
	for _, c := range v.charges(rt, mem, ignoreHolds) {
		if !c.p.asksFit(ak, 0, 0) {
			return false
		}
		p := c.p
		ledger, live, holdCPU := p.ledgerFree(), p.liveFree(), p.holdCPU
		if ignoreHolds {
			ledger += p.holdMem
			live += p.holdLive
			holdCPU = 0
		}
		if c.mem > ledger || lacks(c.live, live) || p.allocCPU+holdCPU+cpu > shortCPUOvercommit*p.capCPU+1e-9 {
			return false
		}
	}
	if mx := v.e.st.MaxJobs; mx > 0 && v.running >= mx {
		return false
	}
	return true
}

// liveInputs are what the host's live figure and the VM's guard and growth
// claim are computed from (view): kept so that a view without some loans
// (holdloan.go) computes them again without those loans' pending memory
// (review R9).
type liveInputs struct {
	ok                       bool
	mt                       time.Time
	avail, reserve           int64
	pending, pendingVM       int64 // what admitted jobs on the host and in the VM have not used yet
	pendingAsk, pendingVMAsk int64 // the same at their asks
	grow                     int64 // the VM's growth before the bookings claim their part of it
	// reuse is what loans a job of the hold class is judged without used
	// in the VM (holdloan.go, without): pages the VM holds already, which
	// its jobs take first, so that much of them is not new to the host
	// (SPEC §6.12). A job on the host gets nothing from them.
	reuse    int64
	guard    string
	measured bool
	share    vmShare // how the VM's jobs claim that growth
}

type liveOut struct {
	guard                  string
	grow                   int64
	claimed                int64 // the memory of the VM's pending jobs the share charges
	live, liveAsk, pending int64
	reuse                  int64 // what of reuse the VM's pending jobs leave to further jobs
}

// claim is what the VM's jobs of x bytes together take newly from the host:
// by the share where the node reads what the VM holds, else all of x that
// the VM's free memory covers.
func (in liveInputs) claim(x int64) int64 {
	if in.measured {
		return in.share.charge(x)
	}
	return min(max(0, x), max(0, in.grow))
}

func (in liveInputs) compute() liveOut {
	o := liveOut{guard: in.guard, grow: in.grow}
	// The VM's pending jobs take the pages loans left in it first (reuse):
	// only beyond them do they take anything from the host.
	pendingVM, pendingVMAsk := max(0, in.pendingVM-in.reuse), max(0, in.pendingVMAsk-in.reuse)
	o.reuse = max(0, in.reuse-max(0, in.pendingVM))
	if o.guard == guardNone && in.avail-in.pending-withVMMOverhead(in.claim(pendingVM), in.measured) < in.reserve {
		// What admitted jobs have not used yet will come off the host's
		// available memory: jobs on the host with all of it, jobs in the
		// VM with what they claimed of the host. With that the host is
		// below the owner's reserve, the buffer for whatever kran does not
		// measure. The host is not short now (that is guardHostShort): the
		// reason says what is (SPEC §6.3, (c')).
		o.guard, o.grow = guardPlaced, 0
	}
	if o.guard == guardNone {
		claimed := in.claim(pendingVM)
		o.grow -= claimed
		o.claimed = pendingVM
		// The hypervisor's share for those pages, as in the pass that
		// placed them.
		pendingVM = withVMMOverhead(claimed, in.measured)
		// The same with every placed job at its ask (pool.liveAsk).
		pendingVMAsk = withVMMOverhead(in.claim(pendingVMAsk), in.measured)
	}
	o.live = in.avail - in.reserve - in.pending - pendingVM
	o.liveAsk = in.avail - in.reserve - in.pendingAsk - pendingVMAsk
	o.pending = in.pending + pendingVM
	return o
}
