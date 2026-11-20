package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Held room lent to jobs that may be started again (SPEC §6.12,
// holdloan.go). devmac's Linux VM has 16 CPUs; it holds 12 CPUs and 10 GiB
// for class=ci and lends them to jobs estimated to end within 10 minutes,
// 3 minutes after the class's last job there.

func lendingHold() *proto.AcceptHold {
	return &proto.AcceptHold{CPUs: 12, Mem: 10 * gib, For: []string{"class=ci"},
		Lend: &proto.HoldLend{MaxRun: proto.DefaultHoldLendMaxRun, Quiet: proto.DefaultHoldLendQuiet}}
}

// lendingNode is devmac's own scheduler (the node side: admission).
func lendingNode(t *testing.T, h *proto.AcceptHold) (*sched, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t: t0}
	dm := self(devmac(t0))
	dm.AcceptRule = &proto.AcceptRule{Hold: h}
	dm.KnowsHoldLoans = true
	s := New(Options{Origin: "devmac", Now: clk.Now, Logf: t.Logf}).(*sched)
	s.UpdateNode(dm)
	return s, clk
}

// loanJob is a guest its origin placed on loan: it may be started again.
func loanJob(id string, cpus float64, dur float64, opts ...jobOpt) *proto.Job {
	j := newJob(id, "x"+id, cpus, gib, dur, withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true }))
	for _, o := range opts {
		o(j)
	}
	return j
}

func admitErr(t *testing.T, s *sched, j *proto.Job) *AdmitError {
	t.Helper()
	_, err := s.Admit(j, proto.RuntimeContainer)
	var ae *AdmitError
	if !errors.As(err, &ae) {
		t.Fatalf("%s: admitted, want refused", j.Spec.ID)
	}
	return ae
}

