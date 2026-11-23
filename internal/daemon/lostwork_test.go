package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// A daemon restart or upgrade, on the target or on the origin, never loses
// a running or queued job (SPEC §6.2): on 2026-11-23 a restart of mariuspc
// that took 71 s ended two running jobs of 72 and 85 minutes ("lost contact
// with mariuspc for 20s; its lease expired"), and a WSL restart two more;
// a swap of macbook-main's daemon while a job synced ended a --remote job
// "and no other node can run it".

// A target daemon that stops on purpose and is back after longer than the
// lease: its supervisors wait for it (the hand-over mark), its origin waits
// for it (node.restarting), and the job's kran run gets the real exit.
func TestTargetStoppedGracefullyLongerThanTheLeaseKeepsTheJob(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	gate := filepath.Join(t.TempDir(), "gate")
	script, want := gatedCounterScript(30, 5, gate)
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	back := make(chan struct{})
	res, err := runCLI(ctx, a.sock(), shSpec(ws, script), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && reachedLine(r, p, "5") {
				once.Do(func() {
					go func() {
						b.stop()
						// Three leases without a daemon on b.
						time.Sleep(3 * a.timing.LeaseTTL)
						b.start()
						os.WriteFile(gate, nil, 0o600)
						close(back)
					}()
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	<-back
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("exit %+v, want the job's own exit 0 on b", res.exit)
	}
	if res.out() != want {
		t.Fatalf("output across the target restart:\n%q\nwant\n%q", res.out(), want)
	}
	if j := storedJob(t, a, res.jobID); j.State != proto.JobSucceeded || j.Attempt > 1 {
		t.Fatalf("job %+v: it must be the first attempt's result", j)
	}
}

// An origin daemon that stops on purpose and is back after longer than the
// lease: the target holds the leases of its jobs (it was told), and the job
// goes on after the origin's restart; its kran run reconnects and gets the
// exit.
func TestOriginStoppedGracefullyLongerThanTheLeaseKeepsTheRemoteJob(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	gate := filepath.Join(t.TempDir(), "gate")
	script, want := gatedCounterScript(30, 5, gate)
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	res := &cliResult{}
	var once sync.Once
	err := runCLIInto(ctx, a.sock(), shSpec(ws, script), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && reachedLine(r, p, "5") {
				once.Do(func() { go a.stop() })
			}
			return nil
		}}, res)
	if err == nil {
		t.Fatal("session survived the daemon stop")
	}
	waitFor(t, 10*time.Second, "origin stopped", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.cancel == nil
	})
	// Three leases without a daemon on a.
	time.Sleep(3 * a.timing.LeaseTTL)
	if len(b.exec.Active()) != 1 {
		t.Fatalf("b's job did not survive the origin's absence: active %v", b.exec.Active())
	}
	a.start()
	os.WriteFile(gate, nil, 0o600)
	err = runCLIInto(ctx, a.sock(), proto.JobSpec{}, cliOpts{reattach: &proto.Reattach{JobID: res.jobID, Offset: res.offset}}, res)
	if err != nil {
		t.Fatal(err)
	}
	if res.out() != want || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("out %q exit %+v", res.out(), res.exit)
	}
}

// The second attempt has the job's ID with an -r2 suffix (the fake executor
// does not apply the job's environment, so KRAN_ATTEMPT is not there).
const rerunOnce = `case "$KRAN_JOB_ID" in *-r2) echo second;; *) echo first; sleep 60;; esac`

