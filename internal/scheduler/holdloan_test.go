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
		Lend: &proto.HoldLend{MaxRun: proto.DefaultHoldLendMaxRun, Quiet: proto.DefaultHoldLendQuiet, YieldGrace: proto.DefaultHoldLendYieldGrace}}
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
	if h == nil || !h.Open {
		t.Fatalf("hold loans while the class runs: %+v, want open for what is left", h)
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
	// A class job runs: what it does not book stays lent, less one more
	// side of the class (2 CPUs kept of the 10 left).
	if pl, err := s.Admit(loanJob("during", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("while the class runs: %+v %v", pl, err)
	}
	if ae := admitErr(t, s, loanJob("toomuch", 6, 300)); !strings.Contains(ae.Reason, "after what one more job of the class would take") {
		t.Fatalf("beyond the room kept for one more side: %q", ae.Reason)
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

// twice is a job its node ended proto.MaxHoldEvictions times for the class.
func twice() jobOpt {
	return withReq(func(r *proto.Requirements) { r.HoldEvicted = proto.MaxHoldEvictions })
}

// TestFinalLoanWhileTheClassIsIdle: a job ended twice for the class takes
// the held room while no job of the class runs or waits there, on a final
// loan: a job of the class that comes later ends the ordinary loan beside
// it as before, never the final one, and waits for it with the reason
// naming it and its estimated end; once one was refused, no new final loan
// is taken within the quiet time (devmac, 2026-12-05: two such jobs waited
// 1h40m+ outside the hold while the class was idle).
func TestFinalLoanWhileTheClassIsIdle(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if h := s.Snapshot().HoldLoans; h == nil || !h.FinalOpen || h.FinalWhy != "" {
		t.Fatalf("hold loans %+v, want final loans open while the class is idle", h)
	}
	pl, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer)
	if err != nil || !pl.HoldLoan {
		t.Fatalf("the twice-ended job: %+v %v, want it on the held room", pl, err)
	}
	for _, w := range []string{"a final loan: it was ended there 2 times for the class and no job of the class runs or waits there, so a job of the class that comes waits for it",
		"the class may end it from 12:14:00Z (lend_max_run, 10m, after it was placed)"} {
		if !strings.Contains(pl.Reason, w) {
			t.Fatalf("reason %q, want %q", pl.Reason, w)
		}
	}
	// A job never ended for the class is lent the rest as before.
	if pl, err := s.Admit(loanJob("l1", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan || strings.Contains(pl.Reason, "final") {
		t.Fatalf("an ordinary loan beside it: %+v %v", pl, err)
	}
	h := s.Snapshot().HoldLoans
	if len(h.Jobs) != 1 || h.Jobs[0].Job != "l1" || len(h.Final) != 1 || h.Final[0].Job != "twice" || !h.Final[0].Until.Equal(t0.Add(14*time.Minute)) {
		t.Fatalf("hold loans %+v, want l1 a loan and twice a final loan until 12:14", h)
	}
	// 14 CPUs: 16 − 6 (the final loan) = 10 × 1.25 even with l1 ended:
	// refused, and l1 is not ended for nothing.
	ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob()))
	if ae.Code != "busy" || !strings.Contains(ae.Reason, "it waits for job twice (the class may end it from 12:05:00Z) on a final loan of the held room: ended there 2 times for the class before") {
		t.Fatalf("the class's job: %+v", ae)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none", ev)
	}
	// 10 CPUs: fits once l1 ends; the final loan stays.
	if _, err := s.Admit(newJob("ci2", "z", 10, 4*gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's second job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l1" {
		t.Fatalf("evictions %+v, want l1 only", ev)
	}
	// One final loan at a time: the next one waits outside.
	if ae := admitErr(t, s, loanJob("twice2", 2, 300, twice())); !strings.Contains(ae.Reason,
		"this job was ended there 2 times for the class, so it takes that room only while no job of the class runs or waits there, and the class may then end it after lend_max_run (10m) since it was placed, or lend_yield_grace (1m) after a job of the class comes and waits for it, if that is earlier; now: job twice runs there on a final loan (one at a time)") {
		t.Fatalf("beside a final loan: %q", ae.Reason)
	}
	s.Release("twice", nil)
	clk.Advance(4 * time.Minute)
	// While the class runs, no new final loan either.
	if ae := admitErr(t, s, loanJob("twice2", 2, 300, twice())); !strings.Contains(ae.Reason, "now: job ci2 of the class runs there") {
		t.Fatalf("while the class runs: %q", ae.Reason)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none: the final loan is never ended for the class", ev)
	}
}

// TestFinalLoanNotWhileTheClassWaits: a job of the class refused at the
// node may still wait for it at its origin, so no final loan is taken
// within the quiet time after the refusal; the twice-ended job waits
// outside the hold and says why, and takes the room once the quiet time
// has passed.
func TestFinalLoanNotWhileTheClassWaits(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	// An ordinary job runs beside the hold, so a job of the class larger
	// than the VM is refused (it runs only alone).
	if _, err := s.Admit(newJob("o", "y", 1, gib, 3600), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	if ae := admitErr(t, s, newJob("ci", "z", 4, 40*gib, 600, classJob())); ae.Code != "busy" {
		t.Fatalf("the class's job: %+v", ae)
	}
	h := s.Snapshot().HoldLoans
	if h == nil || !h.Open || h.FinalOpen || !strings.Contains(h.FinalWhy, "a job of the class was refused there") {
		t.Fatalf("hold loans %+v: lending stays open, final loans closed", h)
	}
	ae := admitErr(t, s, loanJob("twice", 6, 300, twice()))
	if !strings.Contains(ae.Reason, "if that is earlier; now: a job of the class was refused there") || !strings.Contains(ae.Reason, "takes one again at 12:07:00Z") {
		t.Fatalf("the twice-ended job: %q", ae.Reason)
	}
	// A job never ended for the class is lent the room as before.
	if pl, err := s.Admit(loanJob("l", 4, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("an ordinary loan: %+v %v", pl, err)
	}
	clk.Advance(3 * time.Minute)
	if pl, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil || !strings.Contains(pl.Reason, "a final loan") {
		t.Fatalf("after the quiet time: %+v %v", pl, err)
	}
}

// TestFinalLoansDoNotFollowOneAnother: after a final loan ends, the node
// takes no new one for the quiet time, so a job of the class at an origin
// that never asked here (its own view kept it from asking) gets the room
// first; then the next one is taken.
func TestFinalLoansDoNotFollowOneAnother(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if _, err := s.Admit(loanJob("w1", 6, 300, twice()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	clk.Advance(5 * time.Minute)
	s.Release("w1", nil)
	ae := admitErr(t, s, loanJob("w2", 6, 300, twice()))
	if !strings.Contains(ae.Reason, "now: a final loan ended there 0s ago, and a job of the class waiting elsewhere gets the room first; takes one again at 12:12:00Z") {
		t.Fatalf("right after a final loan: %q", ae.Reason)
	}
	// A job never ended for the class is lent the room as before.
	if pl, err := s.Admit(loanJob("l", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("an ordinary loan: %+v %v", pl, err)
	}
	clk.Advance(3 * time.Minute)
	if pl, err := s.Admit(loanJob("w2", 6, 300, twice()), proto.RuntimeContainer); err != nil || !strings.Contains(pl.Reason, "a final loan") {
		t.Fatalf("after the quiet time: %+v %v", pl, err)
	}
}

// TestFinalLoanAtTheOrigin: an origin places a job ended twice for the
// class on devmac's held room only while devmac says it takes a final
// loan and no job of the class waits in its own queue; a job of the class
// that comes later waits for it, naming it and its estimated end.
func TestFinalLoanAtTheOrigin(t *testing.T) {
	// The class waits at devmac (its own word): the job waits outside.
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalWhy = "job y of the class waits for it there" })
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice())))
	if r := reason(o, "w"); !strings.Contains(r, "this job was ended there 2 times for the class, so it takes that room only while no job of the class runs or waits there, and the class may then end it after lend_max_run (10m) since it was placed, or lend_yield_grace (1m) after a job of the class comes and waits for it, if that is earlier; now: job y of the class waits for it there") {
		t.Fatalf("reason %q", r)
	}

	// An older devmac says nothing of final loans: as before, outside.
	o, _ = lendingOrigin(t, true)
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice())))
	if r := reason(o, "w"); !strings.Contains(r, "this job was ended there 2 times for the class") || !strings.Contains(r, "which takes no such job there") {
		t.Fatalf("reason %q", r)
	}

	// The class waits in this origin's queue: an ordinary job of 16 GiB
	// runs in devmac's VM, so a job of the class of 20 GiB does not fit,
	// while the twice-ended job (1 GiB) would fit in the held room.
	o, _ = lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	if pl := placed(t, o.Submit(newJob("o", "y", 1, 16*gib, 3600, remoteOnly()))); pl.Node != "devmac" || pl.HoldLoan {
		t.Fatalf("an ordinary job: %+v", pl)
	}
	pending(t, o.Submit(newJob("ci", "z", 1, 20*gib, 600, remoteOnly(), classJob())))
	tw := o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice()))
	pending(t, tw)
	if r := reason(o, "w"); !strings.Contains(r, "now: job ci of the class waits for it here") {
		t.Fatalf("reason %q", r)
	}
	// Once that job of the class is gone, the twice-ended job goes.
	o.Cancel("ci")
	if pl := placed(t, tw); !pl.HoldLoan {
		t.Fatalf("after the class's job went: %+v", pl)
	}

	// The class is idle: placed on a final loan; a job of the class that
	// comes later waits for it.
	o, _ = lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	pl := placed(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice())))
	if pl.Node != "devmac" || !pl.HoldLoan || !strings.Contains(pl.Reason, "on room devmac holds for jobs with class=ci, a final loan: it was ended there 2 times for the class") ||
		!strings.Contains(pl.Reason, "a job of the class that comes waits for it; the class may end it from 12:10:00Z (lend_max_run, 10m, after it was placed)") {
		t.Fatalf("the twice-ended job: %+v", pl)
	}
	// 14 CPUs: 16 − 6 = 10 × 1.25 = 12.5 with the final loan there.
	pending(t, o.Submit(newJob("ci", "z", 14, 4*gib, 600, remoteOnly(), classJob())))
	if r := reason(o, "ci"); !strings.Contains(r, "it waits for job w (the class may end it from 12:01:00Z) on a final loan of the held room") {
		t.Fatalf("the class's job: %q", r)
	}
	// A job never ended for the class still sees the room the class may
	// end as before (TestHoldLoanClassSeesItsHoldFree): not changed here.
}