// TestHoldLoanClassGetsItsRoomAtOnce: two loans fill the held room; an
// ordinary job still fits beside the hold as before (the loans count
// inside it); a job of the class is admitted in the same call, and only
// the loan it needs ends, the newest first, once.
func TestHoldLoanClassGetsItsRoomAtOnce(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute) // past the quiet time after the start
	// 6 CPUs never fit beside the 12 held: (16 − 12) × 1.25 = 5.
	pl, err := s.Admit(loanJob("l1", 6, 300), proto.RuntimeContainer)
	if err != nil || !pl.HoldLoan || !pl.Borrows {
		t.Fatalf("l1: %+v %v, want a loan, first in the kill order", pl, err)
	}
	clk.Advance(time.Minute)
	if pl, err := s.Admit(loanJob("l2", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("l2: %+v %v", pl, err)
	}
	if ae := admitErr(t, s, loanJob("l3", 6, 300)); ae.Code != "busy" {
		t.Fatalf("l3: %+v (4 CPUs left)", ae)
	}
	// The room outside the hold is what it was: 4 CPUs (× 1.25).
	if pl, err := s.Admit(newJob("o", "y", 1, gib, 600), proto.RuntimeContainer); err != nil || pl.HoldLoan {
		t.Fatalf("an ordinary job beside the hold: %+v %v", pl, err)
	}
	snap := s.Snapshot()
	if h := snap.HoldLoans; h == nil || !h.Open || len(h.Jobs) != 2 {
		t.Fatalf("hold loans %+v", snap.HoldLoans)
	}
	// The class needs 8 CPUs; 3 are free: ending l2 (newest) gives 9.
	pl, err = s.Admit(newJob("ci", "z", 8, 4*gib, 600, classJob()), proto.RuntimeContainer)
	if err != nil || pl.HoldLoan {
		t.Fatalf("the class's job: %+v %v, want it admitted at once", pl, err)
	}
	ev := s.EndHoldLoans()
	if len(ev) != 1 || ev[0].Job != "l2" || !strings.Contains(ev[0].Why, "ended it to give the room it holds for jobs with class=ci to one of them") {
		t.Fatalf("evictions %+v, want l2 only", ev)
	}
	if again := s.EndHoldLoans(); len(again) != 0 {
		t.Fatalf("told twice: %+v", again)
	}
	h := s.Snapshot().HoldLoans
	if h == nil || h.Open || !strings.Contains(h.Why, "a job of the class runs here") {
		t.Fatalf("hold loans while the class runs: %+v", h)
	}
	ending := 0
	for _, l := range h.Jobs {
		if !l.Ending.IsZero() {
			ending++
		}
	}
	if len(h.Jobs) != 2 || ending != 1 {
		t.Fatalf("loans %+v, want l1 running and l2 ending", h.Jobs)
	}
	// A second job of the class needs l1 too.
	if _, err := s.Admit(newJob("ci2", "z", 4, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the second job of the class: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l1" {
		t.Fatalf("evictions %+v, want l1", ev)
	}
}

// TestHoldLoanQuietTimeAndRunBound: no loan in the quiet time after the
// start or after the class's last job, nor while a job of the class runs,
// nor for a job estimated beyond the bound; the refusal says why.
func TestHoldLoanQuietTimeAndRunBound(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(time.Minute)
	if ae := admitErr(t, s, loanJob("early", 6, 300)); !strings.Contains(ae.Reason, "lends again at 12:03:00Z") {
		t.Fatalf("in the quiet time: %q", ae.Reason)
	}
	clk.Advance(2 * time.Minute)
	if ae := admitErr(t, s, loanJob("long", 6, 601)); !strings.Contains(ae.Reason, "not one it lends that room to") {
		t.Fatalf("beyond the run bound: %q", ae.Reason)
	}
	if _, err := s.Admit(newJob("ci", "z", 2, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	if ae := admitErr(t, s, loanJob("during", 6, 300)); !strings.Contains(ae.Reason, "a job of the class runs here") {
		t.Fatalf("while the class runs: %q", ae.Reason)
	}
	s.Release("ci", nil)
	clk.Advance(2 * time.Minute)
	if ae := admitErr(t, s, loanJob("after", 6, 300)); !strings.Contains(ae.Reason, "lends again at") {
		t.Fatalf("2 min after the class: %q", ae.Reason)
	}
	clk.Advance(time.Minute)
	if pl, err := s.Admit(loanJob("later", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("3 min after the class: %+v %v", pl, err)
	}
}

// TestHoldLoanNotAfterTwoHoldEvictions: a job ended twice for the class is
// never lent held room again, by the node nor by an origin.
func TestHoldLoanNotAfterTwoHoldEvictions(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	twice := withReq(func(r *proto.Requirements) { r.HoldEvicted = proto.MaxHoldEvictions })
	if ae := admitErr(t, s, loanJob("twice", 6, 300, twice)); ae.Code != "busy" {
		t.Fatalf("%+v", ae)
	}
	if pl, err := s.Admit(loanJob("once", 6, 300, withReq(func(r *proto.Requirements) { r.HoldEvicted = 1 })), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("once ended: %+v %v", pl, err)
	}

	o, _ := lendingOrigin(t, true)
	tk := o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice))
	pending(t, tk)
	if r := reason(o, "w"); !strings.Contains(r, "this job was ended there 2 times for the class") {
		t.Fatalf("reason %q", r)
	}
}

func rerun() jobOpt { return withReq(func(r *proto.Requirements) { r.RerunEvicted = true }) }

// lendingOrigin is gx10's scheduler with devmac as a peer that holds and,
// where open, lends its hold now.
func lendingOrigin(t *testing.T, open bool, mod ...func(*proto.NodeState)) (*sched, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Hold: lendingHold()}
	dm.KnowsHoldLoans = true
	dm.HoldLoans = &proto.HoldLoans{Open: open}
	for _, m := range mod {
		m(&dm)
	}
	return newTestSched(t, clk, self(gx10(t0)), dm), clk
}

// TestHoldLoanClassSeesItsHoldFree: an origin places a job that may be
// started again on devmac's held room (on loan); a job of the class is
// then placed there at once, as if the loan were not there, and an
// ordinary job sees the room beside the hold as before.
func TestHoldLoanClassSeesItsHoldFree(t *testing.T) {
	s, _ := lendingOrigin(t, true)
	pl := placed(t, s.Submit(newJob("l", "x", 6, gib, 300, remoteOnly(), rerun())))
	if pl.Node != "devmac" || !pl.HoldLoan || !pl.Borrows || !strings.Contains(pl.Reason, "lent until one of them needs it") {
		t.Fatalf("the loan: %+v", pl)
	}
	// Without the caller's word it may not be ended, so it is not lent.
	pending(t, s.Submit(newJob("firm", "y", 6, gib, 300, remoteOnly())))
	if r := reason(s, "firm"); !strings.Contains(r, "it lends that room only to jobs that may be started again") {
		t.Fatalf("reason %q", r)
	}
	// The class: 12 CPUs of the 16, beside the 6 lent: placed at once.
	ci := placed(t, s.Submit(newJob("ci", "z", 12, 8*gib, 600, remoteOnly(), classJob())))
	if ci.Node != "devmac" || ci.HoldLoan {
		t.Fatalf("the class's job: %+v", ci)
	}
}

// TestHoldLoanOfAnotherOrigin: devmac reports a loan of another origin;
// the class sees it as free room, and an ordinary job outside the class
// fits beside the hold as it did before the loan (held = hold − class −
// loans).
func TestHoldLoanOfAnotherOrigin(t *testing.T) {
	s, _ := lendingOrigin(t, true, func(n *proto.NodeState) {
		// 6 CPUs and 4 GiB booked by "x", another origin's loan, in the VM.
		n.Allocated = proto.Resources{CPUs: 6, Mem: 4 * gib}
		n.AllocatedJobs = []string{"x"}
		n.Running = 1
		n.HoldLoans.Jobs = []proto.HoldLoan{{Job: "x", Booked: proto.Resources{CPUs: 6, Mem: 4 * gib}, Asked: proto.Resources{CPUs: 6, Mem: 4 * gib}, VM: true}}
		n.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
	})
	// Beside the hold: 16 − 6 = 10 free, 12 − 6 = 6 still held: 4 × 1.25.
	if pl := placed(t, s.Submit(newJob("o", "y", 4, gib, 600, remoteOnly()))); pl.Node != "devmac" || pl.HoldLoan {
		t.Fatalf("an ordinary job: %+v", pl)
	}
	// The class sees 16 − 4 = 12 CPUs, the loan given back.
	if pl := placed(t, s.Submit(newJob("ci", "z", 12, 8*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("the class's job: %+v", pl)
	}
}

// TestHoldLoanPrefersOrdinaryRoom: a job that fits elsewhere without a
// loan goes there.
func TestHoldLoanPrefersOrdinaryRoom(t *testing.T) {
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Hold: lendingHold()}
	dm.KnowsHoldLoans = true
	dm.HoldLoans = &proto.HoldLoans{Open: true}
	spare := gx10(t0)
	spare.Info.Name = "spare"
	spare.Link = proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6}
	s := newTestSched(t, clk, self(gx10(t0)), dm, spare)
	if pl := placed(t, s.Submit(newJob("l", "x", 6, gib, 300, remoteOnly(), rerun()))); pl.Node != "spare" || pl.HoldLoan {
		t.Fatalf("placed %+v, want spare without a loan", pl)
	}
}

// TestHoldLoanOffChangesNothing: a hold without lend_to_restartable lends
// nothing and says nothing new; the node reports no loans.
func TestHoldLoanOffChangesNothing(t *testing.T) {
	h := lendingHold()
	h.Lend = nil
	s, clk := lendingNode(t, h)
	clk.Advance(time.Hour)
	ae := admitErr(t, s, loanJob("l", 6, 300))
	if ae.Code != "busy" || !strings.HasSuffix(ae.Reason, "but it holds 12 CPUs and 10.0 GiB back for jobs with class=ci") {
		t.Fatalf("%q", ae.Reason)
	}
	if s.Snapshot().HoldLoans != nil {
		t.Fatal("a hold that does not lend reports loans")
	}
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.AcceptRule.Hold.Lend = nil })
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun())))
	if r := reason(o, "w"); !strings.HasSuffix(r, "but holds 12 CPUs and 10.0 GiB back for jobs with class=ci") {
		t.Fatalf("reason %q", r)
	}
}

