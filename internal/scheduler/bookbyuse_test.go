package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// R4 (SPEC §6.3): on a machine that lends memory every job that is not
// firm and not of the hold class is booked by what it shows after its
// warm-up, with or without a learned need; only a job that may be started
// again is placed on lent memory; the machine's measured memory and its
// reserve stay the bound. The fixtures are lend_test.go's: "there" has 60
// GiB kran may book, 56 GiB available, a 4-GiB reserve and an ask limit of
// 75 GiB; "a" asks 12 CPUs and 48 GiB.

// A wrapped script (no learned need, booked at its flag) shrinks to what
// it shows once warmed up, grows back at the next reading that shows more,
// never below its own peak in the run, and counts its ask again when its
// readings stop.
func TestBookByUseShrinksAndGrowsBack(t *testing.T) {
	use := proto.Resources{CPUs: 1, Mem: 2 * gib}
	e := lendSetupUse(t, nil, use, learned(0))
	if b := e.booked(); b != askA {
		t.Fatalf("in its warm-up a job without a learned need books %+v, want its ask", b)
	}
	e.step(lendWarmup, use)
	if b := e.booked(); b.Mem != 3*gib {
		t.Fatalf("after its warm-up, using 2 GiB: booked %s, want 3 GiB (× 1.5)", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 10 * gib})
	if b := e.booked(); b.Mem != 15*gib {
		t.Fatalf("the next reading shows 10 GiB: booked %s, want 15 GiB", fmtBytes(b.Mem))
	}
	e.step(time.Minute, use)
	if b := e.booked(); b.Mem != 15*gib {
		t.Fatalf("back at 2 GiB: booked %s, want its run's peak booking, 15 GiB", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 40 * gib})
	if b := e.booked(); b.Mem != askA.Mem {
		t.Fatalf("at 40 GiB: booked %s, want at most its ask", fmtBytes(b.Mem))
	}
	e.clk.Advance(lendStale + time.Second)
	e.s.UpdateNode(e.node(e.clk.Now()))
	if b := e.booked(); b != askA {
		t.Fatalf("without a fresh reading: booked %+v, want its ask", b)
	}
}

// The machine's real memory stays the bound (SPEC §6.3): a restartable job
// that fits every booking still waits while the measured available memory,
// less the reserve and less what placed jobs have not used yet, cannot
// hold it, and starts when the reading allows it.
func TestBookByUseReserveIsNeverCrossedInvariant(t *testing.T) {
	avail := int64(56 * gib)
	e := lendSetup(t, func(n *proto.NodeState) { n.Metrics.MemAvailable = avail }, learned(0))
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 6*gib {
		t.Fatalf("a books %+v", b)
	}
	// Bookings leave 54 GiB; the machine's own programs take memory: 12
	// GiB available, less the 4-GiB reserve and a's 2 unused: 6 GiB.
	avail = 12 * gib
	e.step(2*time.Second, useA)
	tb := e.s.Submit(newJob("b", "y", 1, 7*gib, 600, onNode("there"), rerunnable()))
	pending(t, tb)
	if r := reason(e.s, "b"); !strings.Contains(r, "of its live memory") || !strings.Contains(r, "reserve") {
		t.Fatalf("reason %q", r)
	}
	// 6 GiB fit the live memory only because a lends (at its ask a may
	// still take 44 GiB of it): a job that may not be started again waits
	// (review A, B1); one that may is placed as a borrower, first in the
	// kill order.
	pending(t, e.s.Submit(newJob("d", "y", 1, 6*gib, 600, onNode("there"))))
	if r := reason(e.s, "d"); !strings.Contains(r, "that room is lent") || !strings.Contains(r, "rerun-evicted") {
		t.Fatalf("reason %q", r)
	}
	if pl := placed(t, e.s.Submit(newJob("c", "y", 1, 6*gib, 600, onNode("there"), rerunnable()))); !pl.Borrows {
		t.Fatalf("c sits on lent live memory, yet is no borrower: %+v", pl)
	}
	avail = 40 * gib
	e.step(2*time.Second, useA)
	placed(t, tb)
}

