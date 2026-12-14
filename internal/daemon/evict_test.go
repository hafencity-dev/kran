package daemon

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// SPEC §6.1 step 8, §6.3: a borrower that kran's own lending ends starts
// again by itself where its caller allows: queued again in front, its kran
// run attached, one notice saying so, booked firmly at its ask (so it never
// borrows again), at most twice; otherwise the exit says kran ended it for
// memory (exit 125), never a failed command.

func rerunSpec(ws proto.Workspace, script string, rerun bool) proto.JobSpec {
	s := shSpec(ws, script)
	s.Req.RerunEvicted = rerun
	return s
}

func rerunNotices(res *cliResult) []proto.Notice {
	res.mu.Lock()
	defer res.mu.Unlock()
	var out []proto.Notice
	for _, n := range res.notices {
		if n.Kind == noticeRerun {
			out = append(out, n)
		}
	}
	return out
}

// An evicted borrower on a target starts again there under its attempt's
// own ID, booked firmly, as no borrower; its output follows the first
// attempt's on the same stream and its exit is its own.
func TestEvictedBorrowerStartsAgain(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrows = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, `echo "ran $KRAN_JOB_ID"`, true), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("%v %+v", err, res.exit)
	}
	id := res.jobID
	out := res.out()
	if !strings.Contains(out, "partial "+id+"\n") || !strings.Contains(out, "ran "+id+"-r2\n") {
		t.Fatalf("output %q: want attempt 1's partial line, then attempt 2's", out)
	}
	// The restart is marked on stdout too, between the attempts (review A,
	// N3): a captured stdout shows where attempt 1 ended.
	mark := strings.Index(out, "kran: attempt 1 ended here: b ran short of memory other jobs had lent it")
	if mark < strings.Index(out, "partial "+id) || mark > strings.Index(out, "ran "+id+"-r2") {
		t.Fatalf("output %q: want the restart marked between the attempts", out)
	}
	ns := rerunNotices(res)
	if len(ns) != 1 || !strings.Contains(ns[0].Message, "attempt 2 starts, never on borrowed memory") ||
		!strings.Contains(ns[0].Message, "kran's lending, not the command") {
		t.Fatalf("rerun notices %+v", ns)
	}
	if len(res.decisions) != 2 {
		t.Fatalf("decisions %+v, want one per attempt", res.decisions)
	}
	b.exec.mu.Lock()
	started := append([]string(nil), b.exec.started...)
	borrower := b.exec.startBorrower
	b.exec.mu.Unlock()
	if len(started) != 2 || started[0] != id || started[1] != id+"-r2" || borrower {
		t.Fatalf("started on b %v (the last as a borrower: %v), want %s then %s-r2, no borrower", started, borrower, id, id)
	}
	b.sched.mu.Lock()
	adm := append([]proto.Requirements(nil), b.sched.admitted...)
	b.sched.mu.Unlock()
	if len(adm) != 2 || !adm[0].RerunEvicted || adm[0].Firm || adm[1].RerunEvicted || !adm[1].Firm {
		t.Fatalf("admissions on b %+v: the first may borrow, the second is firm and may not", adm)
	}
	// b counts the eviction, and a sees it in b's status (review A, N6).
	waitFor(t, 10*time.Second, "b's evictions today at a", func() bool { return viewOf(a, "b").EvictedToday == 1 })
	if n := viewOf(b, "b").EvictedToday; n != 1 {
		t.Fatalf("b counts %d evictions today, want 1", n)
	}
	j := waitJobState(t, a, id, proto.JobSucceeded)
	if j.Attempt != 2 || len(j.Evicted) != 1 || !j.Spec.Req.Firm || !strings.Contains(j.Evicted[0], "borrowed") ||
		!reflect.DeepEqual(j.EvictedBy, []string{proto.EndLending}) || j.EndedBy != "" {
		t.Fatalf("job record: attempt %d, evicted %q by %q, ended by %q, firm %v", j.Attempt, j.Evicted, j.EvictedBy, j.EndedBy, j.Spec.Req.Firm)
	}
	// The origin's estimator is told, once: the job's curve family is
	// careful for a while (SPEC §6.3, by age).
	a.est.mu.Lock()
	told := append([]string(nil), a.est.evicted...)
	a.est.mu.Unlock()
	if len(told) != 1 || told[0] != id {
		t.Fatalf("estimator told of lending ends %v, want [%s]", told, id)
	}
}

