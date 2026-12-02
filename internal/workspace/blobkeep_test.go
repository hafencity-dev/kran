package workspace

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Several jobs from one working tree scan one after the other and each
// sends its own manifest. A later scan must not take the blobs of an
// earlier one that is still being sent (2026-12-02: four jobs from one
// tree, three ended "open blob …: file does not exist"): a scan that does
// not list a file (another job's sync rules, or the file went) leaves it
// openable for the earlier job, and a file that changed between the two
// scans says so, which the sync answers with a scan again.
func TestALaterScanKeepsTheBlobsOfAnEarlierOne(t *testing.T) {
	ctx := context.Background()
	root := newRepo(t)
	writeFile(t, root, "main.go", "package main")
	writeFile(t, root, "out/result.txt", "first result")
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-qm", "init")
	ws, err := Detect(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	s := testScanner(t)
	if _, err := s.Scan(ctx, ws, nil, nil); err != nil { // job A: everything
		t.Fatal(err)
	}
	if _, err := s.Scan(ctx, ws, nil, []string{"out/"}); err != nil { // job B: its rules leave out/ out
		t.Fatal(err)
	}
	rc, _, err := s.Open(sha("first result"))
	if err != nil {
		t.Fatalf("job A's blob after job B's scan: %v", err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "first result" {
		t.Fatalf("read %q", b)
	}

	// The file changes, job C scans: A's blob of it is known and says it
	// changed, so A scans again instead of failing on "does not exist".
	writeFile(t, root, "out/result.txt", "second result, longer")
	if _, err := s.Scan(ctx, ws, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Open(sha("first result")); !errors.Is(err, ErrBlobChanged) || !BlobMoved(err) {
		t.Fatalf("a changed file: %v, want ErrBlobChanged", err)
	}
	// The file goes: gone since the scan, also a reason to scan again.
	os.Remove(filepath.Join(root, "out/result.txt"))
	if _, _, err := s.Open(sha("second result, longer")); !errors.Is(err, ErrBlobGone) || !BlobMoved(err) {
		t.Fatalf("a removed file: %v, want ErrBlobGone", err)
	}
}

// What the last blobScansKept scans of a root saw stays openable; older
// stays forgotten (the scanner's memory is bounded).
func TestTheBlobsOfOldScansAreForgotten(t *testing.T) {
	ctx := context.Background()
	root := newRepo(t)
	writeFile(t, root, "main.go", "package main")
	writeFile(t, root, "old.txt", "only in the first scan")
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-qm", "init")
	ws, err := Detect(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	s := testScanner(t)
	if _, err := s.Scan(ctx, ws, nil, nil); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < blobScansKept; i++ {
		if _, err := s.Scan(ctx, ws, nil, []string{"old.txt"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Open(sha("only in the first scan")); err != nil {
		t.Fatalf("within the last %d scans: %v", blobScansKept, err)
	}
	if _, err := s.Scan(ctx, ws, nil, []string{"old.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Open(sha("only in the first scan")); !errors.Is(err, ErrBlobGone) {
		t.Fatalf("after %d more scans: %v, want ErrBlobGone", blobScansKept, err)
	}
}

// A file every scan sees stays openable however many scans there are
// (review F-7): each scan refreshes what it saw.
func TestABlobEveryScanSeesStaysOpenable(t *testing.T) {
	ctx := context.Background()
	root := newRepo(t)
	writeFile(t, root, "main.go", "package main")
	runGit(t, root, "add", "main.go")
	runGit(t, root, "commit", "-qm", "init")
	ws, err := Detect(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	s := testScanner(t)
	for i := 0; i < 3*blobScansKept; i++ {
		if _, err := s.Scan(ctx, ws, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	rc, _, err := s.Open(sha("package main"))
	if err != nil {
		t.Fatalf("after %d scans: %v", 3*blobScansKept, err)
	}
	rc.Close()
}

// A tree not scanned for a day (a removed worktree) is forgotten at the
// next scan of any tree (review F-5).
func TestATreeNotScannedForADayIsForgotten(t *testing.T) {
	ctx := context.Background()
	trees := map[string]proto.Workspace{}
	for _, name := range []string{"one", "two"} {
		root := newRepo(t)
		writeFile(t, root, "main.go", "package "+name)
		runGit(t, root, "add", "main.go")
		runGit(t, root, "commit", "-qm", "init")
		ws, err := Detect(ctx, root)
		if err != nil {
			t.Fatal(err)
		}
		trees[name] = ws
	}
	s := testScanner(t)
	clock := time.Now().Add(time.Hour)
	s.now = func() time.Time { return clock }
	if _, err := s.Scan(ctx, trees["one"], nil, nil); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(blobRootIdle)
	if _, err := s.Scan(ctx, trees["two"], nil, nil); err != nil {
		t.Fatal(err)
	}
	if rc, _, err := s.Open(sha("package one")); err != nil {
		t.Fatalf("a day after its scan, not more: %v", err)
	} else {
		rc.Close()
	}
	clock = clock.Add(time.Second)
	if _, err := s.Scan(ctx, trees["two"], nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Open(sha("package one")); !errors.Is(err, ErrBlobGone) {
		t.Fatalf("more than a day after its scan: %v, want ErrBlobGone", err)
	}
	s.mu.Lock()
	_, kept := s.last[trees["one"].Root]
	s.mu.Unlock()
	if kept {
		t.Fatal("the tree is still remembered")
	}
}
