package daemon

import (
	"errors"
	"strings"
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
