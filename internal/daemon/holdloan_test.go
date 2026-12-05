package daemon

import (
	"context"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Held room lent to jobs that may be started again (SPEC §6.12): b holds
// its one schedulable CPU for class=ci and lends it. A job of a that may be
// started again runs there on loan; a job of the class comes, b admits it
// at once and ends the loan (KILL, no grace), whose exit says why; a starts
// it again (attempt 2, ended once for the class, not made firm), and it
// finishes.
func TestHoldLoansRestartAfterTheClassTookTheRoom(t *testing.T) {
	c, a, b := holdLendPair(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	done := startLoan(t, ctx, a, ws)
	waitFor(t, 20*time.Second, "b runs the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		return h != nil && len(h.Jobs) == 1 && b.exec.startedCount() == 1
	})
	_ = c
	runClassAndCheckTheLoan(t, ctx, a, b, ws, done)
}

// holdLendPair: b holds its one schedulable CPU for class=ci and lends it
// at once (no quiet time); a places a job of the class on b, the first
// attempt of any other job on b on loan, and a restart here.
func holdLendPair(t *testing.T) (*cluster, *testNode, *testNode) {
	return holdLendPairWith(t, nil)
}

// holdLendPairWith is holdLendPair with tune applied to both nodes before
// they start (their Timing, a fake's behaviour).
func holdLendPairWith(t *testing.T, tune func(a, b *testNode)) (*cluster, *testNode, *testNode) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	if tune != nil {
		tune(a, b)
	}
	b.real = true
	a.logs, b.logs = &logCapture{}, &logCapture{}
	b.prober.mu.Lock()
	b.prober.info.CPUs = 3 // 1 CPU after its reserve of 2
	b.prober.mu.Unlock()
	b.cfg.Accept.Rule.Hold = &proto.AcceptHold{CPUs: 1, Mem: 1 << 30, For: []string{"class=ci"},
		Lend: &proto.HoldLend{MaxRun: 600, Quiet: 0}}
	// a: the loan's first attempt on b, on loan; its restart here; the
	// class's job on b.
	a.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		alloc := proto.Resources{CPUs: 1, Mem: 1 << 30}
		switch {
		case job.Spec.Labels["class"] == "ci":
			return scheduler.Placement{Node: "b", Runtime: proto.RuntimeNative, Alloc: alloc, Reason: "the class"}, "", true
		case job.Attempt <= 1:
			return scheduler.Placement{Node: "b", Runtime: proto.RuntimeNative, Alloc: alloc, Reason: "on loan", HoldLoan: true, Borrows: true}, "", true
		}
		return scheduler.Placement{Reason: "local"}, "", true
	}
	b.start()
	a.start()
	c.waitOnline("a", "b")
	return c, a, b
}

// startLoan runs a job of a that may be started again: its first attempt
// (on b, on loan) waits; the next one finishes at once.
func startLoan(t *testing.T, ctx context.Context, a *testNode, ws proto.Workspace) chan *cliResult {
	marker := t.TempDir() + "/first"
	loan := shSpec(ws, `if mkdir `+marker+` 2>/dev/null; then sleep 30; fi; echo "loan done"`)
	loan.Req.RerunEvicted = true
	done := make(chan *cliResult, 1)
	go func() {
		res, err := runCLI(ctx, a.sock(), loan, cliOpts{})
		if err != nil {
			t.Errorf("the loan: %v", err)
		}
		done <- res
	}()
	return done
}

