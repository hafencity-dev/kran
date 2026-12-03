package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// accept.hold.class_at_once (SPEC §6.12). On devmac the land gate ran one
// job at a time for 99.9 % of the 86.6 hours it ran in the week to
// 2026-12-03 (two at once for 4.7 minutes), while the room kept from loans
// for one more side of it (as much as walls book, at most half the hold)
// left nothing to lend beside walls: ten jobs that may be started again
// waited 2 to 22 minutes. With class_at_once = 1 all the held room a
// running class job leaves is lent; a second class job ends loans at once,
// as the first does.

func oneAtOnceHold() *proto.AcceptHold {
	h := lendingHold()
	h.Lend.ClassAtOnce = 1
	return h
}

// TestHoldClassAtOnceLendsAllARunningClassJobLeaves: the node lends the
// whole held room the running class job leaves, never more; a job of the
// class still gets its room at once by ending the loan.
func TestHoldClassAtOnceLendsAllARunningClassJobLeaves(t *testing.T) {
	s, clk := lendingNode(t, oneAtOnceHold())
	clk.Advance(4 * time.Minute)
	// The walls side: 2 CPUs, 2 GiB. 12 − 2 = 10 CPUs of the held room
	// left, none of it kept for a second side.
	if _, err := s.Admit(newJob("walls", "z", 2, 2*gib, 3600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	// 9 CPUs: refused by the default rule (8 lend there), lent here.
	pl, err := s.Admit(loanJob("w0", 9, 300), proto.RuntimeContainer)
	if err != nil || !pl.HoldLoan {
		t.Fatalf("w0: %+v %v, want a loan of the room the class job leaves", pl, err)
	}
	// 1 CPU is left of the held room, 5 CPUs beside it (16 − 2 − 9, less
	// the 1 still held, × 1.25): a job of 6 fits neither, and a loan never
	// takes more than the held room leaves.
	ae := admitErr(t, s, loanJob("w1", 6, 300))
	if ae.Code != "busy" || !strings.Contains(ae.Reason, "(a loan never takes more than the held room: what is left of it)") ||
		strings.Contains(ae.Reason, "one more job of the class") {
		t.Fatalf("w1: %+v, want refused at what is left of the held room, nothing kept for a second side", ae)
	}
	// A job estimated past lend_max_run never borrows, beside the class too.
	if ae := admitErr(t, s, loanJob("long", 6, 2*proto.DefaultHoldLendMaxRun)); ae.Code != "busy" || !strings.Contains(ae.Reason, "not one it lends that room to") {
		t.Fatalf("long: %+v", ae)
	}
	// A job that may not be started again is never lent the room.
	if ae := admitErr(t, s, newJob("plain", "q", 6, gib, 300)); ae.Code != "busy" {
		t.Fatalf("plain: %+v", ae)
	}
	// A second class job needs the loan's room: admitted in the same call,
	// the loan ends.
	if _, err := s.Admit(newJob("docs", "z", 8, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("second class job waits: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "w0" {
		t.Fatalf("evictions %+v, want w0", ev)
	}
}

// TestHoldClassAtOnceDefaultKeepsASide: unset (0) and 2 keep the room for
// one more side, as before, and the refusal names what is kept and the
// setting that lends it.
func TestHoldClassAtOnceDefaultKeepsASide(t *testing.T) {
	for _, n := range []int{0, 2} {
		h := lendingHold()
		h.Lend.ClassAtOnce = n
		s, clk := lendingNode(t, h)
		clk.Advance(4 * time.Minute)
		if _, err := s.Admit(newJob("walls", "z", 2, 2*gib, 3600, classJob()), proto.RuntimeContainer); err != nil {
			t.Fatal(err)
		}
		ae := admitErr(t, s, loanJob("w0", 9, 300))
		if !strings.Contains(ae.Reason, "after what one more job of the class would take: 2 CPUs, 2.0 GiB kept; accept.hold.class_at_once = 1 lends it)") {
			t.Fatalf("class_at_once %d: %q", n, ae.Reason)
		}
	}
}

// TestHoldClassAtOnceOriginPlacesBesideTheClass: an origin reads the
// setting in the node's accept rule and places a loan up to what the
// running class job leaves; the next waits; a class job is still placed at
// once.
func TestHoldClassAtOnceOriginPlacesBesideTheClass(t *testing.T) {
	s, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.AcceptRule.Hold.Lend.ClassAtOnce = 1 })
	placed(t, s.Submit(newJob("walls", "z", 2, 2*gib, 3600, remoteOnly(), classJob())))
	pl := placed(t, s.Submit(newJob("big", "y", 9, gib, 300, remoteOnly(), rerun())))
	if pl.Node != "devmac" || !pl.HoldLoan {
		t.Fatalf("big: %+v, want a loan of the room the class job leaves", pl)
	}
	// 1 CPU of the held room is left, 5 beside it: 6 waits.
	pending(t, s.Submit(newJob("b", "y", 6, gib, 300, remoteOnly(), rerun())))
	if ci := placed(t, s.Submit(newJob("ci", "z", 8, 4*gib, 600, remoteOnly(), classJob()))); ci.Node != "devmac" || ci.HoldLoan {
		t.Fatalf("class job: %+v", ci)
	}
	// A job that may not be started again is never lent the room, beside
	// the class too.
	s2, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.AcceptRule.Hold.Lend.ClassAtOnce = 1 })
	placed(t, s2.Submit(newJob("walls", "z", 2, 2*gib, 3600, remoteOnly(), classJob())))
	pending(t, s2.Submit(newJob("plain", "q", 6, gib, 300, remoteOnly())))
}

// TestHoldClassAtOnceSnapshotSaysWhatIsLent: beside a running class job the
// node says what a new loan may still take and what it keeps for one more
// (kran status shows it); nothing while no class job runs.
func TestHoldClassAtOnceSnapshotSaysWhatIsLent(t *testing.T) {
	for _, tc := range []struct {
		n          int
		room, kept proto.Resources
		said       int
	}{
		{1, proto.Resources{CPUs: 10, Mem: 8 * gib}, proto.Resources{}, 1},
		{0, proto.Resources{CPUs: 8, Mem: 6 * gib}, proto.Resources{CPUs: 2, Mem: 2 * gib}, 2},
	} {
		h := lendingHold()
		h.Lend.ClassAtOnce = tc.n
		s, clk := lendingNode(t, h)
		clk.Advance(4 * time.Minute)
		if b := s.Snapshot().HoldLoans; b == nil || b.Beside != nil {
			t.Fatalf("class_at_once %d, no class job: %+v", tc.n, b)
		}
		if _, err := s.Admit(newJob("walls", "z", 2, 2*gib, 3600, classJob()), proto.RuntimeContainer); err != nil {
			t.Fatal(err)
		}
		b := s.Snapshot().HoldLoans.Beside
		if b == nil || b.Room != tc.room || b.Kept != tc.kept || b.ClassAtOnce != tc.said {
			t.Fatalf("class_at_once %d: %+v", tc.n, b)
		}
		// A loan (6 CPUs fit only on the held room: 5 beside it) takes
		// from what a new one may take.
		pl, err := s.Admit(loanJob("w", 6, 300), proto.RuntimeContainer)
		if err != nil || !pl.HoldLoan {
			t.Fatalf("class_at_once %d: %+v %v, want a loan", tc.n, pl, err)
		}
		if b := s.Snapshot().HoldLoans.Beside; b.Room.CPUs != tc.room.CPUs-6 {
			t.Fatalf("class_at_once %d, after a loan of 6: %+v", tc.n, b)
		}
	}
}