// TestHoldLoanCrossVersions: nothing is lent where one side does not know
// the rule. An older node (no hold_loans, no lend) gets no loan from a new
// origin; an older origin never asks for one, so the node holds its room
// from it as before; and while a connected linked machine runs a kran that
// does not give loans back for the class, the node lends nothing and ends
// the loans it has, saying which machine.
func TestHoldLoanCrossVersions(t *testing.T) {
	// New origin, older node.
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans, n.KnowsHoldLoans, n.AcceptRule.Hold.Lend = nil, false, nil })
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun())))

	// Older origin, new node: the job is not asked for on loan.
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	old := newJob("o", "x", 6, gib, 300, rerun())
	if ae := admitErr(t, s, old); ae.Code != "busy" {
		t.Fatalf("an older origin's job: %+v", ae)
	}

	// A loan runs; then a linked machine of an older kran connects.
	if pl, err := s.Admit(loanJob("l", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("%+v %v", pl, err)
	}
	peer := gx10(t0)
	peer.Info.Version = "0.1.12-158-gfb4a3fb"
	s.UpdateNode(peer)
	h := s.Snapshot().HoldLoans
	if h == nil || h.Open || !strings.Contains(h.Why, "gx10 runs kran 0.1.12-158-gfb4a3fb") {
		t.Fatalf("hold loans %+v", h)
	}
	ev := s.EndHoldLoans()
	if len(ev) != 1 || ev[0].Job != "l" || !strings.Contains(ev[0].Why, "gx10 runs kran") {
		t.Fatalf("evictions %+v", ev)
	}
	if ae := admitErr(t, s, loanJob("l2", 6, 300)); !strings.Contains(ae.Reason, "gx10 runs kran") {
		t.Fatalf("%q", ae.Reason)
	}
	// It upgrades: lending opens again.
	peer.KnowsHoldLoans = true
	s.UpdateNode(peer)
	if h := s.Snapshot().HoldLoans; h == nil || !h.Open {
		t.Fatalf("after the upgrade: %+v", h)
	}
}