// TestFinalLoanOfAnotherOriginStaysForTheClass: devmac reports another
// origin's final loan apart from its loans; this origin's job of the class
// counts its room as taken and waits for it.
func TestFinalLoanOfAnotherOriginStaysForTheClass(t *testing.T) {
	until := t0.Add(8 * time.Minute)
	loan := proto.HoldLoan{Job: "x", Booked: proto.Resources{CPUs: 6, Mem: 4 * gib}, Asked: proto.Resources{CPUs: 6, Mem: 4 * gib}, VM: true}
	busy := func(final bool) func(n *proto.NodeState) {
		return func(n *proto.NodeState) {
			n.Allocated = proto.Resources{CPUs: 6, Mem: 4 * gib}
			n.AllocatedJobs = []string{"x"}
			n.Running = 1
			if final {
				l := loan
				l.Until = until
				n.HoldLoans.Final = []proto.HoldLoan{l}
			} else {
				n.HoldLoans.Jobs = []proto.HoldLoan{loan}
			}
			n.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
		}
	}
	// An ordinary loan: the class sees its 4 GiB as free (27 + 4 ≥ 28).
	o, _ := lendingOrigin(t, true, busy(false))
	if pl := placed(t, o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("beside an ordinary loan: %+v", pl)
	}
	// A final loan: its room is taken, and the class waits for it.
	o, _ = lendingOrigin(t, true, busy(true))
	pending(t, o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob())))
	if r := reason(o, "ci"); !strings.Contains(r, "it waits for job x (the class may end it from 12:01:00Z) on a final loan of the held room") {
		t.Fatalf("the class's job: %q", r)
	}
	// Past lend_max_run (by a report not read again since): an ordinary
	// loan, which the class may end.
	until = t0.Add(-time.Second)
	o, _ = lendingOrigin(t, true, busy(true))
	if pl := placed(t, o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("past the final loan's lend_max_run: %+v", pl)
	}
	// A report without until keeps no one out for good: a loan as any
	// other.
	until = time.Time{}
	o, _ = lendingOrigin(t, true, busy(true))
	if pl := placed(t, o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("a final loan reported without until: %+v", pl)
	}
}

