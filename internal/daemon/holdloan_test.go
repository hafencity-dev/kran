package daemon

import (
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
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.real = true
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
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()

	// The first attempt (on b) waits; the second finishes at once.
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
	waitFor(t, 20*time.Second, "b runs the loan", func() bool {
		h := viewOf(b, "b").HoldLoans
		return h != nil && len(h.Jobs) == 1 && b.exec.startedCount() == 1
	})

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
	if j.Attempt != 2 || j.Spec.Req.HoldEvicted != 1 || j.Spec.Req.Firm || len(j.Evicted) != 1 {
		t.Fatalf("the loan's record: attempt %d, hold evictions %d, firm %v, evicted %q", j.Attempt, j.Spec.Req.HoldEvicted, j.Spec.Req.Firm, j.Evicted)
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
}
