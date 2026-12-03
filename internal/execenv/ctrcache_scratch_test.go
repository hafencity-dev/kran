package execenv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// scratchFixture writes a file and gives it and every folder of rel below
// the home's top level the time at (folders get theirs after the file, so
// making it does not move them).
func scratchFixture(t *testing.T, cache, rel string, size int, at time.Time) {
	t.Helper()
	cacheFixture(t, cache, rel, size, at)
	for d := filepath.Dir(filepath.Join(cache, rel)); d != filepath.Join(cache, "home") && d != cache; d = filepath.Dir(d) {
		if err := os.Chtimes(d, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

// The full pass removes a job's scratch folder at the top of the shared
// home once nothing in it changed for a day, whatever the budget, and
// counts it; it keeps one changed within the day, `go` (on kran's PATH),
// one with .kran-keep, one of another owner (root's mount points), and
// every dot entry (review of the design, 2026-12-03: a review's mutation
// run left 1.2 GB there). A live pass removes none.
func TestTrimRemovesJobScratchFromTheSharedHome(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	setup := func(t *testing.T) string {
		base := t.TempDir()
		cache := filepath.Join(base, "cache")
		t.Cleanup(func() { removeAllForce(base) })
		cacheFixture(t, cache, cacheLockFile, 0, now)
		scratchFixture(t, cache, "home/rv-lrb-old/m/a.bin", 3<<20, now.Add(-25*time.Hour))
		scratchFixture(t, cache, "home/kw-mut-new/x", 1<<20, now.Add(-23*time.Hour))
		scratchFixture(t, cache, "home/go/bin/tool", 1<<20, now.Add(-30*day))
		scratchFixture(t, cache, "home/handoff/data", 1<<20, now.Add(-30*day))
		scratchFixture(t, cache, "home/handoff/"+scratchKeepFile, 0, now.Add(-30*day))
		scratchFixture(t, cache, "home/.lokalaise/sidecar-test/blob", 1<<20, now.Add(-30*day))
		scratchFixture(t, cache, "home/.bash_history", 1<<10, now.Add(-30*day))
		for _, d := range []string{"home/rv-lrb-old", "home/kw-mut-new", "home/go", "home/handoff", "home/.lokalaise"} {
			at := now.Add(-30 * day)
			switch d {
			case "home/rv-lrb-old":
				at = now.Add(-25 * time.Hour)
			case "home/kw-mut-new":
				at = now.Add(-23 * time.Hour)
			}
			os.Chtimes(filepath.Join(cache, d), at, at)
		}
		return cache
	}
	opts := func(cache string) cacheTrimOpts {
		return cacheTrimOpts{Cache: cache, Budget: 100 * gib, Floor: 1 << 20, Reserve: 1 << 20, Recent: time.Hour,
			Now: func() time.Time { return now }, DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
	}
	kept := []string{"home/kw-mut-new/x", "home/go/bin/tool", "home/handoff/data", "home/.lokalaise/sidecar-test/blob", "home/.bash_history"}

	t.Run("full pass", func(t *testing.T) {
		cache := setup(t)
		rep, err := trimCaches(context.Background(), opts(cache))
		if err != nil || rep.ScratchRemoved != 1 || rep.ScratchBytes < 3<<20 || rep.Reclaimed < 3<<20 || rep.Removed != 0 {
			t.Fatalf("%+v %v", rep, err)
		}
		if exists(filepath.Join(cache, "home/rv-lrb-old")) {
			t.Error("the day-old scratch folder was kept")
		}
		for _, k := range kept {
			if !exists(filepath.Join(cache, k)) {
				t.Errorf("%s was removed", k)
			}
		}
	})

	t.Run("another owner", func(t *testing.T) {
		cache := setup(t)
		o := opts(cache)
		o.JobUID = uint32(os.Getuid()) + 1 // the folder is not the jobs' user's
		rep, err := trimCaches(context.Background(), o)
		if err != nil || rep.ScratchRemoved != 0 || !exists(filepath.Join(cache, "home/rv-lrb-old/m/a.bin")) {
			t.Fatalf("%+v %v", rep, err)
		}
	})

	t.Run("live pass", func(t *testing.T) {
		cache := setup(t)
		o := opts(cache)
		o.Live = true
		rep, err := trimCaches(context.Background(), o)
		if err != nil || rep.ScratchRemoved != 0 || !exists(filepath.Join(cache, "home/rv-lrb-old/m/a.bin")) {
			t.Fatalf("a live pass removed scratch: %+v %v", rep, err)
		}
	})

	t.Run("a change deep inside keeps it", func(t *testing.T) {
		cache := setup(t)
		scratchFixture(t, cache, "home/rv-lrb-old/m/new.log", 10, now.Add(-time.Hour))
		os.Chtimes(filepath.Join(cache, "home/rv-lrb-old"), now.Add(-25*time.Hour), now.Add(-25*time.Hour))
		rep, err := trimCaches(context.Background(), opts(cache))
		if err != nil || rep.ScratchRemoved != 0 || !exists(filepath.Join(cache, "home/rv-lrb-old/m/a.bin")) {
			t.Fatalf("%+v %v", rep, err)
		}
	})
}

// The rule's words: the top-level entries kran puts on a job's PATH, from
// ctrPathFor, not a list of names.
func TestHomeOnPathComesFromTheJobsPath(t *testing.T) {
	if !homeOnPath["go"] || !homeOnPath[".local"] || len(homeOnPath) != 2 {
		t.Fatalf("homeOnPath %v", homeOnPath)
	}
	for parts, want := range map[[3]string]bool{
		{"home", "rv-lrb-m5Gwi2", "x"}: true,
		{"home", "go", "bin"}:          false,
		{"home", ".cache", "x"}:        false,
		{"gomod", "x", "y"}:            false,
	} {
		if got := homeScratch(parts[:]); got != want {
			t.Errorf("%v: %v, want %v", parts, got, want)
		}
	}
}