// Review A, B1: lending shrinks the live bound too, not only the asks
// against what kran may book. On a machine whose own programs use more
// than its reserve the live bound decides; a job that fits it only because
// another job lends is a borrower: one that may not be started again
// waits there exactly as without memory lending, and one that may is
// placed marked as a borrower. a asks 48 GiB and uses 4; 62 GiB are
// available while it is placed, 30 GiB afterwards; c asks 12 GiB.
func TestNoLenderSitsOnLentLiveMemoryInvariant(t *testing.T) {
	for _, mem := range []bool{false, true} {
		for _, rerun := range []bool{false, true} {
			avail := int64(62 * gib)
			e := lendSetup(t, func(n *proto.NodeState) {
				n.Metrics.MemAvailable = avail
				if !mem {
					n.Lends = []string{proto.LendCPUs}
				}
			}, learned(0))
			avail = 30 * gib
			e.step(lendWarmup, useA)
			opts := []jobOpt{onNode("there")}
			if rerun {
				opts = append(opts, rerunnable())
			}
			tk := e.s.Submit(newJob("c", "y", 1, 12*gib, 600, opts...))
			pl, ok := isPlaced(tk)
			if want := mem && rerun; ok != want || (ok && !pl.Borrows) {
				t.Fatalf("memory lent %v, restartable %v: placed %v (%+v), want placed %v and then as a borrower; reason %q",
					mem, rerun, ok, pl, want, reason(e.s, "c"))
			}
		}
	}
}

// Review A, B2: on a machine that holds room for a class and lends memory,
// no job borrows, so the class gets its held room back exactly as without
// memory lending: a (outside the class) asks 48 GiB of 60; ci1 (class, 8
// GiB) fills the 8-GiB hold; b (outside, restartable, 12 GiB) waits; ci1
// ends; ci2 (class, 8 GiB) starts.
func TestHoldClassGetsItsRoomAsWithoutLendingInvariant(t *testing.T) {
	for _, mem := range []bool{false, true} {
		e := lendSetup(t, func(n *proto.NodeState) {
			*n = holdOn(*n, 1, 8*gib)
			n.Metrics.MemAvailable = 62 * gib
			if !mem {
				n.Lends = []string{proto.LendCPUs}
			}
		}, learned(0))
		placed(t, e.s.Submit(newJob("ci1", "y", 1, 8*gib, 600, onNode("there"), classJob())))
		e.step(lendWarmup, useA)
		pending(t, e.s.Submit(newJob("b", "z", 1, 12*gib, 600, onNode("there"), rerunnable())))
		e.s.Release("ci1", nil)
		if _, ok := isPlaced(e.s.Submit(newJob("ci2", "y", 1, 8*gib, 600, onNode("there"), classJob()))); !ok {
			t.Fatalf("memory lent %v: ci2 (class, within its hold) waits: %q", mem, reason(e.s, "ci2"))
		}
	}
}

// Review A, N1 and B2: who may be placed on lent memory. A native job on
// macOS never (macOS has no kill order to put it first in), a container
// job in a Mac's Linux VM may; no job on a machine that holds room for a
// class; never one that may not be started again.
func TestWhoMayBorrow(t *testing.T) {
	mac := lender(t0)
	mac.Info.OS = "darwin"
	held := holdOn(lender(t0), 1, 8*gib)
	for _, tc := range []struct {
		name      string
		st        proto.NodeState
		rt        proto.RuntimeKind
		mayBorrow bool
		want      bool
	}{
		{"Linux native, restartable", lender(t0), proto.RuntimeNative, true, true},
		{"Linux native, not restartable", lender(t0), proto.RuntimeNative, false, false},
		{"macOS native, restartable", mac, proto.RuntimeNative, true, false},
		{"Mac's Linux VM, restartable", mac, proto.RuntimeContainer, true, true},
		{"a machine that holds room, restartable", held, proto.RuntimeNative, true, false},
	} {
		if got := mayBorrowOn(tc.st, tc.mayBorrow, false, noMemLendOn(tc.st, tc.rt)); got != tc.want {
			t.Errorf("%s: may borrow %v, want %v", tc.name, got, tc.want)
		}
	}
}