// TestFinalLoanOwnClockYieldsToTheNodes: an origin's own final loan counts
// from its placement there, the node's from its admission after the
// workspace scan; once the node reports it, the later end holds, so a job
// of the class is not sent there to be refused while the node keeps it.
func TestFinalLoanOwnClockYieldsToTheNodes(t *testing.T) {
	o, clk := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	if pl := placed(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), twice()))); !pl.HoldLoan {
		t.Fatalf("the final loan: %+v", pl)
	}
	nodeUntil := t0.Add(10*time.Minute + 30*time.Second) // admitted 30 s after placement
	report := func(final bool) {
		dm := devmac(clk.t)
		dm.AcceptRule = &proto.AcceptRule{Hold: lendingHold()}
		dm.KnowsHoldLoans = true
		dm.Allocated = proto.Resources{CPUs: 6, Mem: gib}
		dm.AllocatedJobs = []string{"w"}
		dm.Running = 1
		l := proto.HoldLoan{Job: "w", Booked: proto.Resources{CPUs: 6, Mem: gib}, Asked: proto.Resources{CPUs: 6, Mem: gib}, VM: true}
		dm.HoldLoans = &proto.HoldLoans{Open: true}
		if final {
			l.Until = nodeUntil
			dm.HoldLoans.Final = []proto.HoldLoan{l}
		} else {
			dm.HoldLoans.Jobs = []proto.HoldLoan{l}
		}
		o.UpdateNode(dm)
	}
	clk.Advance(10*time.Minute + 10*time.Second) // past its own clock, not the node's
	report(true)
	tk := o.Submit(newJob("ci", "z", 14, 4*gib, 600, remoteOnly(), classJob()))
	pending(t, tk)
	if r := reason(o, "ci"); !strings.Contains(r, "it waits for job w (the class may end it from 12:10:30Z) on a final loan of the held room") {
		t.Fatalf("the class's job: %q", r)
	}
	clk.Advance(30 * time.Second) // the node's end: it reports a loan now
	report(false)
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("after the node's end: %+v", pl)
	}
}

// TestFinalLoanSurvivesARestart: a final loan restored after a restart of
// the node's daemon stays final until lend_max_run after its admission:
// no older linked machine ends it before, and it does after.
func TestFinalLoanSurvivesARestart(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	j := loanJob("twice", 6, 300, twice())
	// Admitted 5 minutes before the restart: its lend_max_run counts from
	// then (the record keeps it), not from the restart.
	s.Restore(j, Placement{JobID: "twice", Node: "devmac", Runtime: proto.RuntimeContainer, Alloc: proto.Resources{CPUs: 6, Mem: gib}, HoldLoan: true,
		HoldFrom: t0.Add(-5 * time.Minute)})
	if h := s.Snapshot().HoldLoans; h == nil || len(h.Final) != 1 || len(h.Jobs) != 0 {
		t.Fatalf("hold loans %+v, want the final loan", h)
	}
	peer := gx10(t0)
	peer.Info.Version = "0.1.12-158-gfb4a3fb"
	s.UpdateNode(peer)
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none", ev)
	}
	// From lend_max_run after it was placed it is a loan as any other:
	// the older linked machine ends it.
	clk.Advance(5 * time.Minute)
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "twice" {
		t.Fatalf("evictions %+v, want the final loan past lend_max_run", ev)
	}
}

// TestFinalLoanOverrunsAndTheClassEndsIt: the class waits for a final
// loan only until lend_max_run after it was placed, whatever its estimate
// says; a job of the class that comes later ends it at once, the reason
// says so, and a job ended on a final loan gets no held room again.
func TestFinalLoanOverrunsAndTheClassEndsIt(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if _, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	clk.Advance(9*time.Minute + 59*time.Second) // estimated 5m; it still runs
	if ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob())); !strings.Contains(ae.Reason, "it waits for job twice (the class may end it from 12:14:00Z)") {
		t.Fatalf("before lend_max_run: %q", ae.Reason)
	}
	clk.Advance(time.Second)
	if h := s.Snapshot().HoldLoans; len(h.Final) != 0 || len(h.Jobs) != 1 || h.Jobs[0].Job != "twice" {
		t.Fatalf("hold loans %+v, want twice an ordinary loan from 12:14", h)
	}
	if _, err := s.Admit(newJob("ci", "z", 14, 4*gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job at 12:14: %v", err)
	}
	ev := s.EndHoldLoans()
	if len(ev) != 1 || ev[0].Job != "twice" || !strings.Contains(ev[0].Why, "it was on a final loan, which the class may end from lend_max_run (10m) after it was placed, or from lend_yield_grace (1m) after a job of the class came and waits for it (this one came at 12:13:59Z), and it gets no other") {
		t.Fatalf("evictions %+v", ev)
	}
	// Started again (ended 3 times now): no held room, on no terms.
	s.Release("ci", nil)
	s.Release("twice", nil)
	clk.Advance(4 * time.Minute)
	thrice := withReq(func(r *proto.Requirements) { r.HoldEvicted = proto.MaxHoldEvictions + 1 })
	if ae := admitErr(t, s, loanJob("twice", 6, 300, thrice)); !strings.Contains(ae.Reason,
		"this job was ended there 3 times for the class, the last time on a final loan after lend_max_run, so it waits for room outside the hold") {
		t.Fatalf("ended on a final loan: %q", ae.Reason)
	}
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), thrice)))
	if r := reason(o, "w"); !strings.Contains(r, "the last time on a final loan after lend_max_run, so it waits for room outside the hold") {
		t.Fatalf("reason %q", r)
	}
}

// TestNoFinalLoanAfterALongAttempt: a job whose attempt ended for the
// class had run lend_max_run or longer gets no final loan (its estimate,
// which leaves out ended attempts, does not bound it); one that ran less
// does.
func TestNoFinalLoanAfterALongAttempt(t *testing.T) {
	ran := func(sec float64) jobOpt {
		return withReq(func(r *proto.Requirements) { r.HoldEvicted, r.HoldEvictedRan = proto.MaxHoldEvictions, sec })
	}
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if ae := admitErr(t, s, loanJob("long", 6, 300, ran(600))); !strings.Contains(ae.Reason,
		"this job was ended there 2 times for the class after an attempt had run 10m, not less than lend_max_run (10m), so it waits for room outside the hold") {
		t.Fatalf("a long attempt: %q", ae.Reason)
	}
	if pl, err := s.Admit(loanJob("short", 6, 300, ran(599)), proto.RuntimeContainer); err != nil || !strings.Contains(pl.Reason, "a final loan") {
		t.Fatalf("a shorter attempt: %+v %v", pl, err)
	}
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	pending(t, o.Submit(newJob("w", "x", 6, gib, 300, remoteOnly(), rerun(), ran(900))))
	if r := reason(o, "w"); !strings.Contains(r, "after an attempt had run 15m, not less than lend_max_run (10m)") {
		t.Fatalf("reason %q", r)
	}
}

