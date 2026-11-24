package scheduler

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job in a VM is charged to the host only with the part of its memory
// that can be pages the VM never touched (SPEC §6.3). Measured on 2026-11-24
// on the Dev-Mac (a Mac Studio with 96 GiB, its Colima VZ VM 43 GiB): after
// about two hours the VM had touched 40.2 GiB, inside it MemFree was 13.6
// GiB, Cached 23 GiB and MemAvailable 38.7 GiB; the host had 11.2 GiB
// available, 3.2 GiB above its 8 GiB reserve. The VM's page cache is not
// reclaimed while free memory is above its watermarks, so a job is served
// from the free pages first; of those only the never-touched ones (U) are
// new to the host, and the expectation is uniform over the free pages (F):
// a job of x is charged ceil(min(x, F) * U / F), plus the pages the host
// holds compressed.
//
// Hand-computed for these numbers (GiB, to the byte in the asserts):
//   overhead = 43 / 20 = 2.15           (the VM keeps it for itself)
//   U = (43 - 40.2) + 2.15 = 4.95       (at most MemFree 13.6)
//   F = 13.6 - 2.15        = 11.45
//   a job of 10: 10 * 4.95 / 11.45 = 4.3231, with the hypervisor's share
//   (one part in 128) 4.3569; of 7: 3.0262, with the share 3.0498.

// devMac is the Dev-Mac with the host's available memory hostAvail, and the
// VM's reading: memFree and memAvail inside, touched (the host memory the VM
// has touched and holds; 0: not read) and compressed (the part of it the
// host holds compressed or swapped out; it comes back when a job touches it).
func devMac(now time.Time, hostAvail, memFree, memAvail, touched, compressed int64) proto.NodeState {
	n := smallMac(now, hostAvail, memFree, touched, compressed, "")
	n.Info.MemTotal = 96 * gib
	n.Info.Runtimes[0].Mem = 96 * gib
	n.Info.Runtimes[1].Mem = 43 * gib
	n.Reserve = proto.Resources{CPUs: 2, Mem: 8 * gib}
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.MemAvailable = memAvail
	rm.Inside = &proto.RuntimeInside{Time: now, MemTotal: 43 * gib, MemAvailable: memAvail, MemFree: memFree,
		VMTouched: touched, VMCompressed: compressed}
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	return n
}

// devMacNow is the Dev-Mac with the figures above and the host's available
// memory hostAvail.
func devMacNow(hostAvail, compressed int64) proto.NodeState {
	return devMac(t0, hostAvail, fgib(13.6), fgib(38.7), fgib(40.2), compressed)
}

// The Dev-Mac's 3.2 GiB above the reserve: the 10 GiB job is charged 4.36
// GiB and does not fit (the rule before charged it about 5 GiB; a linear
// share of MemAvailable would have charged 1.3 GiB, which the VM's free
// pages being used first does not support). A 7 GiB job is charged 3.05
// GiB and fits, and 7.34 GiB is the largest that does.
func TestVMClaimDevMacCharge(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(fgib(11.2), 0))
	pending(t, s.Submit(newJob("big", "a", 4, 10*gib, 600, onNode("there"))))
	// The largest job: 3.2 GiB less the hypervisor's share is 3.175 GiB;
	// * F / U = 7.344 GiB.
	if room := s.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer].Mem; room < fgib(7.34) || room > fgib(7.35) {
		t.Errorf("the largest job = %.4f GiB, want 7.344", float64(room)/float64(gib))
	}
	pending(t, s.Submit(newJob("eight", "a", 4, 8*gib, 600, onNode("there"))))
	placed(t, s.Submit(newJob("seven", "a", 4, 7*gib, 600, onNode("there"))))
	// 11.2 GiB available - 8 reserve - the 7 GiB job's 3274744059 bytes.
	if got, want := s.Snapshot().Free["there"].Mem, int64(161229777); absDiff(got, want) > 4 {
		t.Errorf("host free after the 7 GiB job = %d, want %d", got, want)
	}
}

// A job smaller than the room, charged by the rule before and now: room
// 1.2 GiB. A 4 GiB job is charged 1.74 GiB (a linear share of MemAvailable
// would have charged 0.52 GiB and let it in): it waits.
func TestVMClaimRefusesWhereTheLinearChargeFits(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(fgib(9.2), 0))
	pending(t, s.Submit(newJob("j", "a", 4, 4*gib, 600, onNode("there"))))
	if r := reason(s, "j"); !strings.Contains(r, "there has 1.2 GiB free of its live memory") {
		t.Errorf("reason %q", r)
	}
}