// runClassAndCheckTheLoan runs a job of the class from a: b admits it at
// once and ends the loan, which a starts again and which finishes.
func runClassAndCheckTheLoan(t *testing.T, ctx context.Context, a, b *testNode, ws proto.Workspace, done chan *cliResult) {
	t.Helper()
	class := shSpec(ws, "echo class-ran")
	class.Labels = map[string]string{"class": "ci"}
	res, err := runCLI(ctx, a.sock(), class, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("the class's job: %v %+v", err, res)
	}
	// It got its room in its first admission: one decision, on b.
	if len(res.decisions) != 1 {
		t.Fatalf("the class's job had %d decisions, want 1: %+v", len(res.decisions), res.decisions)
	}

	var lr *cliResult
	select {
	case lr = <-done:
	case <-ctx.Done():
		t.Fatal("the loan did not finish")
	}
	if lr == nil || lr.exit == nil || lr.exit.Code != 0 || lr.exit.Node != "a" {
		t.Fatalf("the loan's end: %+v", lr)
	}
	ns := rerunNotices(lr)
	if len(ns) != 1 || !strings.Contains(ns[0].Message, "b ended it to give the room it holds for jobs with class=ci to one of them") ||
		!strings.Contains(ns[0].Message, "attempt 2 starts") {
		t.Fatalf("notices %+v", ns)
	}
	if out := lr.out(); !strings.Contains(out, "kran: attempt 1 ended here: b ended it") || !strings.Contains(out, "loan done") {
		t.Fatalf("output %q", out)
	}
	j := waitJobState(t, a, lr.jobID, proto.JobSucceeded)
	if j.Attempt != 2 || j.Spec.Req.HoldEvicted != 1 || j.Spec.Req.Firm || len(j.Evicted) != 1 || !reflect.DeepEqual(j.EvictedBy, []string{proto.EndHold}) {
		t.Fatalf("the loan's record: attempt %d, hold evictions %d, firm %v, evicted %q", j.Attempt, j.Spec.Req.HoldEvicted, j.Spec.Req.Firm, j.Evicted)
	}
	// How long the ended attempt ran is kept: one that ran lend_max_run or
	// longer gets no final loan (SPEC §6.12).
	if j.Spec.Req.HoldEvictedRan <= 0 {
		t.Fatalf("the loan's record keeps no run of the ended attempt: %v", j.Spec.Req.HoldEvictedRan)
	}
	// An end for the held room is no end for lent memory: the curve stays.
	a.est.mu.Lock()
	told := len(a.est.evicted)
	a.est.mu.Unlock()
	if told != 0 {
		t.Fatalf("estimator told of %d lending ends for a hold end", told)
	}
	sigs := b.exec.signalsTo(lr.jobID)
	if len(sigs) == 0 || sigs[0] != "KILL" {
		t.Fatalf("signals to the loan on b: %v, want KILL first (no grace)", sigs)
	}
	waitFor(t, 10*time.Second, "b counts the hold eviction", func() bool {
		h := viewOf(b, "b").HoldLoans
		return h != nil && h.EvictedToday == 1
	})
	if n := viewOf(b, "b").EvictedToday; n != 0 {
		t.Fatalf("b counts %d memory evictions, want 0", n)
	}
	// The class's command started once the loan was gone (review R4, R5).
	if alive := b.exec.aliveWhenStarted(res.jobID); slices.Contains(alive, lr.jobID) {
		t.Fatalf("the class's job started on b while the loan still ran: %v", alive)
	}
}

// TestHoldLoanKillIsRetriedUntilTheLoanIsGone (review R4): the first two
// KILLs of the loan fail (a docker kill that errs); b sends it again at its
// sweeps until it is gone, the class's job starts only then, and the loan
// starts again on a.
func TestHoldLoanKillIsRetriedUntilTheLoanIsGone(t *testing.T) {
	const failed = 2
	_, a, b := holdLendPairWith(t, func(_, b *testNode) {
		// The KILL that works is the sweep's third (sweepLoop: every
		// ReservationTTL/6), about 3 sweeps after the admission; the class's
		// job waits for its victims HoldVictimWait. The harness's 5 s is
		// exactly 2 sweeps of 2.5 s, so the third KILL raced the wait's end
		// on a loaded machine (red 1 in 20). The wait gets two sweeps of
		// margin over the KILLs it must see; a passing run waits no longer.
		sweep := b.timing.ReservationTTL / 6
		b.timing.HoldVictimWait = (failed + 1 + 2) * sweep
	})
	b.exec.failKill.Store(failed)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	done := startLoan(t, ctx, a, ws)
	var id string
	// Until its start has finished the loan would be stopped as a starting
	// job (TERM), not ended with KILL: wait for a's record to read running,
	// which the running phase sets only after b's start is done (red 1 in
	// 40 under -race at load 40 without it).
	waitFor(t, 20*time.Second, "b runs the loan and a's record says so", func() bool {
		h := viewOf(b, "b").HoldLoans
		if h == nil || len(h.Jobs) != 1 || b.exec.startedCount() != 1 {
			return false
		}
		id = h.Jobs[0].Job
		j, ok := a.daemon().jobs.find(id)
		return ok && j.State == proto.JobRunning
	})
	runClassAndCheckTheLoan(t, ctx, a, b, ws, done)
	kills := 0
	for _, s := range b.exec.signalsTo(id) {
		if s == "KILL" {
			kills++
		}
	}
	if kills < 3 {
		t.Fatalf("KILLs sent to the loan: %d, want 3 (two failed)", kills)
	}
}

