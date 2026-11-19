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

// lendable reports whether a job lends what it does not use now: the node
// it runs on lends (and says so: an older node does not), the job is not
// firm, it has been measured for the warm-up and its last reading is
// fresh, and the host is not short of memory (then every job counts its
// ask, so nothing more goes there until real room returns).
func (a *allocation) lendable(st proto.NodeState, now time.Time) bool {
	if a.firm || st.Bookings != proto.BookingsUse || a.live == nil || a.liveSince.IsZero() {
		return false
	}
	if now.Sub(a.liveSince) < lendWarmup || now.Sub(a.liveAt) > lendStale {
		return false
	}
	m := st.Metrics
	return !m.Time.IsZero() && !hostShortOfMemory(m, st.Info, st.Reserve.Mem)
}

// booking is what the allocation counts on its node now (SPEC §6.3).
func (a *allocation) booking(st proto.NodeState, now time.Time) proto.Resources {
	if !a.lendable(st, now) {
		return a.res
	}
	peak := max(a.peakMem, a.live.Mem)
	mem := min(a.res.Mem, max(int64(float64(peak)*lendFactor), peak+lendMemMargin))
	p := math.Max(a.recentCPU(now), a.live.CPUs)
	cpu := math.Min(a.res.CPUs, math.Max(p*lendFactor, p+lendCPUMargin))
	return proto.Resources{CPUs: cpu, Mem: mem}
}
