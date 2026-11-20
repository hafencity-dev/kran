package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A working tree that this origin cannot scan (its own git state broken)
// fails every start before the command runs. That is the tree's failure,
// not the node's: three such failures in a row do not degrade the node, and
// a job of another tree is placed there at once. On 735fa67 the node was
// degraded for every job of every tree (a reading of 2026-11-20).
func TestScanFailuresOfOneTreeDoNotDegradeTheNode(t *testing.T) {
	_, a, b := twoNodes(t)
	broken := workspaceDir(t, map[string]string{"f": "x"})
	good := workspaceDir(t, map[string]string{"f": "y"})
	a.scanner.mu.Lock()
	a.scanner.failRoot = broken.Root
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		res, err := runCLI(ctx, a.sock(), shSpec(broken, "cat f"), cliOpts{})
		if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "a" {
			t.Fatalf("broken tree, run %d: %v %+v (it falls back here)", i, err, res.exit)
		}
	}
	if ns := viewOf(a, "b"); ns.Status != proto.NodeOnline {
		t.Fatalf("b after three failed scans of one tree: %s (%s), want online", ns.Status, ns.Reason)
	}
	res, err := runCLI(ctx, a.sock(), shSpec(good, "cat f"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("another tree: %v %+v, want it run on b", err, res.exit)
	}
	_ = b
}

// A command that started and exited non-zero is never a failed start,
// however soon it exits: three runs of a command that fails after a moment
// leave the node online and are recorded as the command's own failures.
func TestCommandsThatExitNonZeroAreNotFailedStarts(t *testing.T) {
	_, a, _ := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	for i := 0; i < 3; i++ {
		res, err := runCLI(ctx, a.sock(), shSpec(ws, "sleep 0.2; exit 1"), cliOpts{})
		if err != nil || res.exit == nil || res.exit.Code != 1 || res.exit.Node != "b" || res.exit.Fallback {
			t.Fatalf("run %d: %v %+v", i, err, res.exit)
		}
	}
	if ns := viewOf(a, "b"); ns.Status != proto.NodeOnline {
		t.Fatalf("b after three failing commands: %s (%s)", ns.Status, ns.Reason)
	}
}

// A node degraded for a cause of its own says the cause and the time it is
// tried again in UTC with how long until then (a local clock time without a
// zone was read as an hour by another machine), and the first start that
// works there ends the state at once.
func TestDegradedNodeSaysItsCauseAndAGoodStartEndsIt(t *testing.T) {
	c, a, b := twoNodes(t)
	_ = c
	d := a.daemon()
	for i := 0; i < 3; i++ {
		d.peers.recordFailure("b", errFake("start on b: docker is gone"))
	}
	ns := viewOf(a, "b")
	if ns.Status != proto.NodeDegraded || !strings.Contains(ns.Reason, "the machine's own (last: start on b: docker is gone)") ||
		!strings.Contains(ns.Reason, "Z (in ") {
		t.Fatalf("b: %s (%s)", ns.Status, ns.Reason)
	}
	d.peers.recordSuccess("b")
	if ns := viewOf(a, "b"); ns.Status != proto.NodeOnline {
		t.Fatalf("b after a start that worked: %s (%s)", ns.Status, ns.Reason)
	}
	_ = b
}

type errFake string

func (e errFake) Error() string { return string(e) }