// TestHoldLoanHungKillKeepsTheClassFromStarting (review of 2026-12-01,
// finding 1): the loan ignores every KILL. The class's job, admitted with
// the loan's memory counted as given back, never starts beside it: after
// Timing.HoldVictimWait its start fails as busy naming the loan, b lets
// its reservation go, and a places it again (and again) instead of running
// it. Once a KILL works the loan is gone and the class's job runs, with
// the loan gone when it started.
func TestHoldLoanHungKillKeepsTheClassFromStarting(t *testing.T) {
	_, a, b := holdLendPair(t)
	b.exec.failKill.Store(1 << 20)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(90 * time.Second)
	defer cancel()
	done := startLoan(t, ctx, a, ws)
	var loanID string
	waitFor(t, 20*time.Second, "b runs the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		if h == nil || len(h.Jobs) != 1 || b.exec.startedCount() != 1 {
			return false
		}
		loanID = h.Jobs[0].Job
		return true
	})
	class := shSpec(ws, "echo class-ran")
	class.Labels = map[string]string{"class": "ci"}
	classDone := make(chan *cliResult, 1)
	go func() {
		res, err := runCLI(ctx, a.sock(), class, cliOpts{})
		if err != nil {
			t.Errorf("the class's job: %v", err)
		}
		classDone <- res
	}()
	refusal := "1 loan it ended for this job on its held room still runs after"
	waitFor(t, 40*time.Second, "b fails the class's start twice and a places it again", func() bool {
		return b.logs.count("of the held class does not start: b: "+refusal) >= 2
	})
	if n := b.exec.startedCount(); n != 1 {
		t.Fatalf("b started %d commands, want only the loan's: the class's job started beside the hung loan", n)
	}
	if b.logs.count("released reservation of job") < 1 || !strings.Contains(b.logs.all(), "("+loanID+")") {
		t.Fatalf("b's log does not name the loan or let the reservation go:\n%s", b.logs.all())
	}
	// The KILL works again: the loan goes, the class's job runs.
	b.exec.failKill.Store(0)
	var res *cliResult
	select {
	case res = <-classDone:
	case <-ctx.Done():
		t.Fatal("the class's job did not finish")
	}
	if res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("the class's job: %+v", res)
	}
	if alive := b.exec.aliveWhenStarted(res.jobID); slices.Contains(alive, loanID) {
		t.Fatalf("the class's job started on b while the loan still ran: %v", alive)
	}
	// a placed it again after each busy start: three decisions at least.
	if len(res.decisions) < 3 {
		t.Fatalf("the class's job had %d decisions, want ≥ 3: %+v", len(res.decisions), res.decisions)
	}
	named := 0
	for _, n := range res.notices {
		if strings.Contains(n.Message, refusal) && strings.Contains(n.Message, "("+loanID+")") {
			named++
		}
	}
	if named < 2 {
		t.Fatalf("the class's job was not told twice which loan keeps it from starting: %+v", res.notices)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the loan did not finish")
	}
}

// TestHoldEndSurvivesARestart (review R7): b's daemon restarts after it
// told a loan to end for the class but before the loan was gone; the
// restored daemon still knows why, sends KILL again, and the loan's exit
// says it was ended for the class, so a starts it again instead of
// reporting a killed command.
func TestHoldEndSurvivesARestart(t *testing.T) {
	c, a, b := holdLendPair(t)
	b.exec.failKill.Store(1 << 20)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	done := startLoan(t, ctx, a, ws)
	waitFor(t, 20*time.Second, "b runs the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		return h != nil && len(h.Jobs) == 1 && b.exec.startedCount() == 1
	})
	class := shSpec(ws, "echo class-ran")
	class.Labels = map[string]string{"class": "ci"}
	cctx, ccancel := context.WithCancel(ctx)
	go runCLI(cctx, a.sock(), class, cliOpts{})
	waitFor(t, 20*time.Second, "b ends the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		return h != nil && len(h.Jobs) == 1 && !h.Jobs[0].Ending.IsZero()
	})
	// The class's job goes away: after the restart nothing but b's record
	// says the loan is being ended.
	ccancel()
	b.stop()
	b.exec.failKill.Store(0)
	b.start()
	c.waitOnline("a", "b")
	var lr *cliResult
	select {
	case lr = <-done:
	case <-ctx.Done():
		t.Fatal("the loan did not finish")
	}
	if lr == nil || lr.exit == nil || lr.exit.Code != 0 || lr.exit.Node != "a" {
		t.Fatalf("the loan's end: %+v", lr)
	}
	if ns := rerunNotices(lr); len(ns) != 1 || !strings.Contains(ns[0].Message, "b ended it to give the room it holds") {
		t.Fatalf("notices %+v", ns)
	}
	if j := waitJobState(t, a, lr.jobID, proto.JobSucceeded); j.Attempt != 2 || j.Spec.Req.HoldEvicted != 1 {
		t.Fatalf("the loan's record: attempt %d, hold evictions %d", j.Attempt, j.Spec.Req.HoldEvicted)
	}
}

