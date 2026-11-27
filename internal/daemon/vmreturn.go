package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Returning a VM's memory (SPEC §6.3). A guest kernel keeps what it read
// as page cache until something needs the memory, and nothing in the guest
// does: the host's shortage is not the guest's. A hypervisor with free page
// reporting takes back only what the guest frees, in free blocks of 2 MiB,
// so a guest whose memory is all page cache holds the host's memory as if
// it were in use (2026-11-27, macbook-temp, a krunkit VM of 36 GiB with one
// job: 23 GiB of guest page cache, the krunkit process holding 30 GB, the
// Mac at macOS's warn with 3.5 of 4 GiB swap, and kran's guard binding the
// whole VM to the Mac's live memory). So the node, which sees both, keeps
// the guest's page cache small: beyond vmCacheShare of the VM always, and
// beyond vmCacheShareShort while the host is short of memory, it asks the
// guest's kernel to reclaim (memory.reclaim on the guest's root cgroup: its
// own reclaim, coldest first) and then compacts the guest's free memory so
// the freed pages form blocks the hypervisor takes. The guard does not
// change: it binds the VM while the host is short, and lets go when the
// host's own verdict does.
const (
	vmReturnEvery = time.Minute
	// vmCacheShare and vmCacheShareShort: the page cache a guest keeps,
	// as parts of its memory, while the host is fine and while it is short.
	vmCacheShare      = 4
	vmCacheShareShort = 32
	vmCacheFloorShort = 512 << 20
	// A step reclaims at least vmReturnMinStep (vmReturnMinStepShort while
	// the host is short) and at most vmReturnMaxStep: small steps are not
	// worth a container, large ones evict a running job's hot files at once.
	vmReturnMinStep      = 1 << 30
	vmReturnMinStepShort = 256 << 20
	vmReturnMaxStep      = 8 << 30
	// While the host is short and nothing is left to reclaim, the guest's
	// free memory is compacted at most this often (free memory a load left
	// in pieces below 2 MiB stays with the guest).
	vmCompactEvery   = 5 * time.Minute
	vmCompactMinFree = 1 << 30
	// vmReturnLogEvery: the log sums the steps up at most this often.
	vmReturnLogEvery = 10 * time.Minute
)

// vmReturnStep is what one pass asks of the guest: bytes to reclaim, and
// whether to compact.
type vmReturnStep struct {
	reclaim int64
	compact bool
	short   bool // the host is short of memory
}

func (s vmReturnStep) none() bool { return s.reclaim <= 0 && !s.compact }

// planVMReturn decides one pass from the node's own sample. lastCompact is
// when the guest was last compacted.
func planVMReturn(info proto.NodeInfo, m proto.NodeMetrics, reserve int64, lastCompact, now time.Time) vmReturnStep {
	rt, ok := m.Runtimes[proto.RuntimeContainer]
	if !ok || !rt.Inside.Good(m.Time) || !rt.Inside.VMReturnsFree {
		// No reading, or a VM that keeps what its guest frees: reclaiming
		// would cost the jobs their cache and give the host nothing.
		return vmReturnStep{}
	}
	in := rt.Inside
	if in.SwapTotal > 0 {
		// memory.reclaim would swap processes' memory out as well.
		return vmReturnStep{}
	}
	st := vmReturnStep{short: scheduler.HostShortOfMemory(m, info, reserve)}
	keep, minStep := in.MemTotal/vmCacheShare, int64(vmReturnMinStep)
	if st.short {
		keep, minStep = max(vmCacheFloorShort, in.MemTotal/vmCacheShareShort), vmReturnMinStepShort
	}
	if excess := in.FileCache - keep; excess >= minStep {
		st.reclaim = min(excess, vmReturnMaxStep)
		st.compact = true
		return st
	}
	st.compact = st.short && in.MemFree >= vmCompactMinFree && (lastCompact.IsZero() || now.Sub(lastCompact) >= vmCompactEvery)
	return st
}

// vmReturnLoop runs planVMReturn every vmReturnEvery on a node whose
// executor can reach its VM, unless runtime.container.vm_return is "off".
func (d *Daemon) vmReturnLoop(ctx context.Context) {
	r, ok := d.deps.Exec.(execenv.VMMemoryReturner)
	if !ok || d.cfg.VMReturnOff {
		return
	}
	t := time.NewTicker(vmReturnEvery)
	defer t.Stop()
	var (
		lastStep, lastCompact, lastLog time.Time
		sum                            vmReturnSum
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m := d.deps.Prober.Sample()
		if rt, ok := m.Runtimes[proto.RuntimeContainer]; !ok || rt.Inside == nil || !rt.Inside.Time.After(lastStep) {
			continue // judge a step by a reading taken after it, never before
		}
		now := d.now()
		st := planVMReturn(d.nodeInfo(), m, d.reserve().Mem, lastCompact, now)
		if st.none() {
			continue
		}
		res, err := r.ReturnVMMemory(ctx, st.reclaim, st.compact)
		lastStep = d.now()
		if st.compact {
			lastCompact = lastStep
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			sum.failed++
			sum.lastErr = err.Error()
		} else {
			sum.add(st, res)
		}
		if lastLog.IsZero() || lastStep.Sub(lastLog) >= vmReturnLogEvery {
			d.logf("%s", sum.line())
			lastLog, sum = lastStep, vmReturnSum{}
		}
	}
}

// vmReturnSum sums the steps between two log lines.
type vmReturnSum struct {
	steps, short, failed int
	asked, freed         int64
	lastErr              string
}

func (s *vmReturnSum) add(st vmReturnStep, res execenv.VMReturn) {
	s.steps++
	if st.short {
		s.short++
	}
	s.asked += st.reclaim
	s.freed += max(0, res.FreeAfter-res.FreeBefore)
}

func (s vmReturnSum) line() string {
	out := fmt.Sprintf("vm memory: %d step(s) gave the guest's page cache back (%d while the host was short of memory): %d MiB asked, the guest's free memory grew by %d MiB",
		s.steps, s.short, s.asked>>20, s.freed>>20)
	if s.failed > 0 {
		out += fmt.Sprintf("; %d step(s) failed, the last: %s", s.failed, s.lastErr)
	}
	return out
}