// A job that had started and is lost for good (its node stayed away longer
// than the lease; the target stopped it) is started again where its caller
// allows reruns: a new attempt, the rerun mark in the output, EndedBy
// "lost", and the result is the second attempt's.
func TestLostJobIsStartedAgainWhereRerunsAreAllowed(t *testing.T) {
	c, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, rerunOnce, true), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() {
					c.net.SetDown("b", true)
					time.AfterFunc(4*time.Second, func() { c.net.SetDown("b", false) })
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("exit %+v, want the second attempt's exit 0", res.exit)
	}
	out := res.out()
	mark := strings.Index(out, "kran: attempt 1 ended here: lost contact with b")
	if !strings.HasPrefix(out, "first\n") || mark < 0 || !strings.HasSuffix(out, "second\n") {
		t.Fatalf("output %q: want attempt 1's line, the rerun mark, attempt 2's line", out)
	}
	j := storedJob(t, a, res.jobID)
	if j.Attempt != 2 || len(j.EvictedBy) != 1 || j.EvictedBy[0] != proto.EndLost || j.State != proto.JobSucceeded {
		t.Fatalf("job: attempt %d evicted_by %v state %s", j.Attempt, j.EvictedBy, j.State)
	}
	// Attempt 1 was surely stopped on b before attempt 2 started there.
	b.exec.mu.Lock()
	started := append([]string(nil), b.exec.started...)
	b.exec.mu.Unlock()
	if len(started) != 2 || started[1] != res.jobID+"-r2" {
		t.Fatalf("started on b: %v", started)
	}
	if ns := rerunNotices(res); len(ns) != 1 || !strings.Contains(ns[0].Message, "attempt 2 starts") {
		t.Fatalf("rerun notices %+v", ns)
	}
}

// Without the caller's opt-in the lost job ends as kran's, with the hint.
func TestLostJobWithoutOptInEndsWithTheHint(t *testing.T) {
	c, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, rerunOnce, false), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() { c.net.SetDown("b", true) })
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "lost contact with b") ||
		!strings.Contains(res.exit.Reason, "kran run --rerun-evicted lets kran do that by itself") {
		t.Fatalf("exit %+v", res.exit)
	}
	j := storedJob(t, a, res.jobID)
	if j.State != proto.JobInfraErr || j.EndedBy != proto.EndLost || j.Attempt > 1 {
		t.Fatalf("job: %s ended_by %q attempt %d", j.State, j.EndedBy, j.Attempt)
	}
	waitFor(t, 5*time.Second, "job gone on b", func() bool { return len(b.exec.Active()) == 0 })
}

// A job pinned to a node (--remote, --no-fallback) whose start fails on
// the transport before its command ran, because the node restarts, is
// queued again and runs once the node is back; it does not end "and no
// other node can run it".
func TestPinnedJobWhoseSyncIsCutByANodeRestartRunsOnceTheNodeIsBack(t *testing.T) {
	_, a, b := twoNodes(t)
	gate := make(chan struct{})
	b.exec.mu.Lock()
	b.exec.acquireGate = gate
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo ran")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	go func() {
		waitFor(t, 10*time.Second, "b's slot acquire in flight", func() bool {
			b.exec.mu.Lock()
			defer b.exec.mu.Unlock()
			return b.exec.acquireTries > 0
		})
		b.stop()
		close(gate)
		time.Sleep(a.timing.LeaseTTL)
		b.exec.mu.Lock()
		b.exec.acquireGate = nil
		b.exec.mu.Unlock()
		b.start()
	}()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "ran\n" {
		t.Fatalf("exit %+v out %q: the job must run on b once b is back", res.exit, res.out())
	}
}

// With the longer lease a stream outage of more than twice the old lease
// (15 s; scaled here: 0.4 s) is survived: the job reattaches and its kran
// run gets the real exit, not "lost contact" (2026-11-23: mariuspc's link
// dropped for 48 s and two jobs of 93 and 22 minutes were lost).
func TestStreamOutageLongerThanTheOldLeaseReattaches(t *testing.T) {
	c, a, _ := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	script, want := counterScript(60, "0.05")
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), shSpec(ws, script), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && reachedLine(r, p, "3") {
				once.Do(func() {
					c.net.SetDown("a", true)
					time.AfterFunc(900*time.Millisecond, func() { c.net.SetDown("a", false) })
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.out() != want || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("out %q exit %+v", res.out(), res.exit)
	}
}