// TestHoldLoanClassNeverBorrowsTheHold: a job of the class is never a
// loan, whatever its origin asks.
func TestHoldLoanClassNeverBorrowsTheHold(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	pl, err := s.Admit(loanJob("ci", 6, 300, classJob()), proto.RuntimeContainer)
	if err != nil || pl.HoldLoan || pl.Borrows {
		t.Fatalf("%+v %v", pl, err)
	}
}

// TestHoldLoanShapeMemoKeepsTheRunBound: a job estimated beyond the run
// bound waits; one of the same shape within it, queued behind, is still
// lent the room (the pass's memo of shapes that fit nowhere must not
// carry the first one's verdict over).
func TestHoldLoanShapeMemoKeepsTheRunBound(t *testing.T) {
	s, _ := lendingOrigin(t, true)
	pending(t, s.Submit(newJob("long", "x", 6, gib, 900, remoteOnly(), rerun())))
	if pl := placed(t, s.Submit(newJob("short", "x", 6, gib, 300, remoteOnly(), rerun()))); !pl.HoldLoan {
		t.Fatalf("short: %+v", pl)
	}
}

// TestHoldLoanNoLendingWhileARestoredClassJobRuns (live, 2026-11-20): a
// job of the class that kept running over a restart of the node's daemon
// (Restore: its allocation carries the job's facts, not the admission's
// judgement) is a job of the class: nothing is lent while it runs, and
// the quiet time starts when it ends.
func TestHoldLoanNoLendingWhileARestoredClassJobRuns(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	s.Restore(newJob("ci", "z", 4, 4*gib, 3600, classJob()), Placement{Node: "devmac", Runtime: proto.RuntimeContainer, Alloc: proto.Resources{CPUs: 4, Mem: 4 * gib}})
	clk.Advance(10 * time.Minute)
	if h := s.Snapshot().HoldLoans; h == nil || h.Open || !strings.Contains(h.Why, "a job of the class runs here") {
		t.Fatalf("hold loans with a restored class job running: %+v", h)
	}
	if ae := admitErr(t, s, loanJob("l", 6, 300)); !strings.Contains(ae.Reason, "a job of the class runs here") {
		t.Fatalf("%q", ae.Reason)
	}
	s.Release("ci", nil)
	clk.Advance(2 * time.Minute)
	if ae := admitErr(t, s, loanJob("l2", 6, 300)); !strings.Contains(ae.Reason, "lends again at") {
		t.Fatalf("2 min after the restored class job ended: %q", ae.Reason)
	}
	clk.Advance(time.Minute)
	if pl, err := s.Admit(loanJob("l3", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("3 min after: %+v %v", pl, err)
	}
}

// TestHoldLoanRestoredLoansEndForTheClass: loans that kept running over a
// restart are still loans (the node's record keeps hold_loan): a job of
// the class is admitted at once and they end, newest first, as many as it
// needs.
func TestHoldLoanRestoredLoansEndForTheClass(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	six := proto.Resources{CPUs: 6, Mem: gib}
	s.Restore(loanJob("l1", 6, 300), Placement{Node: "devmac", Runtime: proto.RuntimeContainer, Alloc: six, HoldLoan: true, Borrows: true})
	clk.Advance(time.Second)
	s.Restore(loanJob("l2", 6, 300), Placement{Node: "devmac", Runtime: proto.RuntimeContainer, Alloc: six, HoldLoan: true, Borrows: true})
	if h := s.Snapshot().HoldLoans; h == nil || len(h.Jobs) != 2 {
		t.Fatalf("restored loans %+v", h)
	}
	pl, err := s.Admit(newJob("ci", "z", 8, 4*gib, 600, classJob()), proto.RuntimeContainer)
	if err != nil || pl.HoldLoan {
		t.Fatalf("the class's job: %+v %v", pl, err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l2" {
		t.Fatalf("evictions %+v, want l2 (the newest)", ev)
	}
}
