package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExplainCountsAndTimesTheStepsOfAScan(t *testing.T) {
	ctx := context.Background()
	root := newRepo(t)
	writeFile(t, root, ".gitignore", "out/\n")
	writeFile(t, root, "a/b/tracked.txt", "x")
	writeFile(t, root, "new.txt", "y")
	writeFile(t, root, ".env", "secret")
	writeFile(t, root, "out/ship/file", "z")
	if err := os.Symlink("new.txt", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", ".gitignore", "a")
	ws, err := Detect(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var step time.Duration
	now := func() time.Time { step += time.Second; clock = clock.Add(step); return clock }
	x, err := explain(ctx, &scanner{list: newListRunner()}, now, ws, []string{"out/ship"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// .env is listed and never kept; out/ship/file comes by sync.include.
	want := Explanation{List: 2 * time.Second, Include: 3 * time.Second, Stat: 4 * time.Second,
		Listed: 5, Included: 1, Files: 4, Links: 1, Dirs: 4}
	if x != want {
		t.Fatalf("%+v\nwant %+v", x, want)
	}
}
