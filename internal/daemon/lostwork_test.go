package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/execenv"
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
func twoNodesWith(t *testing.T, tune func(a, b *testNode)) (*cluster, *testNode, *testNode) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	tune(a, b)
	b.start()
	a.start()
	c.waitOnline("a", "b")
	return c, a, b
}

const rerunOnce = `case "$KRAN_JOB_ID" in *-r2) echo second;; *) echo first; sleep 60;; esac`

// A job that had started and is lost for good (its node stayed away longer
// than the lease; the target stopped it) is started again where its caller
// allows reruns: a new attempt, the rerun mark in the output, EndedBy
// "lost", and the result is the second attempt's.
func TestLostJobIsStartedAgainWhereRerunsAreAllowed(t *testing.T) {
	// The origin keeps asking for 1.5 + 0.3 + 3 s: b is back after 2.5 s,
	// before it gives up, and says its job was stopped (lost): only that
	// confirmation lets kran start it again.
	c, a, b := twoNodesWith(t, func(a, b *testNode) { a.timing.LeaseGrace = 3 * time.Second })
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, rerunOnce, true), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() {
					c.net.SetDown("b", true)
					time.AfterFunc(2500*time.Millisecond, func() { c.net.SetDown("b", false) })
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
	mark := strings.Index(out, "kran: attempt 1 ended here: ")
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
	c, a, b := twoNodesWith(t, func(a, b *testNode) { a.timing.LeaseGrace = 3 * time.Second })
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, rerunOnce, false), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() {
					c.net.SetDown("b", true)
					time.AfterFunc(2500*time.Millisecond, func() { c.net.SetDown("b", false) })
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "lease expired") ||
		!strings.Contains(res.exit.Reason, "kran run --rerun-evicted lets kran do that by itself") {
		t.Fatalf("exit %+v", res.exit)
	}
	j := storedJob(t, a, res.jobID)
	if (j.State != proto.JobInfraErr && j.State != proto.JobLost) || j.EndedBy != proto.EndLost || j.Attempt > 1 {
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

// A target that holds the job (a hand-over its origin never heard of: the
// link was down when it said so) and does not answer before the origin's
// give-up point must not see its job started a second time: without the
// target's confirmation that the old attempt is gone there is no rerun.
func TestNoRerunWithoutTheTargetsConfirmation(t *testing.T) {
	c, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), rerunSpec(ws, rerunOnce, true), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() {
					// b holds the job for 20 s (a hand-over mark), a never knew.
					b.exec.HandOver(b.exec.Active())
					c.net.SetDown("b", true)
					time.AfterFunc(4*time.Second, func() { c.net.SetDown("b", false) })
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "did not start it again") {
		t.Fatalf("exit %+v: no answer from b means no rerun", res.exit)
	}
	time.Sleep(2 * time.Second) // b is back: a second start would show now
	b.exec.mu.Lock()
	started := append([]string(nil), b.exec.started...)
	b.exec.mu.Unlock()
	if len(started) != 1 {
		t.Fatalf("started on b: %v, the job ran twice", started)
	}
	if j := storedJob(t, a, res.jobID); j.Attempt > 1 || j.State != proto.JobInfraErr {
		t.Fatalf("job: attempt %d state %s", j.Attempt, j.State)
	}
}

// The hold a node announced lasts until an attach to it succeeded, not
// until a session to it exists.
func TestAwayHoldLastsUntilAnAttachSucceeds(t *testing.T) {
	_, a, _ := twoNodes(t)
	pm := a.daemon().peers
	pm.markAway("b", nil, time.Now().Add(time.Hour))
	if pm.awayUntil("b").IsZero() {
		t.Fatal("the hold ended although no attach succeeded (a session to b exists)")
	}
	pm.clearAway("b")
	if !pm.awayUntil("b").IsZero() {
		t.Fatal("the hold stays after an attach succeeded")
	}
}

// An origin that publishes no lease is a kran older than this one: its jobs
// get the 15 s lease and no hand-over (it gives up after its own lease and
// never says it is coming back); a current origin's jobs get its lease.
func TestJobsOfAnOldOriginKeepTheOldLeaseAndGetNoHandover(t *testing.T) {
	_, a, b := twoNodesWith(t, func(a, b *testNode) { a.omitLeaseInfo = true })
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo hi"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	b.exec.mu.Lock()
	lease, noHandover := b.exec.startLease, b.exec.startNoHandover
	b.exec.mu.Unlock()
	if lease != execenv.LegacyLeaseTTL || !noHandover {
		t.Fatalf("an old origin's job got lease %s, no-handover %v; want %s, true", lease, noHandover, execenv.LegacyLeaseTTL)
	}
}

