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

// A burst of 4 GiB jobs, 12 GiB together, more than the VM's free memory
// F = 11.45 GiB, with 3.0 GiB of room: the first is charged 1.74 GiB, the
// second would bring the claim to 3.5 GiB. A linear charge of 0.52 GiB each
// would have placed all three.
func TestVMClaimBurstBeyondFreeMemoryWaits(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(11*gib, 0))
	placed(t, s.Submit(newJob("a", "a", 1, 4*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("b", "a", 1, 4*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("c", "a", 1, 4*gib, 600, onNode("there"))))
}

// With room for it a, b and c are all placed, 12 GiB together, past F: all
// of U and the compressed 0.5 GiB are claimed, exactly, not a byte more:
// 4.95 + 0.5 = 5.45 GiB (5315022029 + 536870912 = 5851892941 bytes) and the
// hypervisor's share for them.
func TestVMClaimBurstPastFreeMemoryClaimsAllOfUntouched(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), devMacNow(14*gib, gib/2))
	for _, id := range []string{"a", "b", "c"} {
		placed(t, s.Submit(newJob(id, "a", 1, 4*gib, 600, onNode("there"))))
	}
	want := 14*gib - 8*gib - (5851892941 + 5851892941/128 + 1)
	if got := s.Snapshot().Free["there"].Mem; absDiff(got, want) > 4 {
		t.Errorf("host free = %d, want %d: the burst claimed %.4f GiB", got, want, float64(14*gib-8*gib-got)/float64(gib))
	}
}

// Jobs are charged one after another, each the difference of the sum's
// charge, so the compressed pages are charged once for the VM: two 4 GiB
// jobs cost what one 8 GiB job does when 1 GiB is compressed.
func TestVMClaimIncrementalChargeChargesCompressedOnce(t *testing.T) {
	clk := &fakeClock{t0}
	two := schedAt(t, clk, "here", origin(t0), devMacNow(30*gib, gib))
	placed(t, two.Submit(newJob("a", "a", 1, 4*gib, 600, onNode("there"))))
	placed(t, two.Submit(newJob("b", "a", 1, 4*gib, 600, onNode("there"))))
	one := schedAt(t, clk, "here", origin(t0), devMacNow(30*gib, gib))
	placed(t, one.Submit(newJob("a", "a", 1, 8*gib, 600, onNode("there"))))
	f2, f1 := two.Snapshot().Free["there"].Mem, one.Snapshot().Free["there"].Mem
	if absDiff(f1, f2) > 4 {
		t.Errorf("host free after two 4 GiB jobs = %d, after one 8 GiB job = %d", f2, f1)
	}
	// 8 GiB: part ceil(8 * 4.95 / 11.45) = 3.4585 GiB and 1 GiB compressed.
	if want := 30*gib - 8*gib - (3713552510 + gib + (3713552510+gib)/128 + 1); absDiff(f1, want) > 4 {
		t.Errorf("host free = %d, want %d", f1, want)
	}
}

// After a restart the VM has touched little: U 19.15 GiB, F 38.35 GiB (the
// VM of 43 GiB touched 26 GiB, MemFree 40.5 GiB), reserve 8 GiB, so 4 GiB of
// slack and 8 GiB of room. Plain uniform charges 10 GiB 5.0 GiB, 15 GiB 7.5
// GiB, and the worst case, never-touched pages first, would take the whole
// 10 GiB and 15 GiB. The charge is the larger of the uniform one and the
// old rule less the 4 GiB: 10 GiB is charged 6.0 GiB, 15 GiB 11.0 GiB,
// which does not fit although plain uniform (7.55 GiB with the share) would
// have placed it. The largest job is 11.94 GiB (plain uniform: 15.9).
func TestVMClaimRestartedVMCapsTheOvershootAtHalfTheReserve(t *testing.T) {
	clk := &fakeClock{t0}
	restarted := func() proto.NodeState { return devMac(t0, 16*gib, fgib(40.5), fgib(40.5), 26*gib, 0) }
	s := schedAt(t, clk, "here", origin(t0), restarted())
	if room := s.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer].Mem; room < fgib(11.93) || room > fgib(11.94) {
		t.Errorf("the largest job = %.4f GiB, want 11.938", float64(room)/float64(gib))
	}
	pending(t, s.Submit(newJob("fifteen", "a", 1, 15*gib, 600, onNode("there"))))
	placed(t, s.Submit(newJob("ten", "a", 1, 10*gib, 600, onNode("there"))))
	// 6442450944 bytes (6.0 GiB) and the share, from 8 GiB.
	if got, want := s.Snapshot().Free["there"].Mem, int64(2097152000); absDiff(got, want) > 4 {
		t.Errorf("host free after the 10 GiB job = %d, want %d", got, want)
	}
}

