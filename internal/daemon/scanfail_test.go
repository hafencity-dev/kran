package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// A job that may run only elsewhere and whose tree cannot be listed ends
// with kran's own code, and says that its start ran nothing, which workspace,
// how long and how far the listing got.
func TestAGivenUpListingSaysThatNothingRan(t *testing.T) {
	_, a, _ := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	a.scanner.mu.Lock()
	a.scanner.failRoot = ws.Root
	a.scanner.failErr = &workspace.ListError{Root: ws.Root, Dir: ws.Root, Waited: 7 * time.Minute, Silent: 5 * time.Minute, Paths: 41, Limit: 5 * time.Minute}
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "cat f")
	spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra {
		t.Fatalf("%v %+v, want exit 125", err, res.exit)
	}
	for _, want := range []string{"this start never asked b to run the command, so it ran nothing", "workspace " + ws.Root, "gave up after 7m0s", "41 paths listed so far"} {
		if !strings.Contains(res.exit.Reason, want) {
			t.Errorf("reason %q lacks %q", res.exit.Reason, want)
		}
	}
	if res.out() != "" {
		t.Errorf("output %q of a job that did not run", res.out())
	}
}

// A job that kran starts again was started before: a scan that fails then
// says so.
func TestAFailedScanOfARestartSaysThatOnlyThisAttemptDidNotRun(t *testing.T) {
	_, a, b := twoNodes(t)
	b.sched.mu.Lock()
	b.sched.admitBorrows = true
	b.sched.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.evictBorrowers = 1
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	a.scanner.mu.Lock()
	a.scanner.failRoot, a.scanner.failFrom = ws.Root, 2
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := rerunSpec(ws, "echo ran", true)
	spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra {
		t.Fatalf("%v %+v, want exit 125", err, res.exit)
	}
	if !strings.Contains(res.out(), "partial "+res.jobID) {
		t.Fatalf("output %q: attempt 1 ran", res.out())
	}
	r := res.exit.Reason
	if !strings.Contains(r, "this start never asked b to run the command, so it ran nothing (it is attempt 2: an earlier attempt of the job had been started)") {
		t.Fatalf("reason %q", r)
	}
}

// A given-up listing is this machine's disk: no second node scans the same
// tree again. A job that may not run here ends; others are tried here.
func TestAGivenUpListingTriesNoOtherNode(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a := c.nodes["a"]
	for _, name := range []string{"a", "b", "c"} {
		c.nodes[name].real = true
	}
	c.nodes["b"].start()
	c.nodes["c"].start()
	a.start()
	waitFor(t, 10*time.Second, "b and c online in a's real scheduler", func() bool {
		online := 0
		for _, n := range a.daemon().State().Nodes {
			if n.Info.Name != "a" && n.Status == proto.NodeOnline && n.Info.CPUs > 0 {
				online++
			}
		}
		return online == 2
	})
	ws := workspaceDir(t, map[string]string{"f": "x"})
	a.scanner.mu.Lock()
	a.scanner.failRoot = ws.Root
	a.scanner.failErr = &workspace.ListError{Root: ws.Root, Dir: ws.Root, Waited: 20 * time.Minute, Ceiling: true, Limit: 20 * time.Minute}
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "cat f")
	spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra {
		t.Fatalf("%v %+v, want exit 125", err, res.exit)
	}
	if !strings.Contains(res.exit.Reason, "no other machine is tried") {
		t.Errorf("reason %q", res.exit.Reason)
	}
	a.scanner.mu.Lock()
	scans := a.scanner.scans
	a.scanner.mu.Unlock()
	if scans != 1 {
		t.Fatalf("%d scans of a tree this machine could not list, want 1", scans)
	}
}

// The message claims nothing about the job as a whole: a node may know the
// job already runs there, which only admission, after the scan, would say.
func TestAFailedScanClaimsNothingAboutTheJobAsAWhole(t *testing.T) {
	for _, attempt := range []int{0, 1, 2} {
		m := scanFailure(errors.New("broken"), "b", attempt).Error()
		if !strings.Contains(m, "this start never asked b to run the command") || strings.Contains(m, "nothing of the job") {
			t.Errorf("attempt %d: %q", attempt, m)
		}
	}
}
