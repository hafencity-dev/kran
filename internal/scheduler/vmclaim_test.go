package scheduler

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job in a VM is charged to the host only with its share of the VM's
// never-touched pages (SPEC §6.3). Measured on 2026-11-24 on the Dev-Mac (a
// Mac Studio with 96 GiB, its Colima VZ VM 43 GiB): after about two hours
// the VM had touched 40.2 GiB, inside it MemFree was 13.6 GiB, Cached 23 GiB
// and MemAvailable 38.7 GiB; the host had 11.2 GiB available, 3.2 GiB above
// its 8 GiB reserve. Most of the VM's free and cached memory is resident on
// the host already, so a job that reuses it costs the host nothing new; the
// rule before charged a 10 GiB job with all 4.95 GiB of free memory the VM
// never touched and nothing fitted.

// devMac is the Dev-Mac with the host's available memory hostAvail, and the
// VM's reading: memFree and memAvail inside, touched and compressed on the
// host (touched 0: not read).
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

// newToHost is the rule in floats: what a job of mem takes of the host's
// live memory, with the hypervisor's share (one part in 128).
func newToHost(mem, untouched, avail, compressed float64) int64 {
	c := math.Min(mem, math.Ceil(mem*untouched/avail)+compressed)
	return int64(c + math.Ceil(c/128))
}

// The Dev-Mac numbers: a 10 GiB job fits in the 3.2 GiB above the reserve
// (it is charged 10 * U / A, U = 43 - 40.2 + 2.15 (the VM's headroom), A =
// 38.7), and did not before.
func TestVMClaimDevMacJobFits(t *testing.T) {
	clk := &fakeClock{t0}
	n := devMac(t0, fgib(11.2), fgib(13.6), fgib(38.7), fgib(40.2), 0)
	s := schedAt(t, clk, "here", origin(t0), n)
	pl := placed(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	if pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("placed %+v", pl)
	}
	u := float64(43*gib-fgib(40.2)) + float64(max(512*mib, 43*gib/20))
	charge := newToHost(float64(10*gib), u, float64(fgib(38.7)), 0)
	if charge > fgib(3.2) || charge < gib {
		t.Fatalf("the test's own charge is %d", charge)
	}
	want := fgib(11.2) - 8*gib - charge
	if got := s.Snapshot().Free["there"].Mem; absDiff(got, want) > 4 {
		t.Errorf("host free after the job = %d, want %d", got, want)
	}
}

func absDiff(a, b int64) int64 {
	if a < b {
		return b - a
	}
	return a - b
}

// An untouched VM serves a job from pages the host has not handed over: all
// of the job is new to the host, as before (U = A).
func TestVMClaimUntouchedVMChargedInFull(t *testing.T) {
	clk := &fakeClock{t0}
	n := devMac(t0, 30*gib, fgib(40), fgib(40), 1*gib, 0)
	s := schedAt(t, clk, "here", origin(t0), n)
	placed(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	want := 30*gib - 8*gib - (10*gib + 10*gib/128)
	if got := s.Snapshot().Free["there"].Mem; absDiff(got, want) > 4 {
		t.Errorf("host free = %d, want %d (the job in full)", got, want)
	}
	// And so it does not fit where the host has only 3.2 GiB above its reserve.
	s = schedAt(t, clk, "here", origin(t0), devMac(t0, fgib(11.2), fgib(40), fgib(40), 1*gib, 0))
	pending(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
}

// Jobs placed one after another claim their shares together: the third 10
// GiB job no longer fits in the 3.2 GiB (each 1.29 GiB).
func TestVMClaimPlacedJobsClaimTogether(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMac(t0, fgib(11.2), fgib(13.6), fgib(38.7), fgib(40.2), 0))
	placed(t, s.Submit(newJob("a", "a", 2, 10*gib, 600, onNode("there"))))
	placed(t, s.Submit(newJob("b", "a", 2, 10*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("c", "a", 2, 10*gib, 600, onNode("there"))))
	if r := reason(s, "c"); !strings.Contains(r, "Linux VM would take") {
		t.Errorf("reason %q", r)
	}
}

// What the host holds compressed of the VM is new to the host in full,
// beside the share: 2 GiB compressed leave no room for the 10 GiB job.
func TestVMClaimCompressedPagesStillCharged(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMac(t0, fgib(11.2), fgib(13.6), fgib(38.7), fgib(40.2), 2*gib))
	pending(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	s = schedAt(t, clk, "here", origin(t0), devMac(t0, fgib(11.2), fgib(13.6), fgib(38.7), fgib(40.2), gib))
	placed(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
	u := float64(43*gib-fgib(40.2)) + float64(43*gib/20)
	want := fgib(11.2) - 8*gib - newToHost(float64(10*gib), u, float64(fgib(38.7)), float64(gib))
	if got := s.Snapshot().Free["there"].Mem; absDiff(got, want) > 4 {
		t.Errorf("host free = %d, want %d", got, want)
	}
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

// Several pending claims together never exceed what the VM never touched
// (U), and the share and the compressed pages are capped by what is left.
func TestVMClaimPendingSumCappedAtUntouched(t *testing.T) {
	sh := vmShare{untouched: 5 * gib, avail: 20 * gib, compressed: gib}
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
	// Two jobs of 8 GiB claim 2 * 8 * 5 / 20 = 4 GiB, not 6.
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
