package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// typical marks a job booked at its family's typical need (a first run
// without --mem, Estimate.Typical).
func typical() jobOpt { return func(j *proto.Job) { j.Estimate.Typical = true } }

// A first run booked at its family's typical need starts only where the
// runtime's free memory (its available memory less the owner's reserve,
// not less what other jobs booked) also holds its calibrated cap floor (twice
// its booking, at least min(4 GiB, capMem/2)): on a packed machine it waits,
// where the same booking from a command's own runs is placed; once the machine
// has room it is placed, and the cap the node then derives (an old node too:
// proto.DefaultMemCap of the alloc and the memory free at the start) is
// generous, not tight to the booking (review of the family figure, B1).
func TestTypicalFirstRunWaitsForItsCapFloorInvariant(t *testing.T) {
	clk := &fakeClock{t0}
	vmAvail := int64(5 * gib) // inside the VM; 2 GiB of it is the VM's own headroom -> 3 GiB free
	mac := func(now time.Time) proto.NodeState {
		n := vmHost(now)
		inside(&n, 40*gib, vmAvail, vmAvail)
		return n
	}
	s := schedAt(t, clk, "here", smallOrigin(t0), mac(t0))
	// Learned from its own runs: the same 2 GiB fits (3 GiB free) and starts.
	if pl := placed(t, s.Submit(newJob("own", "x", 1, 2*gib, 600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("own: %+v", pl)
	}
	s.Release("own", nil)
	// A first run at its family's typical 2 GiB: its cap floor is 4 GiB,
	// and 3 GiB are free: it waits, and says why.
	tk := s.Submit(newJob("first", "y", 1, 2*gib, 600, onNode("there"), typical()))
	pending(t, tk)
	if r := reason(s, "first"); !strings.Contains(r, "memory cap of 4.0 GiB") || !strings.Contains(r, "less its reserve") {
		t.Fatalf("reason %q", r)
	}
	// Room returns: 12 GiB available inside, 10 free.
	vmAvail = 12 * gib
	clk.Advance(2 * time.Second)
	s.UpdateNode(mac(clk.Now()))
	pl := placed(t, tk)
	// The cap the node gives it from its alloc and the memory free at its
	// start (an old node computes the same): up to DefaultMemCap (8 GiB).
	if c := proto.DefaultMemCap(pl.Alloc.Mem, vmAvail); c != 8*gib {
		t.Fatalf("the cap at its start: %d MiB, want 8 GiB", c>>20)
	}
	// What today's rule would give it on the packed machine: a cap near
	// its booking (the memory free there), which this bound avoids.
	if c := proto.DefaultMemCap(pl.Alloc.Mem, 3*gib); c != 3*gib {
		t.Fatalf("the cap on the packed machine would be %d MiB", c>>20)
	}
}

// A first run with --mem is not bound so: its cap's basis is the flag
// (never below it); and a native job on Linux has no cap of its own there
// (kran.slice), so the bound does not apply to it.
func TestCapFloorBoundOnlyWhereTheCapFollowsTheBooking(t *testing.T) {
	clk := &fakeClock{t0}
	mac := func(now time.Time) proto.NodeState {
		n := vmHost(now)
		inside(&n, 40*gib, 7*gib, 7*gib)
		return n
	}
	s := schedAt(t, clk, "here", smallOrigin(t0), mac(t0))
	flagged := newJob("flag", "y", 1, 2*gib, 600, onNode("there"), typical(), withReq(func(r *proto.Requirements) { r.Mem = 3 * gib }))
	placed(t, s.Submit(flagged))
	linux := lenderNoLend(clk.Now())
	linux.Metrics.MemAvailable = 9 * gib // 5 GiB above its 4-GiB reserve
	s2 := schedAt(t, &fakeClock{t0}, "here", smallOrigin(t0), linux)
	placed(t, s2.Submit(newJob("native", "y", 1, 2*gib, 600, onNode("there"), typical())))
}

// lenderNoLend is the Linux peer of lend_test.go without lending.
func lenderNoLend(now time.Time) proto.NodeState {
	n := lender(now)
	n.Lends = nil
	return n
}

// A small typical first-run job (e.g. 504 MiB on a 12 GiB VM with 6.1 GiB
// free, like mini) must NOT be blocked by an oversized 8 GiB static floor:
// its calibrated floor is min(max(2*mem, min(4 GiB, capMem/2)), capMem) = 4 GiB,
// so it starts immediately with 6.1 GiB free and waits only when free memory
// drops below 4 GiB.
func TestSmallTypicalFirstRunStartsOnModerateFreeNode(t *testing.T) {
	clk := &fakeClock{t0}
	mkMini := func(vmAvail int64) proto.NodeState {
		n := vmHost(clk.Now())
		n.Info.MemTotal = 16 * gib
		n.Capacity = proto.Resources{CPUs: 8, Mem: 12 * gib}
		n.Reserve = proto.Resources{CPUs: 2, Mem: 4 * gib}
		n.Info.Runtimes = []proto.Runtime{{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 8, Mem: 12 * gib, Available: true}}
		n.Metrics.MemAvailable = 10 * gib
		inside(&n, 12*gib, vmAvail, vmAvail)
		return n
	}
	// 12 GiB VM headroom = 1 GiB (proto.RuntimeHeadroom(12 GiB) = max(512M, 5%*12G) = 614 MiB).
	// With 6.7 GiB available (~6.1 GiB free after headroom), a 504 MiB typical job starts!
	s := schedAt(t, clk, "here", smallOrigin(t0), mkMini(6700*(gib/1000)))
	pl := placed(t, s.Submit(newJob("small-ok", "y", 1, 504*(1<<20), 120, onNode("there"), typical())))
	if pl.Node != "there" {
		t.Fatalf("small typical job placed on %s, want there", pl.Node)
	}
	s.Release("small-ok", nil)

	// When free drops to ~3 GiB (< 4 GiB floor), it still waits for its cap floor.
	clk.Advance(2 * time.Second)
	s.UpdateNode(mkMini(3600 * (gib / 1000)))
	tk := s.Submit(newJob("small-wait", "y", 1, 504*(1<<20), 120, onNode("there"), typical()))
	pending(t, tk)
	if r := reason(s, "small-wait"); !strings.Contains(r, "memory cap of 4.0 GiB") {
		t.Fatalf("reason = %q, want 4.0 GiB cap floor", r)
	}
}