// TestFinalLoansOneAtATimeAtTheOrigin: an origin places no second final
// loan on a machine where one of its own runs.
func TestFinalLoansOneAtATimeAtTheOrigin(t *testing.T) {
	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) { n.HoldLoans.FinalOpen = true })
	if pl := placed(t, o.Submit(newJob("w1", "x", 6, gib, 300, remoteOnly(), rerun(), twice()))); !pl.HoldLoan {
		t.Fatalf("the first: %+v", pl)
	}
	pending(t, o.Submit(newJob("w2", "y", 6, gib, 300, remoteOnly(), rerun(), twice())))
	if r := reason(o, "w2"); !strings.Contains(r, "now: job w1 runs there on a final loan (one at a time)") {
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
	if h := s.Snapshot().HoldLoans; h == nil || !h.Open {
		t.Fatalf("hold loans with a restored class job running: %+v", h)
	}
	// 12 held, 4 booked by the class, 4 kept for one more side: 4 lend.
	if ae := admitErr(t, s, loanJob("l", 6, 300)); !strings.Contains(ae.Reason, "after what one more job of the class would take") {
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

// Every bound a loan holds is the class's (review R1, R3, R6, R8, R9,
// R11; defect 3 of 2026-11-20).

func inRepo(r string) jobOpt { return func(j *proto.Job) { j.Spec.Workspace.RepoID = r } }

// withSlots: devmac keeps the slots of its container jobs in a volume, 2
// per repository; busy of repo-r are in use as it reports.
func withSlots(busy int) func(*proto.NodeState) {
	return func(n *proto.NodeState) {
		n.Info.Runtimes[1].SlotLoc = proto.SlotLocVolume
		n.Slots = &proto.SlotState{PerRepo: 2, Repos: []proto.RepoSlots{{Repo: "repo-r", Loc: proto.SlotLocVolume, Slots: 2, Busy: busy, Max: 2}}}
	}
}

func lendingNodeWith(t *testing.T, h *proto.AcceptHold, mut func(*proto.NodeState)) (*sched, *fakeClock, func(func(*proto.NodeState))) {
	t.Helper()
	s, clk := lendingNode(t, h)
	update := func(m func(*proto.NodeState)) {
		dm := self(devmac(clk.Now()))
		dm.AcceptRule = &proto.AcceptRule{Hold: h}
		dm.KnowsHoldLoans = true
		if mut != nil {
			mut(&dm)
		}
		if m != nil {
			m(&dm)
		}
		s.UpdateNode(dm)
	}
	update(nil)
	return s, clk, update
}

// TestHoldLoanClassGetsSlotsHeldByLoans (review R1, live 17:01Z): loans of
// the class's repository hold both of its workspace slots; a job of the
// class is admitted in the same call, and the newest loan holding such a
// slot ends, not the newest loan (which holds a slot of another
// repository).
func TestHoldLoanClassGetsSlotsHeldByLoans(t *testing.T) {
	s, clk, update := lendingNodeWith(t, lendingHold(), withSlots(0))
	clk.Advance(4 * time.Minute)
	// An ordinary job of another repository takes the room beside the
	// hold (4 CPUs): every later one fits only on loan.
	if pl, err := s.Admit(newJob("o0", "o", 4, gib, 600, inRepo("repo-o")), proto.RuntimeContainer); err != nil || pl.HoldLoan {
		t.Fatalf("o0: %+v %v", pl, err)
	}
	for _, l := range []struct{ id, repo string }{{"l1", "repo-r"}, {"l2", "repo-r"}, {"l3", "repo-x"}} {
		if pl, err := s.Admit(loanJob(l.id, 4, 300, inRepo(l.repo)), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("%s: %+v %v", l.id, pl, err)
		}
		clk.Advance(time.Second)
	}
	update(withSlots(2)) // the loans synced: both slots of repo-r in use
	if h := s.Snapshot().HoldLoans; h == nil || len(h.Jobs) != 3 || h.Jobs[0].Repo == "" || h.Jobs[0].Runtime != proto.RuntimeContainer {
		t.Fatalf("loans %+v, want each with its repository and runtime", h)
	}
	// 4 CPUs for the class: one loan's CPUs and a slot of repo-r.
	if pl, err := s.Admit(newJob("ci", "z", 4, gib, 600, classJob(), inRepo("repo-r")), proto.RuntimeContainer); err != nil || pl.HoldLoan {
		t.Fatalf("the class's job with every slot of its repository on loan: %+v %v", pl, err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l2" {
		t.Fatalf("evictions %+v, want l2 (the newest loan holding a slot of repo-r)", ev)
	}
	// An ordinary job of the repository finds no room: the class has it.
	if ae := admitErr(t, s, newJob("o", "y", 1, gib, 600, inRepo("repo-r"))); ae.Code != "busy" {
		t.Fatalf("an ordinary job: %+v", ae)
	}
}

// TestHoldLoanClassSeesLoanSlotsFreeOnTheOrigin (review R1): devmac reports
// both slots of repo-r in use by loans; an origin places a job of the
// class there at once, while an ordinary job of the repository waits for
// a slot.
func TestHoldLoanClassSeesLoanSlotsFreeOnTheOrigin(t *testing.T) {
	s, _ := lendingOrigin(t, true, func(n *proto.NodeState) {
		withSlots(2)(n)
		n.Allocated = proto.Resources{CPUs: 4, Mem: 2 * gib}
		n.AllocatedJobs = []string{"x1", "x2"}
		n.Running = 2
		loan := func(id string) proto.HoldLoan {
			return proto.HoldLoan{Job: id, Booked: proto.Resources{CPUs: 2, Mem: gib}, Asked: proto.Resources{CPUs: 2, Mem: gib},
				VM: true, Repo: "repo-r", Runtime: proto.RuntimeContainer}
		}
		n.HoldLoans.Jobs = []proto.HoldLoan{loan("x1"), loan("x2")}
	})
	if pl := placed(t, s.Submit(newJob("ci", "z", 4, gib, 600, remoteOnly(), classJob(), inRepo("repo-r")))); pl.Node != "devmac" {
		t.Fatalf("the class's job: %+v", pl)
	}
	pending(t, s.Submit(newJob("o", "y", 1, gib, 600, remoteOnly(), inRepo("repo-r"))))
	if r := reason(s, "o"); !strings.Contains(r, "workspace slots of this repository on devmac are in use") {
		t.Fatalf("an ordinary job: %q", r)
	}
}

// TestHoldLoanClassGetsMaxJobsHeldByLoans (review R3): loans fill devmac's
// accept.max_jobs; a job of the class is admitted in the same call and one
// loan ends; an origin places it there as well.
func TestHoldLoanClassGetsMaxJobsHeldByLoans(t *testing.T) {
	s, clk, _ := lendingNodeWith(t, lendingHold(), func(n *proto.NodeState) { n.MaxJobs = 2 })
	clk.Advance(4 * time.Minute)
	for _, id := range []string{"l1", "l2"} {
		if pl, err := s.Admit(loanJob(id, 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("%s: %+v %v", id, pl, err)
		}
		clk.Advance(time.Second)
	}
	if _, err := s.Admit(newJob("ci", "z", 2, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job at max_jobs: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l2" {
		t.Fatalf("evictions %+v, want l2", ev)
	}
	if ae := admitErr(t, s, newJob("o", "y", 1, gib, 600)); ae.Code != "max_jobs" {
		t.Fatalf("an ordinary job: %+v", ae)
	}

	o, _ := lendingOrigin(t, true, func(n *proto.NodeState) {
		n.MaxJobs = 2
		n.Allocated = proto.Resources{CPUs: 4, Mem: 2 * gib}
		n.AllocatedJobs = []string{"x1", "x2"}
		n.Running = 2
		n.HoldLoans.Jobs = []proto.HoldLoan{{Job: "x1", Booked: proto.Resources{CPUs: 2, Mem: gib}, Asked: proto.Resources{CPUs: 2, Mem: gib}, VM: true},
			{Job: "x2", Booked: proto.Resources{CPUs: 2, Mem: gib}, Asked: proto.Resources{CPUs: 2, Mem: gib}, VM: true}}
	})
	if pl := placed(t, o.Submit(newJob("ci", "z", 4, gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("the origin: %+v", pl)
	}
}

// TestHoldLoanStarvingClassKeepsTheNode (review R8, his probe): a job of
// the class that has waited long holds devmac for itself; with a loan
// there, an ordinary job placed after it in the same pass must not take
// that room either.
func TestHoldLoanStarvingClassKeepsTheNode(t *testing.T) {
	for _, withLoan := range []bool{false, true} {
		s, _ := lendingOrigin(t, true, func(n *proto.NodeState) {
			n.Allocated = proto.Resources{CPUs: 6, Mem: 2 * gib}
			n.AllocatedJobs = []string{"f"}
			n.Running = 1
			if withLoan {
				n.AllocatedJobs = []string{"f", "x"}
				n.Running = 2
				n.HoldLoans.Jobs = []proto.HoldLoan{{Job: "x", Booked: proto.Resources{CPUs: 2, Mem: gib}, Asked: proto.Resources{CPUs: 2, Mem: gib}, VM: true}}
			}
			n.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
		})
		ci := s.Submit(newJob("ci", "z", 4, 30*gib, 600, remoteOnly(), classJob(), withQueuedAt(t0.Add(-2*time.Hour))))
		pending(t, ci)
		if r := reason(s, "ci"); !strings.Contains(r, "next in line on devmac") {
			t.Fatalf("loan %v: the class's job %q", withLoan, r)
		}
		pending(t, s.Submit(newJob("o", "y", 2, gib, 600, remoteOnly())))
		if r := reason(s, "o"); !strings.Contains(r, "devmac is held for a job that has waited longer") {
			t.Fatalf("loan %v: the ordinary job %q", withLoan, r)
		}
	}
}

// TestHoldLoansNeverExceedTheHold (defect 3, live: 31.8 GiB lent of 24 GiB
// held): a loan takes only what is left of the held room, in every
// dimension the hold holds; the node and an origin agree.
func TestHoldLoansNeverExceedTheHold(t *testing.T) {
	s, clk := lendingNode(t, lendingHold()) // 12 CPUs, 10 GiB
	clk.Advance(4 * time.Minute)
	onLoan := withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true })
	if pl, err := s.Admit(newJob("l1", "x1", 6, 4*gib, 300, onLoan), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("l1: %+v %v", pl, err)
	}
	// 6 CPUs and 6 GiB of the hold are left. l2 needs the held CPUs ((10
	// − 6) × 1.25 = 5 beside them) and 8 GiB: more memory than is left of
	// the hold, although the VM has room for it.
	if ae := admitErr(t, s, newJob("l2", "x2", 6, 8*gib, 300, onLoan)); !strings.Contains(ae.Reason, "a loan never takes more than the held room") {
		t.Fatalf("l2: %q", ae.Reason)
	}
	if pl, err := s.Admit(newJob("l3", "x3", 6, 6*gib, 300, onLoan), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("l3, exactly what is left: %+v %v", pl, err)
	}
	if lent := s.Snapshot().HoldLoans.LentTotal(); lent.CPUs > 12 || lent.Mem > 10*gib {
		t.Fatalf("lent %+v of 12 CPUs, 10 GiB held", lent)
	}

	// The origin: its own loan of 6 CPUs and 8 GiB leaves 6 CPUs and 2
	// GiB of the hold; a job of 6 CPUs and 4 GiB waits.
	o, _ := lendingOrigin(t, true)
	if pl := placed(t, o.Submit(newJob("l1", "x", 6, 8*gib, 300, remoteOnly(), rerun()))); !pl.HoldLoan {
		t.Fatalf("the origin's first loan: %+v", pl)
	}
	pending(t, o.Submit(newJob("w", "y", 6, 4*gib, 300, remoteOnly(), rerun())))
}

// TestHoldLoanClassVictimsJudgeLoansAtTheirAsk (review R6): loans whose
// CPU booking fell to what they use while waiting may grow back to their
// ask under the class: the class's job ends one of them although it would
// fit beside their bookings.
func TestHoldLoanClassVictimsJudgeLoansAtTheirAsk(t *testing.T) {
	s, clk, update := lendingNodeWith(t, lendingHold(), func(n *proto.NodeState) {
		n.Lends = []string{proto.LendCPUs}
		inside(n, 32*gib, 28*gib, 4*gib) // a good reading from inside the VM: it lends
	})
	clk.Advance(4 * time.Minute)
	for _, id := range []string{"l1", "l2"} {
		if pl, err := s.Admit(loanJob(id, 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("%s: %+v %v", id, pl, err)
		}
	}
	for d := time.Duration(0); d <= lendWarmup+10*time.Second; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("l1", proto.Resources{CPUs: 0.2, Mem: gib / 2})
		s.UpdateJobUsage("l2", proto.Resources{CPUs: 0.2, Mem: gib / 2})
		update(nil)
	}
	if b := s.Snapshot().Booked["devmac"]; b.CPUs > 4 {
		t.Fatalf("booked %+v: the loans did not lend their CPUs", b)
	}
	// Booked at about 1.2 CPUs each: 8 CPUs would fit beside them; at
	// their asks (6 each) only 4 × 1.25 are free.
	if _, err := s.Admit(newJob("ci", "z", 8, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l2" {
		t.Fatalf("evictions %+v, want l2", ev)
	}
}

// TestHoldLoanVMGuardGivenBackForTheClass (review R9): a loan in the VM
// that has not used its memory yet sets the host's reserve guard (the
// host would fall below its reserve once it does); a job of the class is
// judged without it: the guard and the host's live figure come back with
// the loan, so the loan ends and the class's job is admitted.
func TestHoldLoanVMGuardGivenBackForTheClass(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.KnowsHoldLoans = true
	n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 4, Mem: 24 * gib, For: []string{"class=ci"}, Lend: &proto.HoldLend{MaxRun: 600}}}
	n.Metrics.MemAvailable = 30 * gib
	inside(&n, 40*gib, 38*gib, 6*gib)
	s := schedAt(t, clk, "there", n)
	loan := newJob("c1", "x", 2, 16*gib, 300, withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true }))
	if pl, err := s.Admit(loan, proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("the loan: %+v %v", pl, err)
	}
	clk.Advance(5 * time.Second)
	n.Metrics.Time = clk.Now()
	n.Metrics.MemAvailable = 12 * gib
	inside(&n, 40*gib, 38*gib, 6*gib)
	s.UpdateNode(n)
	if g := s.Snapshot().Guard["there"][proto.RuntimeContainer]; g != "placed jobs would take the host below its reserve" {
		t.Fatalf("guard %q: the fixture does not set the guard", g)
	}
	// 2 GiB for the class: the host has 4 GiB beside its reserve once the
	// loan's unused 16 GiB are not counted.
	if _, err := s.Admit(newJob("ci", "z", 2, 2*gib, 60, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "c1" {
		t.Fatalf("evictions %+v", ev)
	}
}

// TestHoldLoanOversizeClassJobEndsEveryLoan (review R11): a job of the
// class larger than the node runs alone there: every loan ends for it.
func TestHoldLoanOversizeClassJobEndsEveryLoan(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if pl, err := s.Admit(loanJob("l1", 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
		t.Fatalf("%+v %v", pl, err)
	}
	if _, err := s.Admit(newJob("ci", "z", 4, 200*gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("an oversize job of the class: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l1" {
		t.Fatalf("evictions %+v", ev)
	}
}

// TestHoldLoanLocalClassJobEndsLoans (review R13): a job of the class that
// the lending node places on itself (its own queue, run locally) sees the
// loans as free, and the loans it needs end, as at another origin's
// admission.
func TestHoldLoanLocalClassJobEndsLoans(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	for _, id := range []string{"l1", "l2"} {
		if pl, err := s.Admit(loanJob(id, 6, 300), proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("%s: %+v %v", id, pl, err)
		}
		clk.Advance(time.Second)
	}
	// devmac's own 26 CPUs: 12 lent, 14 free (× 1.25 = 17.5); 20 fit once
	// one loan ends.
	pl := placed(t, s.Submit(newJob("ci", "z", 20, 4*gib, 600, classJob())))
	if !pl.Local {
		t.Fatalf("the class's own job: %+v", pl)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "l2" || !strings.Contains(ev[0].Why, "(job ci)") {
		t.Fatalf("evictions %+v, want l2", ev)
	}
}

// TestHoldLoanLendsWhatARunningClassJobLeaves (2026-11-27, devmac): while a
// class job runs, the held room it does not book, less one more side of the
// class, goes to jobs that may be started again; a new class job still gets
// its room at once by ending them.
func TestHoldLoanLendsWhatARunningClassJobLeaves(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	// The walls side: 2 CPUs, 2 GiB. 12 − 2 = 10 held room left, 2 kept for
	// one more side: 8 CPUs lend (6 never fit beside the hold otherwise).
	if _, err := s.Admit(newJob("walls", "z", 2, 2*gib, 3600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	// 9 CPUs would fit the 10 left, but not what is left of them after the
	// room kept for one more side.
	if ae := admitErr(t, s, loanJob("w0", 9, 300)); !strings.Contains(ae.Reason, "after what one more job of the class would take") {
		t.Fatalf("w0: %q, the kept room is lent", ae.Reason)
	}
	pl, err := s.Admit(loanJob("w1", 6, 300), proto.RuntimeContainer)
	if err != nil || !pl.HoldLoan {
		t.Fatalf("w1: %+v %v, want a loan beside the running class job", pl, err)
	}
	if ae := admitErr(t, s, loanJob("w2", 6, 300)); ae.Code != "busy" || !strings.Contains(ae.Reason, "after what one more job of the class would take") {
		t.Fatalf("w2: %+v, the room kept for one more side is not lent", ae)
	}
	// The docs side arrives: it fits, no loan ends.
	if _, err := s.Admit(newJob("docs", "z", 2, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("docs side: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("a side that fits ended loans: %+v", ev)
	}
	// A larger class job needs the loan's room: it is admitted at once and
	// the loan ends.
	if _, err := s.Admit(newJob("more", "z", 8, gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("class job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "w1" {
		t.Fatalf("evictions %+v, want w1", ev)
	}
	// Nothing is held back from a job that is not restartable: it is never lent.
	if ae := admitErr(t, s, newJob("plain", "q", 9, gib, 300)); ae.Code != "busy" {
		t.Fatalf("plain: %+v", ae)
	}
}

// TestHoldLoanOriginLendsBesideARunningClassJob (2026-11-27, devmac): jobs
// of this origin that wait for room start on the held room beside a class
// job that runs there, up to what is left after one more side of the
// class; the next one waits and says so.
func TestHoldLoanOriginLendsBesideARunningClassJob(t *testing.T) {
	s, _ := lendingOrigin(t, true)
	placed(t, s.Submit(newJob("walls", "z", 2, 2*gib, 3600, remoteOnly(), classJob())))
	// 9 CPUs fit the 10 left of the hold, not what is left after the room
	// kept for one more side (8).
	pending(t, s.Submit(newJob("big", "y", 9, gib, 300, remoteOnly(), rerun())))
	pl := placed(t, s.Submit(newJob("a", "x", 6, gib, 300, remoteOnly(), rerun())))
	if pl.Node != "devmac" || !pl.HoldLoan {
		t.Fatalf("a: %+v, want a loan beside the class job", pl)
	}
	pending(t, s.Submit(newJob("b", "y", 6, gib, 300, remoteOnly(), rerun())))
	// A new class job still gets its room at once.
	if ci := placed(t, s.Submit(newJob("ci", "z", 12, 8*gib, 600, remoteOnly(), classJob()))); ci.Node != "devmac" || ci.HoldLoan {
		t.Fatalf("class job: %+v", ci)
	}
}

// TestFinalLoanYieldsToAnArrivingClassJob: a final loan is protected for
// lend_max_run, but only until lend_yield_grace after a job of the class
// came and waits for its room (devmac, 2026-12-05: the land gate's walls
// waited behind a final loan for 27 minutes and ran elsewhere). Until
// then the refusal names the real end; then the class's job takes the room
// and the loan ends. The cap and the idle rule are unchanged.
func TestFinalLoanYieldsToAnArrivingClassJob(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if _, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	clk.Advance(2 * time.Minute) // the loan runs 2 min (12:06); the class's job comes
	ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob()))
	if !strings.Contains(ae.Reason, "it waits for job twice (the class may end it from 12:07:00Z) on a final loan of the held room") {
		t.Fatalf("on arrival: %q, want the end named at arrival + 1m, not lend_max_run (12:14)", ae.Reason)
	}
	clk.Advance(30 * time.Second)
	ae = admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob()))
	if !strings.Contains(ae.Reason, "(the class may end it from 12:07:00Z)") {
		t.Fatalf("within the grace: %q", ae.Reason)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none within the grace", ev)
	}
	clk.Advance(31 * time.Second) // 12:07:01: not lend_max_run (12:14)
	if _, err := s.Admit(newJob("ci", "z", 14, 4*gib, 600, classJob()), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job after the grace: %v", err)
	}
	ev := s.EndHoldLoans()
	if len(ev) != 1 || ev[0].Job != "twice" || !strings.Contains(ev[0].Why, "it was on a final loan") {
		t.Fatalf("evictions %+v, want the final loan ended for the class", ev)
	}
}

// TestFinalLoanWithoutAnArrivalKeepsLendMaxRun: no job of the class comes:
// the final loan is protected for all of lend_max_run, as before.
func TestFinalLoanWithoutAnArrivalKeepsLendMaxRun(t *testing.T) {
	s, clk := lendingNode(t, lendingHold())
	clk.Advance(4 * time.Minute)
	if _, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	clk.Advance(9*time.Minute + 59*time.Second)
	if h := s.Snapshot().HoldLoans; len(h.Final) != 1 || !h.Final[0].Until.Equal(t0.Add(14*time.Minute)) {
		t.Fatalf("hold loans %+v, want the final loan until 12:14", h)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none before lend_max_run", ev)
	}
	// The cap still holds: a class job arriving at 12:13:59 may end it from
	// 12:14:00 (lend_max_run), not from 12:14:59 (arrival + grace).
	ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob()))
	if !strings.Contains(ae.Reason, "(the class may end it from 12:14:00Z)") {
		t.Fatalf("late arrival: %q", ae.Reason)
	}
}

// TestFinalLoanYieldsAtTheOriginToo: the origin of a class job that waits
// for a final loan of another origin on the holding node counts the same
// end: arrival + grace, named in the reason, and it places the job there
// then (the node ends the loan when it admits it).
func TestFinalLoanYieldsAtTheOriginToo(t *testing.T) {
	until := t0.Add(10 * time.Minute)
	loan := proto.HoldLoan{Job: "x", Booked: proto.Resources{CPUs: 6, Mem: 4 * gib}, Asked: proto.Resources{CPUs: 6, Mem: 4 * gib}, VM: true, Until: until}
	o, clk := lendingOrigin(t, true, func(n *proto.NodeState) {
		n.Allocated = proto.Resources{CPUs: 6, Mem: 4 * gib}
		n.AllocatedJobs = []string{"x"}
		n.Running = 1
		n.HoldLoans.Final = []proto.HoldLoan{loan}
		n.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
	})
	tk := o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))
	pending(t, tk)
	if r := reason(o, "ci"); !strings.Contains(r, "it waits for job x (the class may end it from 12:01:00Z) on a final loan of the held room") {
		t.Fatalf("the class's job: %q", r)
	}
	clk.Advance(61 * time.Second)
	o.UpdateNode(func() proto.NodeState {
		dm := devmac(clk.t)
		dm.AcceptRule = &proto.AcceptRule{Hold: lendingHold()}
		dm.KnowsHoldLoans = true
		dm.HoldLoans = &proto.HoldLoans{Open: true, Final: []proto.HoldLoan{loan}}
		dm.Allocated = proto.Resources{CPUs: 6, Mem: 4 * gib}
		dm.AllocatedJobs = []string{"x"}
		dm.Running = 1
		dm.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
		return dm
	}())
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("after the grace, long before lend_max_run: %+v", pl)
	}
}

// finalReport is devmac's report to an origin of another origin's final
// loan "x" until the given time, under a rule with the given yield grace
// (0: a node of an older kran, which does not yield).
func finalReport(clk *fakeClock, until time.Time, grace float64) proto.NodeState {
	dm := devmac(clk.t)
	h := lendingHold()
	h.Lend.YieldGrace = grace
	dm.AcceptRule = &proto.AcceptRule{Hold: h}
	dm.KnowsHoldLoans = true
	loan := proto.HoldLoan{Job: "x", Booked: proto.Resources{CPUs: 6, Mem: 4 * gib}, Asked: proto.Resources{CPUs: 6, Mem: 4 * gib}, VM: true, Until: until}
	dm.HoldLoans = &proto.HoldLoans{Open: true, Final: []proto.HoldLoan{loan}}
	dm.Allocated = proto.Resources{CPUs: 6, Mem: 4 * gib}
	dm.AllocatedJobs = []string{"x"}
	dm.Running = 1
	dm.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {MemAvailable: 27 * gib}}
	return dm
}

// TestFinalLoanGraceCountsFromThePlacement (review F1): a class job that
// waited long elsewhere (its queue time long before the loan) gives a loan
// placed after it at least the grace, at the node, also for an absurd
// arrival; the end is exact at the grace.
func TestFinalLoanGraceCountsFromThePlacement(t *testing.T) {
	for name, queued := range map[string]time.Time{
		"26 minutes before the loan": t0.Add(-22 * time.Minute),
		"300 years before":           t0.AddDate(-300, 0, 0),
		"after now":                  t0.Add(time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			s, clk := lendingNode(t, lendingHold())
			clk.Advance(4 * time.Minute)
			if _, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil { // placed 12:04
				t.Fatal(err)
			}
			clk.Advance(5 * time.Second)
			ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob(), withQueuedAt(queued)))
			want := "(the class may end it from 12:05:00Z)"
			if queued.After(clk.t) {
				want = "(the class may end it from 12:05:05Z)" // a time to come is no earlier arrival than now
			}
			if !strings.Contains(ae.Reason, want) {
				t.Fatalf("%q, want %s: the grace counts from the placement, at least", ae.Reason, want)
			}
			if ev := s.EndHoldLoans(); len(ev) != 0 {
				t.Fatalf("evictions %+v: the loan ended before its grace", ev)
			}
			clk.Advance(54 * time.Second) // 12:04:59, a second short
			admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob(), withQueuedAt(queued)))
		})
	}
}