// A burst of 4 GiB jobs, 16 GiB together, more than the VM's free memory
// (F 11.45 GiB), with 3.0 GiB of room: the first is charged 1.74 GiB, the
// second would bring the claim to 3.5 GiB. A linear charge of 0.52 GiB each
// would have placed all three.
func TestVMClaimBurstBeyondFreeMemoryWaits(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(11*gib, 0))
	placed(t, s.Submit(newJob("a", "a", 1, 4*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("b", "a", 1, 4*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("c", "a", 1, 4*gib, 600, onNode("there"))))
}

// An untouched VM serves a job from pages the host has not handed over: all
// of the job is new to the host, as before (U = F).
func TestVMClaimUntouchedVMChargedInFull(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMac(t0, 30*gib, fgib(40), fgib(40), 1*gib, 0))
	placed(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	want := 30*gib - 8*gib - (10*gib + 10*gib/128)
	if got := s.Snapshot().Free["there"].Mem; absDiff(got, want) > 4 {
		t.Errorf("host free = %d, want %d (the job in full)", got, want)
	}
}

// VMCompressed is what the host holds of the VM compressed or swapped out:
// it comes back when a job touches it, so it is new to the host in full,
// beside the share. With 2 GiB of it the 7 GiB job (3.05 GiB without) is
// charged 5.07 GiB and does not fit the 3.2 GiB of room; with 0.1 GiB it
// is charged 3.15 GiB and fits.
func TestVMClaimCompressedPagesStillCharged(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(fgib(11.2), 2*gib))
	pending(t, s.Submit(newJob("j", "a", 4, 7*gib, 600, onNode("there"))))
	s = schedAt(t, clk, "here", origin(t0), devMacNow(fgib(11.2), gib/10))
	placed(t, s.Submit(newJob("j", "a", 4, 7*gib, 600, onNode("there"))))
}

// Without the reading of what the VM touched, a job is charged with all it
// can take from free memory, as before: 10 GiB of the 13.6 GiB free.
func TestVMClaimUnmeasuredFallbackUnchanged(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMac(t0, fgib(11.2), fgib(13.6), fgib(38.7), 0, 0))
	pending(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	s = schedAt(t, clk, "here", origin(t0), devMac(t0, 30*gib, fgib(13.6), fgib(38.7), 0, 0))
	placed(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	if got, want := s.Snapshot().Free["there"].Mem, 30*gib-8*gib-10*gib; got != want {
		t.Errorf("host free = %d, want %d", got, want)
	}
}

func absDiff(a, b int64) int64 {
	if a < b {
		return b - a
	}
	return a - b
}

// Several pending claims together never exceed what the VM never touched
// (U), and the share and the compressed pages are capped by what is left.
func TestVMClaimPendingSumCappedAtUntouched(t *testing.T) {
	sh := vmShare{untouched: 5 * gib, free: 20 * gib, compressed: gib}
	in := liveInputs{ok: true, avail: 100 * gib, reserve: 8 * gib, grow: 6 * gib, guard: guardNone, measured: true, share: sh,
		pendingVM: 60 * gib, pendingVMAsk: 60 * gib}
	o := in.compute()
	if o.guard != guardNone {
		t.Fatalf("guard %q", o.guard)
	}
	// All of grow is claimed, no more, with the hypervisor's share.
	if want := 100*gib - 8*gib - withVMMOverhead(6*gib, true); o.live != want {
		t.Errorf("live = %d, want %d", o.live, want)
	}
	if o.grow != 0 {
		t.Errorf("grow left = %d", o.grow)
	}
	// Jobs of 16 GiB together (below F = 20) claim 16 * 5 / 20 = 4 GiB and the
	// compressed GiB; past F all of the 5 GiB count.
	if got := sh.claim(25*gib, 100*gib); got != 6*gib {
		t.Errorf("claim past F = %d, want 6 GiB", got)
	}
	in.pendingVM, in.pendingVMAsk = 16*gib, 16*gib
	o = in.compute()
	if want := 100*gib - 8*gib - withVMMOverhead(4*gib+gib, true); o.live != want {
		t.Errorf("live = %d, want %d", o.live, want)
	}
	if got := sh.claim(30*gib, 6*gib); got != 6*gib {
		t.Errorf("claim of 30 GiB = %d, want 6 GiB", got)
	}
	// fits is the inverse of claim.
	for _, limit := range []int64{gib / 2, gib, 3 * gib, 5 * gib} {
		x := sh.fits(limit, 6*gib)
		if sh.claim(x, 6*gib) > limit || sh.claim(x+16, 6*gib) <= limit {
			t.Errorf("fits(%d) = %d: claims %d and %d", limit, x, sh.claim(x, 6*gib), sh.claim(x+16, 6*gib))
		}
	}
	if sh.fits(6*gib, 6*gib) != math.MaxInt64 {
		t.Error("a limit at the whole growth bounds nothing")
	}
}
