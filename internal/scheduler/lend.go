package scheduler

import (
	"math"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Bookings follow use (SPEC §6.3). A job is placed with its ask (what it
// was admitted with) and books it in full at first. Once it has been
// measured for lendWarmup, what it booked and does not use is lent to
// other jobs: its booking becomes half again its peak, at least
// lendMemMargin (memory) or lendCPUMargin (CPUs) more, never more than its
// ask. Memory keeps its peak for the job's whole run; CPU forgets it after
// lendCPUWindow. Every check of room reads the booking (allocation.book),
// never the ask; the ask (allocation.res, Placement.Alloc) stays what the
// job's cap is derived from.
const (
	lendWarmup    = 2 * time.Minute
	lendStale     = 20 * time.Second
	lendFactor    = 1.5
	lendMemMargin = gib
	lendCPUMargin = 1.0
	lendCPUWindow = 5 * time.Minute
	// lendCPUBucket: CPU peaks are kept per bucket of this length.
	lendCPUBucket = 30 * time.Second
)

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
	a.peakMem = max(a.peakMem, live.Mem)
	if n := len(a.cpuPeaks); n > 0 && now.Sub(a.cpuPeaks[n-1].at) < lendCPUBucket {
		a.cpuPeaks[n-1].max = math.Max(a.cpuPeaks[n-1].max, live.CPUs)
	} else {
		a.cpuPeaks = append(a.cpuPeaks, cpuPeak{at: now, max: live.CPUs})
	}
	for len(a.cpuPeaks) > 0 && now.Sub(a.cpuPeaks[0].at) > lendCPUWindow+lendCPUBucket {
		a.cpuPeaks = a.cpuPeaks[1:]
	}
}

// recentCPU is the most CPUs the job used within lendCPUWindow.
func (a *allocation) recentCPU(now time.Time) float64 {
	p := 0.0
	for _, b := range a.cpuPeaks {
		if now.Sub(b.at) <= lendCPUWindow+lendCPUBucket {
			p = math.Max(p, b.max)
		}
	}
	return p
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

// lendsMem reports whether a job with these facts may lend memory on the
// node (SPEC §6.3): the node lends memory, the job's need is learned, it
// is not firm, not of the node's hold class, and kran can rank it in the
// kernel's kill order and sees all its memory: not a container job with the
// Docker socket (its sibling containers are not its reading), not a native
// job on macOS.
func lendsMem(st proto.NodeState, learned int64, firm, holdClass, noMemLend bool) bool {
	return proto.LendsWhat(st.Lends, proto.LendMem) && learned > 0 && !firm && !holdClass && !noMemLend
}

// noMemLendOn reports a job that never lends memory in rt on the node.
func noMemLendOn(st proto.NodeState, rt proto.RuntimeKind, noDocker bool) bool {
	if rt == proto.RuntimeContainer {
		return !noDocker
	}
	return st.Info.OS == "darwin"
}

// inHoldClass reports whether the job is of the node's hold class (it may
// use the held room; SPEC §6.12): such a job never lends there.
func inHoldClass(st proto.NodeState, j proto.AcceptJob) bool {
	r := st.AcceptRule
	return r != nil && r.Hold != nil && r.HeldFrom(j) == (proto.Resources{})
}

// admissionMem is the memory a job is booked at when it is placed: its
// ask, or its learned need where the node lends memory to it and it asked
// for more (SPEC §6.3: the room is free before the job starts; the ask
// stays its cap's basis).
func admissionMem(st proto.NodeState, rt proto.RuntimeKind, vm bool, ask, learned int64, firm, holdClass, noMemLend bool) int64 {
	if !lendsMem(st, learned, firm, holdClass, noMemLend) || lendStop(st, rt, vm) {
		return ask
	}
	return min(ask, learned)
}

// booking is what the allocation counts on its node now (SPEC §6.3).
//
// CPUs: after lendWarmup of fresh readings, half again the most it used in
// the last lendCPUWindow, at least lendCPUMargin more, never above its ask.
// Memory (where lent): from admission its learned need; with readings, also
// at least half again its peak and lendMemMargin more; never above its
// ask; its ask again when its readings stop, or after a restart until it is
// read again.
func (a *allocation) booking(st proto.NodeState, now time.Time) proto.Resources {
	b := a.res
	hold := a.holdClass || inHoldClass(st, a.facts)
	if a.firm || hold || lendStop(st, a.rt, a.vm) {
		return b
	}
	fresh := a.live != nil && now.Sub(a.liveAt) <= lendStale
	if proto.LendsWhat(st.Lends, proto.LendCPUs) && fresh && now.Sub(a.liveSince) >= lendWarmup {
		p := math.Max(a.recentCPU(now), a.live.CPUs)
		b.CPUs = math.Min(a.res.CPUs, math.Max(p*lendFactor, p+lendCPUMargin))
	}
	if lendsMem(st, a.learnedMem, a.firm, hold, a.noMemLend || noMemLendOn(st, a.rt, a.noDocker)) {
		switch {
		case fresh:
			peak := max(a.peakMem, a.live.Mem)
			b.Mem = min(a.res.Mem, max(a.learnedMem, int64(float64(peak)*lendFactor), peak+lendMemMargin))
		case a.live == nil && !a.restored:
			b.Mem = min(a.res.Mem, a.learnedMem) // admission: not read yet
		}
	}
	return b
}
