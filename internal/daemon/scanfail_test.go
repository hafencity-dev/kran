package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// A job that may run only elsewhere and whose tree cannot be listed ends
// with kran's own code, and says that nothing of it ran, which workspace,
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
	for _, want := range []string{"nothing of the job ran", "workspace " + ws.Root, "gave up after 7m0s", "41 paths listed so far"} {
		if !strings.Contains(res.exit.Reason, want) {
			t.Errorf("reason %q lacks %q", res.exit.Reason, want)
		}
	}
	if res.out() != "" {
		t.Errorf("output %q of a job that did not run", res.out())
	}
}

// A job that kran starts again was started before: a scan that fails then
// must not say that nothing of the job ran.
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
	if !strings.Contains(r, "nothing of attempt 2 ran (an earlier attempt of the job had been started)") || strings.Contains(r, "nothing of the job ran") {
		t.Fatalf("reason %q", r)
	}
}