// TestHoldLendingOverARestartWhileTheClassRuns (live, 2026-11-20; the rule
// of 2026-11-27, c441bb4): a job of the class running on b when b's daemon
// restarts is still a job of the class. While one runs the room it does not
// book stays lent, less what one more side of the class would take (SPEC
// §6.12), so b's lending is open and b counts the class's job (HoldInUse),
// which keeps that side's room from loans; after the restart b's record of
// the job keeps its labels, so b counts the same as before the restart and
// the job is no loan (on 3748a41 it was not counted, and b lent the class's
// room). Its scheduler twin: TestHoldLoanNoLendingWhileARestoredClassJobRuns.
// (The rollout head after 306 joins the two branches' rewrites of the stale
// TestHoldLendingStaysClosedOverARestartWhileTheClassRuns: a790119 and
// fb08346.)
func TestHoldLendingOverARestartWhileTheClassRuns(t *testing.T) {
	_, a, b := holdLendPair(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	class := shSpec(ws, "sleep 120") // outlives the restart; the cluster's cleanup ends it
	class.Labels = map[string]string{"class": "ci"}
	go runCLI(ctx, a.sock(), class, cliOpts{})
	counted := proto.Resources{CPUs: 1, Mem: 1 << 30} // the class job's alloc (holdLendPair)
	classRuns := func(n proto.NodeState) bool {
		h := n.HoldLoans
		return n.HoldInUse != nil && *n.HoldInUse == counted && h != nil && h.Open && h.Why == ""
	}
	var id string
	var before proto.Resources
	waitFor(t, 20*time.Second, "the class's job runs on b and b counts it", func() bool {
		v := viewOf(b, "b")
		if b.exec.startedCount() != 1 || !classRuns(v) {
			return false
		}
		before = *v.HoldInUse
		b.exec.mu.Lock()
		id = b.exec.started[0]
		b.exec.mu.Unlock()
		return true
	})
	b.stop()
	b.start()
	// restore holds the job table's lock until the scheduler has each job, so
	// a view read after the table lists the job counts it.
	var own proto.NodeState
	waitFor(t, 20*time.Second, "b restored the class's job", func() bool {
		if b.daemon().target.get(id) == nil {
			return false
		}
		own = viewOf(b, "b")
		return own.HoldInUse != nil
	})
	if *own.HoldInUse != before {
		t.Fatalf("b after its restart counts %+v as booked by the class, before it %+v", *own.HoldInUse, before)
	}
	if h := own.HoldLoans; h == nil || len(h.Jobs) != 0 {
		t.Fatalf("b after its restart takes the class's job for a loan: %+v", h)
	}
	waitFor(t, 20*time.Second, "b counts the restored job as the class's", func() bool { return classRuns(viewOf(b, "b")) })
}

// TestHoldLoansSurviveARestartAndEndForTheClass: a loan running on b when
// b's daemon restarts is still a loan (b's record keeps it): a job of the
// class after the restart is admitted at once and the loan ends and starts
// again on a.
func TestHoldLoansSurviveARestartAndEndForTheClass(t *testing.T) {
	c, a, b := holdLendPair(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	done := startLoan(t, ctx, a, ws)
	var id string
	waitFor(t, 20*time.Second, "b runs the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		if h == nil || len(h.Jobs) != 1 || b.exec.startedCount() != 1 {
			return false
		}
		id = h.Jobs[0].Job
		return true
	})
	b.stop()
	b.start()
	c.waitOnline("a", "b")
	waitFor(t, 20*time.Second, "b restored the loan as a loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		return b.daemon().target.get(id) != nil && h != nil && len(h.Jobs) == 1 && h.Jobs[0].Job == id
	})
	runClassAndCheckTheLoan(t, ctx, a, b, ws, done)
}

// TestWaitedSBecomesTheQueueTime (review F5): what an origin says of how
// long a class job waited is the queue time the target's scheduler judges a
// final loan's yield by; nothing, a negative or a NaN figure says none, and
// an absurd one is bounded (it cannot overflow into the far past).
func TestWaitedSBecomesTheQueueTime(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in   float64
		want time.Time
	}{
		{90, now.Add(-90 * time.Second)},
		{0, time.Time{}},
		{-5, time.Time{}},
		{math.NaN(), time.Time{}},
		{1e10, now.Add(-maxWaitedS * time.Second)},
		{math.Inf(1), now.Add(-maxWaitedS * time.Second)},
	} {
		if got := queuedAtFromWaited(now, c.in); !got.Equal(c.want) {
			t.Errorf("waited_s %v: %v, want %v", c.in, got, c.want)
		}
	}
	if got := waitedSince(now, now.Add(-2*time.Minute)); got != 120 {
		t.Fatalf("waitedSince = %v, want 120", got)
	}
	if got := waitedSince(now, time.Time{}); got != 0 {
		t.Fatalf("waitedSince of no queue time = %v, want 0", got)
	}
}
