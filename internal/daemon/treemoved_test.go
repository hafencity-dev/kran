package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/scheduler"
)

// A file that went while it was sent (removed, renamed, or the content an
// earlier scan saw is gone) makes the sync scan again, as a changed file
// does; the rescan says whether it is gone, and the job runs.
func TestRemoteSyncRescansAFileThatWent(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.start()
	a.start()
	c.waitOnline("a", "b")
	ws := workspaceDir(t, map[string]string{"in.txt": "payload\n"})
	a.scanner.mu.Lock()
	a.scanner.goneOpens = 1
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat in.txt"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.exit.Fallback || res.out() != "payload\n" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	a.scanner.mu.Lock()
	scans := a.scanner.scans
	a.scanner.mu.Unlock()
	if scans != 2 {
		t.Fatalf("%d scans, want 2 (one again after the file went)", scans)
	}
}

// A tree that keeps changing while it is sent ends the start after
// syncAttempts scans as the tree's failure, never the node's: the reject
// says what happened and that a run will do, and b counts no failure.
func TestATreeThatKeepsChangingIsTheTreesNotTheNodes(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.start()
	a.start()
	c.waitOnline("a", "b")
	ws := workspaceDir(t, map[string]string{"in.txt": "payload\n"})
	a.scanner.mu.Lock()
	a.scanner.changeOpens = syncAttempts // every scan's send meets a changed file
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	if _, err := runCLI(ctx, a.sock(), shSpec(ws, "cat in.txt"), cliOpts{}); err != nil {
		t.Fatal(err)
	}
	a.scanner.mu.Lock()
	scans := a.scanner.scans
	a.scanner.mu.Unlock()
	if scans != syncAttempts {
		t.Fatalf("%d scans, want %d", scans, syncAttempts)
	}
	s := a.scheduler()
	s.mu.Lock()
	errs := append([]error(nil), s.rejErrs...)
	s.mu.Unlock()
	if len(errs) != 1 {
		t.Fatalf("rejects %v", errs)
	}
	var te *scheduler.TreeError
	if !errors.As(errs[0], &te) || !te.Moved {
		t.Fatalf("reject %T %v, want a TreeError of a tree that moved", errs[0], errs[0])
	}
	if msg := errs[0].Error(); !strings.Contains(msg, "the job's working tree kept changing while it was sent to b (3 scans; the last: ") ||
		!strings.Contains(msg, "nothing ran there and b is fine: run the job again once the tree holds still") {
		t.Fatalf("reject message %q", msg)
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