// TestFinalLoanYieldIsExactAtTheGrace and the arrival that goes away: the
// origin's class job waits for another origin's final loan; the loan is
// the class's at arrival + grace exactly, not a second before; a job that
// came and was cancelled shortens nothing for the next one (review F5).
func TestFinalLoanYieldIsExactAtTheGrace(t *testing.T) {
	until := t0.Add(10 * time.Minute)
	o, clk := lendingOrigin(t, true)
	o.UpdateNode(finalReport(clk, until, 60))
	tk := o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))
	pending(t, tk)
	clk.Advance(59 * time.Second)
	o.UpdateNode(finalReport(clk, until, 60))
	pending(t, tk)
	clk.Advance(time.Second) // exactly the grace
	o.UpdateNode(finalReport(clk, until, 60))
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("at the grace: %+v", pl)
	}

	// The class's job comes and goes: the next one is judged by its own.
	o, clk = lendingOrigin(t, true)
	o.UpdateNode(finalReport(clk, until, 60))
	pending(t, o.Submit(newJob("gone", "z", 2, 28*gib, 600, remoteOnly(), classJob())))
	o.Cancel("gone")
	clk.Advance(2 * time.Minute)
	o.UpdateNode(finalReport(clk, until, 60))
	next := o.Submit(newJob("next", "z", 2, 28*gib, 600, remoteOnly(), classJob()))
	pending(t, next)
	if r := reason(o, "next"); !strings.Contains(r, "(the class may end it from 12:03:00Z)") {
		t.Fatalf("after a cancelled arrival: %q", r)
	}
}