// The job's exit is the exit of the attempt that finished, never the
// evicted one's: a second attempt that fails ends kran run with its own
// code and state, and the evicted first attempt (code 137, Evicted)
// contributes neither a 0 nor its own code (SPEC §6.3, Exit codes).
func TestEvictedThenFailingRerunExitsWithTheRerunsCode(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrows = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, `echo "ran $KRAN_JOB_ID"; echo FAIL; exit 3`, true), cliOpts{})
	if err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res)
	}
	id := res.jobID
	if x := res.exit; x.Code != 3 || x.State != proto.JobFailed || x.Evicted || x.Node != "b" {
		t.Fatalf("exit %+v, want the second attempt's code 3, failed, not evicted", x)
	}
	out := res.out()
	if !strings.Contains(out, "partial "+id+"\n") || !strings.HasSuffix(out, "ran "+id+"-r2\nFAIL\n") {
		t.Fatalf("output %q: want attempt 1's partial line, the second attempt's output last", out)
	}
	if ns := rerunNotices(res); len(ns) != 1 {
		t.Fatalf("rerun notices %+v, want 1", ns)
	}
	j := waitJobState(t, a, id, proto.JobFailed)
	if j.Attempt != 2 || j.ExitCode == nil || *j.ExitCode != 3 || len(j.Evicted) != 1 {
		t.Fatalf("job record: attempt %d, exit %v, evicted %q", j.Attempt, j.ExitCode, j.Evicted)
	}
}

// At most two restarts: a job its node keeps placing on lent memory (an
// older node's admission, which does not ask) and the kernel keeps ending
// is started three times, then ends as kran's (125) with the reason.
func TestEvictionRestartsAtMostTwice(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrowsAll = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 10
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, "echo never", true), cliOpts{})
	if err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res)
	}
	x := res.exit
	if x.Code != proto.ExitInfra || x.State != proto.JobInfraErr || !x.Evicted ||
		!strings.Contains(x.Reason, "kran ended the job, not the command") || !strings.Contains(x.Reason, "started 3 times") {
		t.Fatalf("exit %+v", x)
	}
	if ns := rerunNotices(res); len(ns) != proto.MaxEvictionRestarts {
		t.Fatalf("rerun notices %+v, want %d", ns, proto.MaxEvictionRestarts)
	}
	b.exec.mu.Lock()
	n := len(b.exec.started)
	b.exec.mu.Unlock()
	if n != 1+proto.MaxEvictionRestarts {
		t.Fatalf("started %d times, want %d", n, 1+proto.MaxEvictionRestarts)
	}
}

// A job whose caller does not allow a restart is never placed on lent
// memory by a node of this version; one an older node placed there anyway
// and the kernel ended is not started again, and its exit says plainly that
// kran ended it for memory, not that the command failed.
func TestEvictedJobThatMayNotRestartEndsForMemory(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrowsAll = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, "echo never", false), cliOpts{})
	if err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res)
	}
	if x := res.exit; x.Code != proto.ExitInfra || x.State != proto.JobInfraErr ||
		!strings.Contains(x.Reason, "kran ended the job, not the command") || !strings.Contains(x.Reason, "--rerun-evicted") {
		t.Fatalf("exit %+v", x)
	}
	if ns := rerunNotices(res); len(ns) != 0 {
		t.Fatalf("rerun notices %+v", ns)
	}
	b.exec.mu.Lock()
	n := len(b.exec.started)
	b.exec.mu.Unlock()
	if n != 1 {
		t.Fatalf("started %d times, want once", n)
	}
}

