package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// syncCluster is a and b with b as the remote target, and a tree.
func syncCluster(t *testing.T, files map[string]string) (*testNode, *testNode, proto.Workspace) {
	t.Helper()
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.start()
	a.start()
	c.waitOnline("a", "b")
	return a, b, workspaceDir(t, files)
}

func scansOf(a *testNode) int {
	a.scanner.mu.Lock()
	defer a.scanner.mu.Unlock()
	return a.scanner.scans
}

func noFailures(t *testing.T, a *testNode, node string) {
	t.Helper()
	if p := a.daemon().peers.get(node); p != nil {
		p.mu.Lock()
		f := p.failures
		p.mu.Unlock()
		if f != 0 {
			t.Fatalf("%s counted %d failures", node, f)
		}
	}
}

// A rescan that sees new content is what the job runs on: the manifest
// sent and committed is the rescan's (review F-2).
func TestARescanOfNewContentIsWhatTheJobRunsOn(t *testing.T) {
	a, _, ws := syncCluster(t, map[string]string{"in.txt": "old\n"})
	a.scanner.mu.Lock()
	a.scanner.changeOpens = 1
	a.scanner.onChange = func() { os.WriteFile(filepath.Join(ws.Root, "in.txt"), []byte("new content\n"), 0o644) }
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat in.txt"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "new content\n" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	if n := scansOf(a); n != 2 {
		t.Fatalf("%d scans, want 2", n)
	}
}

// Bytes that do not hash to the blob while they are sent (a file
// rewritten while it is read) end that attempt as a changed file: a scan
// again, never a failure of the target (review F-3).
func TestAFileReadAsOtherBytesIsScannedAgainNotTheNodes(t *testing.T) {
	a, _, ws := syncCluster(t, map[string]string{"in.txt": "payload\n"})
	a.scanner.mu.Lock()
	a.scanner.badReadOpens = 1
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat in.txt"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "payload\n" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	if n := scansOf(a); n != 2 {
		t.Fatalf("%d scans, want 2", n)
	}
	noFailures(t, a, "b")
}

// A file one rescan leaves out and the next lists again (an unlink then a
// create: an editor's save, `go build -o`) is not gone: the job runs with
// it, and nothing is named (review F-4).
func TestAFileAbsentInOneScanIsNotTakenForGone(t *testing.T) {
	a, _, ws := syncCluster(t, map[string]string{"in.txt": "payload\n", "tool.bin": "binary\n"})
	a.scanner.mu.Lock()
	a.scanner.changeOpens = 1
	a.scanner.hide = map[int][]string{2: {"tool.bin"}}
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat tool.bin"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "binary\n" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	if n := scansOf(a); n != 3 {
		t.Fatalf("%d scans, want 3", n)
	}
	for _, n := range res.notices {
		if strings.Contains(n.Message, "sent without") {
			t.Fatalf("named: %+v", n)
		}
	}
}

// A file absent in two scans in a row is gone: the job runs without it,
// and its first line names it (review F-4).
func TestAFileGoneInTwoScansIsLeftOutAndNamed(t *testing.T) {
	a, _, ws := syncCluster(t, map[string]string{"in.txt": "payload\n", "old.log": "log\n"})
	a.scanner.mu.Lock()
	a.scanner.changeOpens = 1
	a.scanner.hide = map[int][]string{2: {"old.log"}, 3: {"old.log"}}
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "ls"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || strings.Contains(res.out(), "old.log") || !strings.Contains(res.out(), "in.txt") {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	named := false
	for _, n := range res.notices {
		named = named || n.Message == "sent without 1 file that went while the tree was scanned: old.log"
	}
	if !named {
		t.Fatalf("notices %+v", res.notices)
	}
	said := false
	for _, ph := range res.phases {
		said = said || ph.Message == "files changed or went while sending; scanning again"
	}
	if !said {
		t.Fatalf("phases %+v", res.phases)
	}
}

// A tree that loses another file at the last scan still moves: the start
// ends as the tree's (review F-4).
func TestATreeThatKeepsLosingFilesEndsAsTheTrees(t *testing.T) {
	a, _, ws := syncCluster(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	a.scanner.mu.Lock()
	a.scanner.changeOpens = 1
	a.scanner.hide = map[int][]string{2: {"a.txt"}, 3: {"b.txt"}}
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	if _, err := runCLI(ctx, a.sock(), shSpec(ws, "ls"), cliOpts{}); err != nil {
		t.Fatal(err)
	}
	if n := scansOf(a); n != syncAttempts {
		t.Fatalf("%d scans, want %d", n, syncAttempts)
	}
	s := a.scheduler()
	s.mu.Lock()
	errs := append([]error(nil), s.rejErrs...)
	s.mu.Unlock()
	var te *scheduler.TreeError
	if len(errs) != 1 || !errors.As(errs[0], &te) || !te.Moved || !strings.Contains(errs[0].Error(), "b.txt went from one scan to the next") {
		t.Fatalf("rejects %v", errs)
	}
	noFailures(t, a, "b")
}

// The end of a job no node can place is stored before its CLI is told,
// so `kran jobs` right after a failed `kran run` sees it (review F-1).
func TestAnUnplaceableJobsEndIsStoredBeforeItsCLIIsTold(t *testing.T) {
	_, a, b := realCluster(t)
	b.exec.mu.Lock()
	b.exec.startErr = errors.New("runtime broken")
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	var mu sync.Mutex
	var atError []proto.JobState
	hook := func(id string, ft proto.FrameType) {
		if ft != proto.FrameError {
			return
		}
		j, err := a.store.GetJob(context.Background(), id)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			atError = append(atError, "not stored")
			return
		}
		atError = append(atError, j.State)
	}
	a.daemon().onFrame.Store(&hook)
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo fell back")
	spec.Req.Node = "b"
	if _, err := runCLI(ctx, a.sock(), spec, cliOpts{}); err == nil {
		t.Fatal("the pinned job did not end with an error")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(atError) != 1 || atError[0] != proto.JobCanceled {
		t.Fatalf("stored state when the CLI was told: %v, want [%s]", atError, proto.JobCanceled)
	}
}
