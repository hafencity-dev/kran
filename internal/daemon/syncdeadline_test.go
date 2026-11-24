package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// A sync step that runs out its own deadline on a node with a saturated
// disk (measured 2026-11-24: slot.commit and slot.diff of three jobs pinned
// to mariuspc) is a busy node, never a broken one (SPEC §6.7).

func syncDeadlineCluster(t *testing.T, stalls int, wait time.Duration) (*cluster, *testNode, *testNode) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	a.timing.PrestartTimeout = 300 * time.Millisecond
	a.timing.SyncRetryWait = wait
	b.exec.commitStalls = stalls
	b.start()
	a.start()
	c.waitOnline("a", "b")
	return c, a, b
}

// (a) the first two commits hit their deadline, the third succeeds: the
// pinned job runs and gets its own exit.
func TestPinnedJobRetriesAfterSyncDeadline(t *testing.T) {
	_, a, b := syncDeadlineCluster(t, 2, 20*time.Second)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "exit 7")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 7 || res.exit.Node != "b" {
		t.Fatalf("exit %+v", res.exit)
	}
	if b.exec.commitCalls != 3 {
		t.Fatalf("commits %d, want 3", b.exec.commitCalls)
	}
	if p := a.daemon().peers.get("b"); p != nil {
		p.mu.Lock()
		f := p.failures
		p.mu.Unlock()
		if f != 0 {
			t.Fatalf("b counted %d failures", f)
		}
	}
}

// (b) it keeps hitting the deadline: after the bound it ends as today, and
// the reason names the attempts.
func TestPinnedJobGivesUpAfterSyncDeadlineBound(t *testing.T) {
	_, a, _ := syncDeadlineCluster(t, 1000, 1500*time.Millisecond)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo no")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if res != nil && res.exit != nil {
		if res.exit.Code != proto.ExitInfra {
			t.Fatalf("exit %+v", res.exit)
		}
		msg += res.exit.Reason
	}
	if !strings.Contains(msg, "gave up after") || !strings.Contains(msg, "attempts") || !strings.Contains(msg, "sync") {
		t.Fatalf("err %v exit %+v", err, res.exit)
	}
}

// (c) an unpinned job whose sync on b hits the deadline is placed on c, and
// b is not marked failed.
func TestUnpinnedJobGoesElsewhereAfterSyncDeadline(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cn := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	a.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		for _, n := range []string{"b", "c"} {
			if s, ok := nodes[n]; ok && s.Status == proto.NodeOnline && !rejected[n] {
				return scheduler.Placement{Node: n, Runtime: proto.RuntimeNative, Reason: "test"}, "", true
			}
		}
		return scheduler.Placement{Reason: "fallback", Fallback: true}, "", true
	}
	a.timing.PrestartTimeout = 300 * time.Millisecond
	b.exec.commitStalls = 1000
	cn.start()
	b.start()
	a.start()
	c.waitOnline("a", "b")
	c.waitOnline("a", "c")
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "exit 4"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 4 || res.exit.Node != "c" {
		t.Fatalf("exit %+v", res.exit)
	}
	if p := a.daemon().peers.get("b"); p != nil {
		p.mu.Lock()
		f := p.failures
		p.mu.Unlock()
		if f != 0 {
			t.Fatalf("b counted %d failures", f)
		}
	}
}

// (d) a sync failure that is no deadline fails as today.
func TestNonDeadlineSyncFailureStillFails(t *testing.T) {
	_, a, b := syncDeadlineCluster(t, 0, 20*time.Second)
	b.exec.mu.Lock()
	b.exec.putBlobErr = errors.New("no space left on device")
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo no")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	start := time.Now()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if el := time.Since(start); el > 8*time.Second {
		t.Fatalf("took %s: waited as for a deadline", el)
	}
	if err == nil && (res.exit == nil || res.exit.Code != proto.ExitInfra) {
		t.Fatalf("exit %+v", res.exit)
	}
	if err != nil && strings.Contains(err.Error(), "gave up after") {
		t.Fatalf("err %v", err)
	}
}

func peerFailures(t *testing.T, n *testNode, peer string) int {
	t.Helper()
	p := n.daemon().peers.get(peer)
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failures
}

// A commit on the node that does not stop when the origin's deadline closes
// the stream (the host path's commitLocal ignores its context): the retry
// finds the reservation canceled but still there. It answers busy, and the
// job runs once the commit has ended; nothing counts against the node.
func TestCommitOutlivingItsDeadlineDoesNotFailTheRetry(t *testing.T) {
	_, a, b := syncDeadlineCluster(t, 1, 20*time.Second)
	b.exec.mu.Lock()
	b.exec.commitHold = 1500 * time.Millisecond
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "exit 7")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 7 || res.exit.Node != "b" {
		t.Fatalf("exit %+v", res.exit)
	}
	if f := peerFailures(t, a, "b"); f != 0 {
		t.Fatalf("b counted %d failures", f)
	}
}

// What a start waited for is forgotten when the job is started again.
func TestStartWaitsResetWhenTheJobStartsAgain(t *testing.T) {
	w := startWaits{transportSince: time.Now(), transportFails: 3, stepSpent: time.Minute, stepFails: 4}
	w.reset()
	if !w.transportSince.IsZero() || w.transportFails != 0 || w.stepSpent != 0 || w.stepFails != 0 {
		t.Fatalf("%+v", w)
	}
}

// The bound counts the steps and the pauses, not the time the job sat
// queued between two starts (behind the node's I/O gate): two deadlines
// 3 s apart stay within a 1.5 s bound.
func TestSyncDeadlineBoundIgnoresTimeQueued(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	var mu sync.Mutex
	var first time.Time
	a.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if !first.IsZero() && time.Since(first) < 3*time.Second {
			return scheduler.Placement{}, "waiting: b's I/O gate is closed", false
		}
		if rejected["b"] {
			return scheduler.Placement{Reason: "fallback", Fallback: true}, "", true
		}
		if first.IsZero() {
			first = time.Now()
		}
		return scheduler.Placement{Node: "b", Runtime: proto.RuntimeNative, Reason: "test"}, "", true
	}
	a.timing.PrestartTimeout = 300 * time.Millisecond
	a.timing.SyncRetryWait = 1500 * time.Millisecond
	b.exec.commitStalls = 2
	b.start()
	a.start()
	c.waitOnline("a", "b")
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "exit 3")
	spec.Req.Node = "b"
	spec.NoFallback = true
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 3 {
		t.Fatalf("exit %+v", res.exit)
	}
}

// A call whose context runs out is the context's deadline, never the
// stream's own timeout (a transport failure) racing it.
func TestCallDeadlineIsTypedAsDeadline(t *testing.T) {
	_, a, _ := twoNodes(t)
	s, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatal(err)
	}
	deadlines := 0
	for i := 0; i < 3000; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Microsecond)
		err := peerOneShot(ctx, s, proto.PeerSlotRelease, "nojob", nil, nil)
		cancel()
		if err == nil {
			continue
		}
		if errors.Is(err, context.DeadlineExceeded) {
			deadlines++
		}
		if transportFailure(err) {
			t.Fatalf("call %d: a deadline typed as a transport failure: %v", i, err)
		}
	}
	if deadlines == 0 {
		t.Skip("no call ran out its deadline here")
	}
}