// A local job (the CLI runs it) that kran's lending ended starts again the
// same way: the daemon answers the CLI's evicted exit with the notice and a
// new decision instead of recording it.
func TestEvictedLocalJobStartsAgain(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		return scheduler.Placement{Reason: "local", Borrows: job.Spec.MayBorrow()}, "", true
	}
	n.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res := &cliResult{evictLocal: 1}
	if err := runCLIInto(ctx, n.sock(), rerunSpec(ws, "echo here", true), cliOpts{}, res); err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if ns := rerunNotices(res); len(ns) != 1 || !strings.Contains(ns[0].Message, "attempt 2 starts") {
		t.Fatalf("rerun notices %+v", ns)
	}
	if len(res.decisions) != 2 || res.decisions[0].Envelope == nil || !res.decisions[0].Envelope.Borrower ||
		res.decisions[1].Envelope == nil || res.decisions[1].Envelope.Borrower {
		t.Fatalf("decisions %+v: a borrower first, then not", res.decisions)
	}
	if out := res.out(); strings.Count(out, "here\n") != 2 {
		t.Fatalf("output %q: both attempts ran", out)
	}
	j := waitJobState(t, n, res.jobID, proto.JobSucceeded)
	if j.Attempt != 2 || !j.Spec.Req.Firm {
		t.Fatalf("job record: attempt %d, firm %v", j.Attempt, j.Spec.Req.Firm)
	}
}

// waitJobState waits (bounded, by polling the record, not by timing a
// result) until the node's record of the job is in state s, and returns it.
func waitJobState(t *testing.T, n *testNode, id string, s proto.JobState) proto.Job {
	t.Helper()
	var j proto.Job
	for i := 0; i < 500; i++ {
		var ok bool
		if j, ok = n.daemon().jobs.find(id); ok && j.State == s {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("job %s: state %s, want %s", id, j.State, s)
	return j
}

// A caller whose stdout a program reads asks for the restart to be marked on
// stderr only (kran run --rerun-mark stderr); the restarted attempt's
// command learns its attempt from KRAN_ATTEMPT (review A, N3).
func TestRerunMarkStderrOnlyAndAttemptEnv(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrows = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := rerunSpec(ws, "echo done", true)
	spec.RerunMark = proto.RerunMarkStderr
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if out := res.out(); strings.Contains(out, "kran:") {
		t.Fatalf("stdout %q: the restart must be marked on stderr only", out)
	}
	if ns := rerunNotices(res); len(ns) != 1 {
		t.Fatalf("rerun notices %+v", ns)
	}
	d := a.daemon()
	e := &jobEntry{d: d, id: "j", job: proto.Job{Attempt: 2}}
	if env := d.localEnvelope(e, scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}}); env.Env["KRAN_ATTEMPT"] != "2" {
		t.Fatalf("local envelope env %v, want KRAN_ATTEMPT=2", env.Env)
	}
}