// The Dev-Mac's own numbers are not changed by the cap: the old rule less 4
// GiB is 0.95 GiB, far below the uniform charge. The largest job that fits
// is still 7.34 GiB.
func TestVMClaimDevMacLargestJobUnchangedByTheCap(t *testing.T) {
	sh := vmShare{untouched: 5315022029, free: 12294343885, compressed: 0, slack: 4 * gib}
	if got, want := sh.charge(10*gib), int64(4641940637); got != want {
		t.Errorf("charge of 10 GiB = %d, want %d", got, want)
	}
	// 3.2 GiB of room less the hypervisor's share (one part in 129).
	limit := fgib(3.2) - (fgib(3.2)+128)/129
	if m := sh.fits(limit, 0); m < fgib(7.34) || m > fgib(7.35) {
		t.Errorf("largest job = %.4f GiB, want 7.344", float64(m)/float64(gib))
	}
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

// A near-fresh VM has more never-touched memory than it can serve a job:
// U 29 GiB beside F 26.85 GiB (U is cut to MemFree, not to F). A burst of
// 30 GiB is charged all of U and the compressed pages, as on main.
func TestVMClaimNearFreshVMChargesAllOfUntouched(t *testing.T) {
	sh := vmShare{untouched: 29 * gib, free: fgib(26.85), compressed: gib / 2, slack: 4 * gib}
	if got, want := sh.charge(30*gib), 29*gib+gib/2; got != want {
		t.Errorf("charge of 30 GiB = %d, want U + c = %d", got, want)
	}
	// Up to F the slope is U / F: a little above 1, so a job is charged in full.
	if got, want := sh.charge(10*gib), 10*gib; got != want {
		t.Errorf("charge of 10 GiB = %d, want %d", got, want)
	}
}

// Several pending claims together never exceed what the VM never touched
// plus the compressed pages, and past F claim all of it.
func TestVMClaimPendingSumCappedAtUntouched(t *testing.T) {
	sh := vmShare{untouched: 5 * gib, free: 20 * gib, compressed: gib, slack: 4 * gib}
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
	if o.grow != 0 || o.claimed != 60*gib {
		t.Errorf("grow left = %d, claimed = %d", o.grow, o.claimed)
	}
	// Jobs of 16 GiB together (below F) claim 16 * 5 / 20 = 4 GiB and the
	// compressed GiB.
	in.pendingVM, in.pendingVMAsk = 16*gib, 16*gib
	o = in.compute()
	if want := 100*gib - 8*gib - withVMMOverhead(4*gib+gib, true); o.live != want {
		t.Errorf("live = %d, want %d", o.live, want)
	}
	if got := sh.charge(25 * gib); got != 6*gib {
		t.Errorf("charge past F = %d, want 6 GiB", got)
	}
}

// fits is the exact inverse of next for the job that comes after claimed
// bytes of others, whatever the slack and the compressed pages.
func TestVMClaimFitsIsTheInverseOfNext(t *testing.T) {
	for _, sh := range []vmShare{
		{untouched: 5 * gib, free: 20 * gib, compressed: gib, slack: 4 * gib},
		{untouched: 19 * gib, free: 38 * gib, slack: 4 * gib},
		{untouched: 5 * gib, free: 20 * gib, compressed: 0, slack: 0},
		{untouched: 29 * gib, free: fgib(26.85), compressed: gib / 2, slack: gib},
		{untouched: 0, free: 10 * gib, compressed: gib, slack: gib},
	} {
		for _, claimed := range []int64{0, gib, 3 * gib, 9 * gib, 25 * gib} {
			for _, limit := range []int64{0, gib / 2, gib, 3 * gib, 5 * gib, 20 * gib} {
				m := sh.fits(limit, claimed)
				if m == math.MaxInt64 {
					if sh.next(claimed, 1000*gib) > limit {
						t.Errorf("%+v claimed %d limit %d: unbounded but next(1000 GiB) = %d", sh, claimed, limit, sh.next(claimed, 1000*gib))
					}
					continue
				}
				if sh.next(claimed, m) > limit || sh.next(claimed, m+1) <= limit {
					t.Errorf("%+v claimed %d limit %d: fits = %d, next = %d and %d", sh, claimed, limit, m, sh.next(claimed, m), sh.next(claimed, m+1))
				}
			}
		}
	}
}