// TestFinalLoanOfANodeThatDoesNotYield (rollout): a node that sends no
// yield_grace_s (an older kran) keeps its final loan until lend_max_run,
// so a new origin counts it so and does not send the class's job there to
// be refused; at the node, too, a rule without grace is the old rule.
func TestFinalLoanOfANodeThatDoesNotYield(t *testing.T) {
	until := t0.Add(10 * time.Minute)
	o, clk := lendingOrigin(t, true)
	o.UpdateNode(finalReport(clk, until, 0))
	tk := o.Submit(newJob("ci", "z", 2, 28*gib, 600, remoteOnly(), classJob()))
	clk.Advance(5 * time.Minute)
	o.UpdateNode(finalReport(clk, until, 0))
	pending(t, tk)
	if r := reason(o, "ci"); !strings.Contains(r, "(the class may end it from 12:10:00Z)") {
		t.Fatalf("an older node's final loan: %q", r)
	}
	clk.Advance(5 * time.Minute)
	o.UpdateNode(finalReport(clk, until, 0))
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("at lend_max_run: %+v", pl)
	}

	h := lendingHold()
	h.Lend.YieldGrace = 0
	s, nclk := lendingNode(t, h)
	nclk.Advance(4 * time.Minute)
	if _, err := s.Admit(loanJob("twice", 6, 300, twice()), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	nclk.Advance(2 * time.Minute)
	ae := admitErr(t, s, newJob("ci", "z", 14, 4*gib, 600, classJob(), withQueuedAt(t0)))
	if !strings.Contains(ae.Reason, "(the class may end it from 12:14:00Z)") {
		t.Fatalf("a rule without a grace: %q", ae.Reason)
	}
}

// TestFinalLoanYieldsToTheJobSentOnItsOwnArrival (review F2): two class
// jobs wait at the origin, the earlier of normal priority, the later of
// high; at the earlier one's grace the origin sends the earlier one, not
// the later (judged by its own arrival, as the node does with waited_s).
func TestFinalLoanYieldsToTheJobSentOnItsOwnArrival(t *testing.T) {
	until := t0.Add(10 * time.Minute)
	o, clk := lendingOrigin(t, true)
	o.UpdateNode(finalReport(clk, until, 60))
	a := o.Submit(newJob("a", "z", 14, 4*gib, 600, remoteOnly(), classJob()))
	clk.Advance(50 * time.Second)
	o.UpdateNode(finalReport(clk, until, 60))
	b := o.Submit(newJob("b", "z", 14, 4*gib, 600, remoteOnly(), classJob(), withPrio(proto.PriorityHigh)))
	clk.Advance(11 * time.Second) // 12:01:01: a's grace has passed, b's not
	o.UpdateNode(finalReport(clk, until, 60))
	if pl := placed(t, a); pl.Node != "devmac" {
		t.Fatalf("the earlier job: %+v", pl)
	}
	pending(t, b)
}
