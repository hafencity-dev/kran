package scheduler

import (
	"math"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Bookings follow use (SPEC §6.3). A job is placed with its ask (what it
// was admitted with) and books it in full at first (memory: its learned
// need where it has one). Once it has been measured for its warm-up, what it
// booked and does not use is lent to other jobs.
//
// CPUs: once it has been measured for the node's cpu_lend_after (25 s by
// default; 2 minutes where the node does not say: proto.CPULendOld), half
// again the most it used in the node's cpu_lend_window (60 s; 5 minutes
// where it does not say), at least lendCPUMargin more, never more than its
// ask (cpuLendOf). A job's CPUs follow its use sooner than its
// memory: a CPU lent and wanted back slows jobs, it ends none.
//
// Memory: what it uses now that the kernel cannot take back (anonymous
// memory, shmem/tmpfs, kernel memory; never page cache) at its highest in
// the last lendMemWindow, plus the most it grew within one lendMemBucket
// there after its warm-up (its own recent growth), never more than its
// ask. No fixed margin and no
// floor at the run's earlier peak: a job that stops growing books what it
// holds, and one that grows books its rise again on top. A job that grows
// faster than its bookings follow is met by the node's memory guards
// (lendStop: nothing more is admitted there) and, in a squeeze, by the
// node ending its youngest low-priority job that may be started again
// (SPEC §6.3, daemon/squeeze.go). Every job's memory is booked so, a firm
// one and one of the node's hold class too (booksByUse); they keep their
// CPU ask and their kept place in the kill order. A job whose readings
// show it idle is booked so too (SPEC §6.3: an idle reading is a
// measurement): room it booked and does not use is lent only to a job that
// may be started again, only within what the node measures as free
// (pool.liveMem), and what the job's work uses out of its reading is in
// that measurement. Except on a Linux node while a native kran job is
// booked there (idleKeepsAskOn): there an idle job keeps its memory ask.
//
// Memory by age: a job whose curve family has a use curve
// (Estimate.MemCurve) is booked, from its admission, at the curve's entry
// for its age (what runs of its family still used from that age on, p90 ×
// 1.25), at least its own recent use and rise as above: no warm-up. Older
// than the curve's last entry (an age too few runs lived to), or after a
// reading above the curve at its age (a run unlike its family), it is
// booked by its own recent use as above.
const (
	lendWarmup    = 2 * time.Minute
	lendStale     = 20 * time.Second
	lendFactor    = 1.5
	lendCPUMargin = 0.25
	// lendCPUWindow is the window of CPU peaks the idle test
	// (unmeasuredUse) reads, a rule of memory; a job's CPU booking reads
	// the node's cpu_lend_window (cpuLendOf).
	lendCPUWindow = 5 * time.Minute
	// lendCPUBucket: CPU peaks are kept per bucket of this length, for
	// cpuPeakKeep (the longest cpu_lend_window a node may set).
	lendCPUBucket = 30 * time.Second
	cpuPeakKeep   = proto.CPULendWindowMax
	// lendMemWindow: memory is booked by its use and rise within this
	// long; lendMemBucket: readings are kept per bucket of this length.
	lendMemWindow = 5 * time.Minute
	lendMemBucket = 30 * time.Second
	// lendIdleCPU: a job whose readings showed less than this many CPUs at
	// their most over lendCPUWindow, after its warm-up, reads idle
	// (unmeasuredUse). The job of 2026-11-26 read about 0.004 CPUs with
	// peaks of 0.09; a docs check that works reads 0.3 steadily.
	lendIdleCPU = 0.25
)

// A restartable job without a memory curve may lend sooner. Curves already
// apply from admission. Keep the longer fallback when a curve stops fitting,
// and when a restored job has no reliable permission to retry.
func (a *allocation) memoryWarmup() time.Duration {
	if a.mayRerun && !a.firm && len(a.memCurve) == 0 {
		return time.Minute
	}
	return lendWarmup
}

// unmeasuredUse reports a job whose readings, after its warm-up, show it
// doing nothing: at most lendIdleCPU over the whole of lendCPUWindow. Such
// a job keeps its memory ask only where the room it would lend could cost
// a job that may not be started again (idleKeepsAsk); elsewhere its
// reading is a measurement like any other (SPEC §6.3).
func (a *allocation) unmeasuredUse(now time.Time) bool {
	if a.live == nil || now.Sub(a.liveSince) < a.memoryWarmup() {
		return false
	}
	return math.Max(a.recentCPU(now, lendCPUWindow), a.live.CPUs) < lendIdleCPU
}

// idleKeepsAskOn reports whether an idle job on the node keeps its memory
// ask (SPEC §6.3, "An idle reading"): on a Linux node while a native kran
// job is booked there. Native jobs run in kran.slice, whose MemoryMax
// follows the machine's available memory less the reserve; a container
// lender that wakes on room a borrower took pushes the machine below its
// reserve, the slice's limit falls to what it holds, and the kernel ends a
// native job there, not the borrower, which runs outside the slice. A job
// in a runtime with memory of its own (vm) grows inside its VM.
//
// And on a node whose container runtime says it gives borrowers no kill
// score (proto.Runtime.NoKillScore; none in this version, rootless Docker
// included): there a borrower is not first in the kernel's kill order, and
// a lender that wakes into the machine's out-of-memory may be the job the
// kernel ends.
func idleKeepsAskOn(st proto.NodeState, allocs map[string]*allocation) bool {
	for _, rt := range st.Info.Runtimes {
		if rt.Kind == proto.RuntimeContainer && rt.NoKillScore {
			return true
		}
	}
	if st.Info.OS != "linux" {
		return false
	}
	for _, a := range allocs {
		if a.rt != proto.RuntimeContainer {
			return true
		}
	}
	return false
}

// memSpan is the least and the most memory a job used in one bucket of
// time (lendMemBucket).
type memSpan struct {
	at     time.Time // start of the bucket
	lo, hi int64
}

// recentMem is the most memory the job used within lendMemWindow (top)
// and the most it grew within one lendMemBucket there (rise): from the
// least to the most of one bucket, or from the most of a bucket to the
// most of the next. Only buckets that start after its warm-up count
// toward the rise: its start-up ramp is no growth to expect again. The
// rise is what it may add before a reading shows it, since a booking
// follows every reading.
func (a *allocation) recentMem(now time.Time) (top, rise int64) {
	settled := a.liveSince.Add(a.memoryWarmup())
	prevHi, havePrev := int64(0), false
	for _, b := range a.memSpans {
		if now.Sub(b.at) > lendMemWindow+lendMemBucket {
			continue
		}
		top = max(top, b.hi)
		if !b.at.Before(settled) {
			rise = max(rise, b.hi-b.lo)
			if havePrev {
				rise = max(rise, b.hi-prevHi)
			}
		}
		prevHi, havePrev = b.hi, true
	}
	return top, rise
}

// cpuPeak is the most CPUs a job used in one bucket of time.
type cpuPeak struct {
	at  time.Time // start of the bucket
	max float64
}

// observe records a reading of the job's use (UpdateJobUsage).
func (a *allocation) observe(live proto.Resources, now time.Time) {
	if a.liveSince.IsZero() || now.Sub(a.liveAt) > lendStale {
		// The first reading, or the first after readings stopped: the
		// warm-up starts (again).
		a.liveSince = now
	}
	l := live
	a.live, a.liveAt = &l, now
	if n := len(a.memSpans); n > 0 && now.Sub(a.memSpans[n-1].at) < lendMemBucket {
		a.memSpans[n-1].lo = min(a.memSpans[n-1].lo, live.Mem)
		a.memSpans[n-1].hi = max(a.memSpans[n-1].hi, live.Mem)
	} else {
		a.memSpans = append(a.memSpans, memSpan{at: now, lo: live.Mem, hi: live.Mem})
	}
	for len(a.memSpans) > 0 && now.Sub(a.memSpans[0].at) > lendMemWindow+lendMemBucket {
		a.memSpans = a.memSpans[1:]
	}
	if a.curveStart.IsZero() {
		a.curveStart = now
	}
	if c, ok := proto.MemCurveAt(a.memCurve, now.Sub(a.curveStart)); ok && live.Mem > c {
		a.offCurve = true
	}
	if n := len(a.cpuPeaks); n > 0 && now.Sub(a.cpuPeaks[n-1].at) < lendCPUBucket {
		a.cpuPeaks[n-1].max = math.Max(a.cpuPeaks[n-1].max, live.CPUs)
	} else {
		a.cpuPeaks = append(a.cpuPeaks, cpuPeak{at: now, max: live.CPUs})
	}
	for len(a.cpuPeaks) > 0 && now.Sub(a.cpuPeaks[0].at) > cpuPeakKeep+lendCPUBucket {
		a.cpuPeaks = a.cpuPeaks[1:]
	}
}

// recentCPU is the most CPUs the job used within window (by buckets of
// lendCPUBucket: a bucket counts while it started at most window +
// lendCPUBucket ago).
func (a *allocation) recentCPU(now time.Time, window time.Duration) float64 {
	p := 0.0
	for _, b := range a.cpuPeaks {
		if now.Sub(b.at) <= window+lendCPUBucket {
			p = math.Max(p, b.max)
		}
	}
	return p
}

// cpuLendOf is how the node books a lending job's CPUs (SPEC §6.3): the
// figures it says (NodeState.CPULend), held within the bounds the config
// enforces, or the old rule's where it does not say (an older node, which
// books so itself: an origin of this version then counts its jobs there as
// the node does) or says a figure that is zero, negative or not a number
// (proto.CPULend.Durations).
func cpuLendOf(st proto.NodeState) (after, window time.Duration) {
	after, window = st.CPULend.Durations()
	return after, min(window, cpuPeakKeep)
}

// lendStop reports whether nothing may be lent on the node now by a job
// in runtime rt: no metrics, or the host is short of memory (pressure,
// under a tenth available, available below the owner's reserve), or, for a
// job in a VM (vm), the VM itself is: no good reading from inside it, or
// under a tenth of its memory available there. Then the job counts its
// ask, so nothing more goes there until real room returns.
func lendStop(st proto.NodeState, rt proto.RuntimeKind, vm bool) bool {
	m := st.Metrics
	if m.Time.IsZero() || hostShortOfMemory(m, st.Info, st.Reserve.Mem) {
		return true
	}
	if !vm {
		return false
	}
	in := m.Runtimes[rt].Inside
	return !in.Good(m.Time) || in.MemAvailable < in.MemTotal/10
}

// restOnAShortHost reports whether the containers kran jobs left resting in
// a runtime with memory of its own give back their room although the host
// reads short of memory (SPEC §6.3, "a container at rest on a short host").
// Withheld there, every resting test server counted at its whole peak and
// what it might take again came off the host's live figure: on 2026-12-02
// a Mac at pressure level warn with 52 % free and nothing running took no
// job for over half an hour, not even one that would have collected those
// servers, and the same Mac took none for 5.5 hours while nine of them held
// 2.4 GiB. It holds also while kran jobs run or are booked there: on a
// short host nothing is lent (lendStop), so every job there is booked at
// its ask and what it may still grow into is charged in full against the
// live figure; the room the servers give back hides no job's growth. (The
// first version of this rule asked for no kran job on the node; with one
// running, the usual case, it gave nothing back.) It holds where:
//   - the host is short by its pressure alone (not critical; its available
//     memory above the owner's reserve and a tenth of the machine), so the
//     live figure it gives what is admitted is still real room;
//   - the runtime's own reading is good and not short (lendStop's VM test);
//   - the node says some of them rest (OthersLent or OthersLentMeasured: the 10-minute rule,
//     less the two largest parts kept for a wake, as always).
//
// Every job admitted there still fits the host's live memory in full (the
// guard stays), and its own booking stays at its ask (lendStop).
func restOnAShortHost(st proto.NodeState, rt proto.RuntimeKind) bool {
	m := st.Metrics
	if m.Time.IsZero() {
		return false
	}
	if m.MemPressureLevel == proto.MemLevelCritical || m.MemAvailable < st.Reserve.Mem ||
		st.Info.MemTotal > 0 && m.MemAvailable < st.Info.MemTotal/10 {
		return false
	}
	rm, ok := m.Runtimes[rt]
	if !ok || rm.OthersLent <= 0 && rm.OthersLentMeasured <= 0 {
		return false
	}
	in := rm.Inside
	return in.Good(m.Time) && in.MemAvailable >= in.MemTotal/10
}

// lendsMemory reports whether the node lends memory by the rule of this
// version (SPEC §6.3): its accept.lend names memory and it says it books by
// use. A node that lends memory by an older rule (it does not say
// mem_by_use) gets no memory lent by this scheduler: every job's memory
// counts at its ask there.
func lendsMemory(st proto.NodeState) bool {
	return proto.LendsWhat(st.Lends, proto.LendMem) && st.MemByUse
}

// lendsMem reports whether a job with these facts may lend memory on the
// node (SPEC §6.3): the node lends memory, the job is not firm, not of the
// node's hold class, and kran can rank it in the kernel's kill order: not a
// native job on macOS. A job without a learned need lends too, and so does
// a container job with the Docker socket: what it starts beside itself is
// in the runtime's measured memory, which bounds every admission, and a
// borrower goes before it in the kill order.
func lendsMem(st proto.NodeState, firm, holdClass, noMemLend bool) bool {
	return lendsMemory(st) && !firm && !holdClass && !noMemLend
}

// booksByUse reports whether a job's memory is booked by its real use on
// the node (SPEC §6.3): wherever the node lends memory, every job kran can
// rank in the kill order (not a native job on macOS), a firm one and one
// of the node's hold class too (the owner's decision of 2026-11-26: no
// exception). Those two keep the kept place in the kill order (keptOn) and
// are never ended in a squeeze; lendsMem, the lender's place, stays theirs
// to lack.
func booksByUse(st proto.NodeState, noMemLend bool) bool {
	return lendsMemory(st) && !noMemLend
}

// keptOn reports a job that must not be squeezed where the node lends
// memory: a --firm job or one of the node's hold class (SPEC §6.3). It lends
// nothing and borrows nothing, so it is the last of kran's jobs the kernel
// ends, after the lenders (oomscore.Kept).
func keptOn(st proto.NodeState, firm, holdClass bool) bool {
	return lendsMemory(st) && (firm || holdClass)
}

// noMemLendOn reports a job that never lends memory in rt on the node: a
// native job on macOS (no kill order kran can rank it in).
func noMemLendOn(st proto.NodeState, rt proto.RuntimeKind) bool {
	return rt != proto.RuntimeContainer && st.Info.OS == "darwin"
}

// fixedNativeOn reports a Linux node on which a native kran job that may
// not be started again is booked (SPEC §6.3): there no container job
// borrows. Native jobs run in kran.slice, whose MemoryMax follows the
// machine's available memory less the reserve; a container borrower runs
// outside it, so when a lender grows back into what it lent (an idle one
// that wakes, or a working one faster than its booking follows) the
// slice's limit falls and the kernel ends a job inside the slice, not the
// borrower. A native borrower is inside the slice, first there (score
// 1000), and may borrow as before.
func fixedNativeOn(st proto.NodeState, allocs map[string]*allocation) bool {
	if st.Info.OS != "linux" {
		return false
	}
	for _, a := range allocs {
		if a.rt != proto.RuntimeContainer && !a.mayRerun {
			return true
		}
	}
	return false
}

// mayBorrowOn reports whether a job may be placed on lent memory on the
// node (SPEC §6.3): only a job that may be started again (JobSpec.MayBorrow,
// which also keeps firm jobs out), and that kran can rank first in the
// kernel's kill order (not a native job on macOS: noMemLend). On a node that
// holds room back for a class (§6.12) no job borrows: the class never does,
// and a borrower outside it would keep the class out of its held room once
// the class's own jobs end (they count against the hold while they run).
func mayBorrowOn(st proto.NodeState, mayBorrow, holdClass, noMemLend bool) bool {
	return mayBorrow && !holdClass && !noMemLend && !nodeHolds(st)
}

// nodeHolds reports whether the node holds room back for a class of jobs.
func nodeHolds(st proto.NodeState) bool { return st.AcceptRule != nil && st.AcceptRule.Hold != nil }

// admissionNeed is what a job needs at its start where memory is lent: its
// family's curve at age 0, else its learned need (0: not known).
func admissionNeed(est proto.Estimate) int64 {
	if len(est.MemCurve) > 0 {
		return est.MemCurve[0]
	}
	return est.LearnedMem
}

// curveBooking is what the allocation's family curve books it at now (lend.go,
// memory by age): the curve's entry at its age, at least its own recent use
// and rise (recentMem); false when the curve does not book it: none, a
// reading above it, or an age past its last entry (then the run's own
// peak books it, as without a curve). Before its first reading: the first
// entry.
func (a *allocation) curveBooking(now time.Time) (int64, bool) {
	if len(a.memCurve) == 0 || a.offCurve {
		return 0, false
	}
	if a.curveStart.IsZero() {
		return a.memCurve[0], true
	}
	c, ok := proto.MemCurveAt(a.memCurve, now.Sub(a.curveStart))
	if !ok {
		return 0, false
	}
	top, rise := a.recentMem(now)
	return max(c, top+rise), true
}

// admissionMem is the memory a job is booked at when it is placed: its
// ask, or its learned need where the node lends memory to it and it asked
// for more (SPEC §6.3: the room is free before the job starts; the ask
// stays its cap's basis).
func admissionMem(st proto.NodeState, rt proto.RuntimeKind, vm bool, ask, learned int64, noMemLend bool) int64 {
	if learned <= 0 || !booksByUse(st, noMemLend) || lendStop(st, rt, vm) {
		return ask
	}
	return min(ask, learned)
}

// booking is what the allocation counts on its node now (SPEC §6.3).
//
// CPUs: after the node's cpu_lend_after of fresh readings, half again the
// most it used in the node's last cpu_lend_window, at least lendCPUMargin
// more, never above its ask (cpuLendOf). A firm job and one of the hold
// class keep their CPU ask.
// Memory (where lent, for every job: booksByUse): from admission its
// learned need (its ask without one) until it has been measured for
// its memory warm-up; then its recent use and
// rise (recentMem), never above its ask; its ask again when its readings
// stop, or after a restart until it is read again. Wherever the node books
// memory by use, a job that uses more than that (more than its ask: an
// ask below its need) books what it uses: its most within lendMemWindow
// (SPEC §6.3).
func (a *allocation) booking(st proto.NodeState, now time.Time) proto.Resources {
	b := a.bookingBelowUse(st, now)
	if lendsMemory(st) && a.live != nil && now.Sub(a.liveAt) <= lendStale {
		top, _ := a.recentMem(now)
		b.Mem = max(b.Mem, top, a.live.Mem)
	}
	return b
}

// bookingBelowUse is booking without its floor at the job's own use.
func (a *allocation) bookingBelowUse(st proto.NodeState, now time.Time) proto.Resources {
	b := a.res
	if lendStop(st, a.rt, a.vm) {
		return b
	}
	hold := a.holdClass || inHoldClass(st, a.facts)
	fresh := a.live != nil && now.Sub(a.liveAt) <= lendStale
	// A firm job and one of the hold class keep their CPU ask (a CPU lent
	// slows, and these jobs are the timing-sensitive ones); their memory is
	// booked by real use like every job's (booksByUse).
	if after, window := cpuLendOf(st); !a.firm && !hold && proto.LendsWhat(st.Lends, proto.LendCPUs) && fresh && now.Sub(a.liveSince) >= after {
		p := math.Max(a.recentCPU(now, window), a.live.CPUs)
		b.CPUs = math.Min(a.res.CPUs, math.Max(p*lendFactor, p+lendCPUMargin))
	}
	// An idle reading where the room it lends could cost a job that may not
	// be started again (idleKeepsAskOn): the job keeps its memory ask (its
	// CPUs are lent as before).
	if a.idleKeepsAsk && !a.vm && a.unmeasuredUse(now) {
		return b
	}
	if c, on := a.curveBooking(now); on && booksByUse(st, a.noMemLend || noMemLendOn(st, a.rt)) {
		switch {
		case fresh:
			b.Mem = min(a.res.Mem, c)
		case a.live == nil && !a.restored:
			b.Mem = min(a.res.Mem, c) // admission: not read yet
		}
	} else if booksByUse(st, a.noMemLend || noMemLendOn(st, a.rt)) {
		switch {
		case fresh:
			top, rise := a.recentMem(now)
			top = max(top, a.live.Mem)
			shown := top + rise
			switch {
			case now.Sub(a.liveSince) >= a.memoryWarmup():
				b.Mem = min(a.res.Mem, shown)
			case a.learnedMem > 0:
				// Its warm-up: its learned need, or more if it shows more.
				b.Mem = min(a.res.Mem, max(a.learnedMem, shown))
			}
		case a.live == nil && !a.restored && a.learnedMem > 0:
			b.Mem = min(a.res.Mem, a.learnedMem) // admission: not read yet
		}
	}
	return b
}