func TestJobsOfACurrentOriginGetItsLeaseAndHandover(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo hi"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	b.exec.mu.Lock()
	lease, noHandover := b.exec.startLease, b.exec.startNoHandover
	b.exec.mu.Unlock()
	if lease != a.timing.LeaseTTL || noHandover {
		t.Fatalf("a current origin's job got lease %s, no-handover %v; want %s, false", lease, noHandover, a.timing.LeaseTTL)
	}
}

// A setup failure quotes the user's command; its text says nothing of the
// connection, however it reads: a pinned job whose setup failed ends, it
// is not started again and again as if its node were cut off.
func TestSetupFailureQuotingEOFIsNotATransportFailure(t *testing.T) {
	if transportFailure(errors.New("setup `cat <<EOF` failed: broken pipe, connection reset")) {
		t.Fatal("a failure's text must not decide")
	}
	if transportFailure(&treeFailure{fmt.Errorf("sync: %w", &transportError{io.EOF})}) {
		t.Fatal("a tree's own failure is never the transport's")
	}
	if !transportFailure(fmt.Errorf("sync: %w", &transportError{io.EOF})) {
		t.Fatal("a typed transport error is one")
	}
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.endBeforeStart = &proto.Exit{Code: 1, State: proto.JobFailed, Reason: "setup `cat <<EOF` failed: broken pipe"}
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo ran")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	start := time.Now()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code == 0 {
		t.Fatalf("exit %+v", res.exit)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s: the setup failure was waited out as a transport failure", el)
	}
	if n := b.exec.startedCount(); n > 1 {
		t.Fatalf("the setup ran %d times", n)
	}
}

// A peer cannot make a node wait for it longer than a hand-over lasts.
func TestRestartingHoldIsClamped(t *testing.T) {
	_, a, b := twoNodes(t)
	s, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	if err := peerOneShot(ctx, s, proto.PeerNodeRestarting, "", proto.NodeRestarting{HoldMillis: int64(100 * 24 * time.Hour / time.Millisecond)}, nil); err != nil {
		t.Fatal(err)
	}
	until := b.daemon().peers.awayUntil("a")
	if max := time.Now().Add(2*b.timing.HandoverTTL + time.Second); until.IsZero() || until.After(max) {
		t.Fatalf("hold until %v, want at most 2 × HandoverTTL from now", until)
	}
}

// What a target answers a slot.acquire that failed: nothing when its own
// daemon's shutdown cut it (the origin then reads the node as gone and
// places the job again once it is back), slots_busy past SlotWait, and
// no_slot otherwise, also for a cancel while the daemon runs on.
func TestASlotAcquireCutByTheTargetsOwnShutdownGetsNoAnswer(t *testing.T) {
	ts := &targetSide{d: &Daemon{self: "b", t: Timing{SlotWait: time.Minute}}}
	for _, c := range []struct {
		name     string
		err      error
		stopping bool
		code     string
		answer   bool
	}{
		{"its own shutdown", context.Canceled, true, "", false},
		{"its own shutdown, wrapped", fmt.Errorf("acquire: %w", context.Canceled), true, "", false},
		{"the origin's stream closed", context.Canceled, false, codeNoSlot, true},
		{"all slots busy", context.DeadlineExceeded, false, codeSlotsBusy, true},
		{"all slots busy while stopping", context.DeadlineExceeded, true, codeSlotsBusy, true},
		{"a broken slot", errors.New("mkdir: permission denied"), true, codeNoSlot, true},
		{"a slot taken out of use", fmt.Errorf("clearing slot: %w", execenv.ErrSlotUnusable), false, codeSlotsBusy, true},
	} {
		code, msg, answer := ts.slotAcquireAnswer(c.err, c.stopping)
		if answer != c.answer || code != c.code || answer != (msg != "") {
			t.Errorf("%s: code %q msg %q answer %v, want code %q answer %v", c.name, code, msg, answer, c.code, c.answer)
		}
	}
}