// A job the machine's out-of-memory killer ended below its own cap (no
// borrower: Exit.RuntimeOOM, SPEC §6.8) starts again like a lending end
// where its caller allows, and its words say the machine ran out, not that
// it ran on lent memory; one that may not start again ends as kran's.
func TestRuntimeOOMJobStartsAgain(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.runtimeOOM = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, `echo "ran $KRAN_JOB_ID"`, true), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("%v %+v", err, res.exit)
	}
	ns := rerunNotices(res)
	if len(ns) != 1 || !strings.Contains(ns[0].Message, "b ran out of memory as a whole and its kernel took this job") ||
		strings.Contains(ns[0].Message, "lent") || !strings.Contains(ns[0].Message, "attempt 2 starts") {
		t.Fatalf("rerun notices %+v", ns)
	}
	if out := res.out(); !strings.Contains(out, "kran: attempt 1 ended here: b ran out of memory as a whole") || !strings.Contains(out, "ran "+res.jobID+"-r2") {
		t.Fatalf("output %q", out)
	}
	j := waitJobState(t, a, res.jobID, proto.JobSucceeded)
	if j.Attempt != 2 || !j.Spec.Req.Firm || len(j.Evicted) != 1 || !strings.Contains(j.Evicted[0], "ran out of memory as a whole") ||
		!reflect.DeepEqual(j.EvictedBy, []string{proto.EndRuntimeOOM}) {
		t.Fatalf("job record: attempt %d, firm %v, evicted %q by %q", j.Attempt, j.Spec.Req.Firm, j.Evicted, j.EvictedBy)
	}
	// b counts it as the machine running out, not as a lending end.
	waitFor(t, 10*time.Second, "b's machine-OOM ends at a", func() bool { return viewOf(a, "b").RuntimeOOMToday == 1 })
	if v := viewOf(b, "b"); v.EvictedToday != 0 || v.RuntimeOOMToday != 1 {
		t.Fatalf("b counts %d lending ends and %d machine-OOM ends, want 0 and 1", v.EvictedToday, v.RuntimeOOMToday)
	}

	b.exec.mu.Lock()
	b.exec.runtimeOOM = 1
	b.exec.mu.Unlock()
	res, err = runCLI(ctx, a.sock(), rerunSpec(ws, `echo never`, false), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "b ran out of memory as a whole") ||
		strings.Contains(res.exit.Reason, "lent") {
		t.Fatalf("a job that may not start again: %v %+v", err, res.exit)
	}

	// A native job without a cap is started again once, not twice (review
	// G1): the second such end is kran's, and says to give it a cap.
	b.exec.mu.Lock()
	b.exec.runtimeOOM = 2
	b.exec.mu.Unlock()
	res, err = runCLI(ctx, a.sock(), rerunSpec(ws, `echo third`, true), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "it was started 2 times, the most kran does for a job without a cap of its own; give it one with --mem") {
		t.Fatalf("a cap-less native job ended twice: %v %+v", err, res.exit)
	}
	if ns := rerunNotices(res); len(ns) != 1 {
		t.Fatalf("restarts %+v, want one", ns)
	}
	if j := waitJobState(t, a, res.jobID, proto.JobInfraErr); j.EndedBy != proto.EndRuntimeOOM || !reflect.DeepEqual(j.EvictedBy, []string{proto.EndRuntimeOOM}) {
		t.Fatalf("job record: ended by %q, evicted by %q", j.EndedBy, j.EvictedBy)
	}
}

// A job that hit its own memory cap is the command's need, not kran's end:
// it is not started again, its record says own_cap, and its machine counts
// it apart from lending and machine-OOM ends (review, records).
func TestOwnCapEndIsCountedApart(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.ownCap = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, `echo never`, true), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 137 || !strings.Contains(res.exit.Reason, "hit its 4 GiB memory cap") {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if ns := rerunNotices(res); len(ns) != 0 {
		t.Fatalf("restarted at its own cap: %+v", ns)
	}
	if j := waitJobState(t, a, res.jobID, proto.JobFailed); j.EndedBy != proto.EndOwnCap || len(j.EvictedBy) != 0 {
		t.Fatalf("job record: ended by %q, evicted by %q", j.EndedBy, j.EvictedBy)
	}
	waitFor(t, 10*time.Second, "b's own-cap ends at a", func() bool { return viewOf(a, "b").OwnCapToday == 1 })
	if v := viewOf(b, "b"); v.EvictedToday != 0 || v.RuntimeOOMToday != 0 || v.OwnCapToday != 1 {
		t.Fatalf("b counts lending %d, machine-OOM %d, own cap %d; want 0, 0, 1", v.EvictedToday, v.RuntimeOOMToday, v.OwnCapToday)
	}
}
