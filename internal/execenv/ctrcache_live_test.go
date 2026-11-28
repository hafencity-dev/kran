package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Tests of the live pass's safety against a running Go command (SPEC §6.2,
// "while jobs run"): the review of the first version found each of them.

func liveTestOpts(cache, tools string, now func() time.Time) cacheTrimOpts {
	return cacheTrimOpts{Cache: cache, Tools: tools, Budget: 1 << 20, Floor: 1 << 20, Reserve: 1 << 20, Recent: time.Hour, Live: true,
		Now: now, DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
}

func liveDirs(t *testing.T) (cache, tools string) {
	base := t.TempDir()
	t.Cleanup(func() { removeAllForce(base) })
	return filepath.Join(base, "cache"), filepath.Join(base, "tools")
}

// An entry that was cold at the scan and that a running go build uses
// before the live pass reaches it is not deleted (the build would fail
// with "could not import ...: no such file or directory").
func TestLivePassKeepsAnEntryGoUsedAfterTheScan(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	cacheFixture(t, cache, cacheLockFile, 0, now)
	var files []string
	for i := 0; i < 8; i++ {
		rel := fmt.Sprintf("go-build/%02x/e-d", i)
		cacheFixture(t, cache, rel, 1<<20, now.Add(-3*time.Hour).Add(time.Duration(i)*time.Second))
		files = append(files, filepath.Join(cache, rel))
	}
	touched := false
	old := afterTrimRemove
	afterTrimRemove = func() {
		if touched {
			return
		}
		touched = true
		n := time.Now()
		for _, f := range files {
			os.Chtimes(f, n, n) // a running go build hits every entry still there
		}
	}
	t.Cleanup(func() { afterTrimRemove = old })
	rep, err := trimCaches(context.Background(), liveTestOpts(cache, tools, time.Now))
	if err != nil || rep.Removed != 1 {
		t.Fatalf("%+v %v: want only the entry deleted before the hit", rep, err)
	}
	for _, f := range files[1:] {
		if !exists(f) {
			t.Errorf("%s was deleted after Go used it", f)
		}
	}
}

// A live plan that resumes judges by liveRecent, not by the CLI's one
// hour, and by the running jobs' cutoff: a file whose newest time is 70
// minutes old, or newer than the cutoff, stays; a colder one goes.
func TestResumedLivePlanKeepsTwoHoursAndTheJobCutoff(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "go-build/aa/recent", 1<<20, now.Add(-70*time.Minute))
	cacheFixture(t, cache, "go-build/ab/afterjob", 1<<20, now.Add(-3*time.Hour)) // newer than the cutoff
	cacheFixture(t, cache, "go-build/ac/cold", 1<<20, now.Add(-6*time.Hour))
	o := liveTestOpts(cache, tools, time.Now)
	o.Cutoff = now.Add(-4 * time.Hour)
	var entries []planEntry
	for _, rel := range []string{"go-build/aa/recent", "go-build/ab/afterjob", "go-build/ac/cold"} {
		// The plan's own times are old, so only the look at the file decides.
		entries = append(entries, planEntry{Path: filepath.Join(cache, rel), Root: cache, Size: 1 << 20, Last: now.Add(-8 * time.Hour)})
	}
	saveTrimPlan(o, &trimPlan{Made: now.Add(-10 * time.Minute), Cache: cache, Tools: tools, Live: true, Used: 1 << 30, Target: 0, Entries: entries})
	scans := 0
	old := onCacheScan
	onCacheScan = func(root string) {
		if root == cache {
			scans++
		}
	}
	t.Cleanup(func() { onCacheScan = old })
	rep, err := trimCaches(context.Background(), o)
	if err != nil || scans != 0 || rep.Removed != 1 {
		t.Fatalf("%+v %v (scans %d): want a resume that deletes only the cold file", rep, err, scans)
	}
	if !exists(filepath.Join(cache, "go-build/aa/recent")) || !exists(filepath.Join(cache, "go-build/ab/afterjob")) || exists(filepath.Join(cache, "go-build/ac/cold")) {
		t.Error("a resumed live pass did not keep two hours and the job cutoff")
	}
}

// --live with nobody holding the lock stays a live pass: it takes only the
// shared lock, deletes nothing but cold GOCACHE files and runs no tool
// pruning. (Between a job's tracking and its kran-init's flock the lock
// is free.)
func TestCacheTrimLiveWithTheLockFreeStaysLive(t *testing.T) {
	cache, tools := liveDirs(t)
	old := time.Now().Add(-3 * time.Hour)
	cacheFixture(t, cache, cacheLockFile, 0, time.Now())
	cacheFixture(t, cache, "go-build/aa/cold", 4<<20, old)
	cacheFixture(t, cache, "go-build/bb/jobcold", 4<<20, old.Add(-time.Hour))
	cacheFixture(t, cache, "gomod/example.com/m@v1.0.0/go.mod", 4<<20, old.Add(-9*24*time.Hour))
	cacheFixture(t, cache, "npm/_cacache/index", 4<<20, old.Add(-9*24*time.Hour))
	cacheFixture(t, tools, "mise/installs/node/20.1.0/bin/node", 4<<20, old.Add(-9*24*time.Hour))
	exclusiveBlocked := 0
	oldHook := afterTrimRemove
	afterTrimRemove = func() {
		f, err := os.Open(filepath.Join(cache, cacheLockFile))
		if err != nil {
			return
		}
		defer f.Close()
		if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
			exclusiveBlocked++ // the pass holds the lock shared
		}
	}
	t.Cleanup(func() { afterTrimRemove = oldHook })
	var out, errb bytes.Buffer
	// The cutoff keeps "aa/cold" (newer than the job's start less an hour).
	cutoff := old.Add(-30 * time.Minute).Unix()
	code := cacheTrimCLI([]string{"--cache", cache, "--tools", tools, "--budget", "1", "--reserve", "1", "--floor", "1", "--live", "--cutoff", fmt.Sprint(cutoff)}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	if exists(filepath.Join(cache, "go-build/bb/jobcold")) || !exists(filepath.Join(cache, "go-build/aa/cold")) {
		t.Error("the live pass did not delete exactly the file older than the cutoff")
	}
	for _, kept := range []string{"gomod/example.com/m@v1.0.0/go.mod", "npm/_cacache/index"} {
		if !exists(filepath.Join(cache, kept)) {
			t.Errorf("a --live pass with the lock free removed %s (a full pass)", kept)
		}
	}
	if !exists(filepath.Join(tools, "mise/installs/node/20.1.0")) {
		t.Error("a --live pass with the lock free removed a mise install")
	}
	if exclusiveBlocked == 0 {
		t.Error("a --live pass did not hold the shared lock while it deleted")
	}
	if !exists(filepath.Join(cache, cacheLivePlanFile)) && exists(filepath.Join(cache, cachePlanFile)) {
		t.Error("a --live pass wrote a full pass's plan file")
	}
}

// A cached executable (<hash>-d, Go 1.24+) is one unit: the directory's
// own mtime says it was used, and the fuzz corpus is never trimmed.
func TestLivePassKeepsAUsedCachedExecutableAndTheFuzzCache(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "go-build/ab/h-d/sqlc", 8<<20, now.Add(-5*time.Hour)) // built long ago
	os.Chtimes(filepath.Join(cache, "go-build/ab/h-d"), now, now)                // used just now: Go marks the directory
	cacheFixture(t, cache, "go-build/cc/cold-d/tool", 4<<20, now.Add(-5*time.Hour))
	os.Chtimes(filepath.Join(cache, "go-build/cc/cold-d"), now.Add(-5*time.Hour), now.Add(-5*time.Hour))
	cacheFixture(t, cache, "go-build/fuzz/example.com/p/FuzzX/0123", 4<<20, now.Add(-9*24*time.Hour))
	_, units, err := scanCaches(liveTestOpts(cache, tools, time.Now))
	if err != nil {
		t.Fatal(err)
	}
	u := units[filepath.Join(cache, "go-build/ab/h-d")]
	if u == nil || u.size < 8<<20 || time.Since(u.last) > time.Minute {
		t.Fatalf("a cached executable is not one unit by its directory's mtime: %+v", u)
	}
	if units[filepath.Join(cache, "go-build/fuzz")] != nil || len(units) != 2 {
		t.Errorf("the fuzz cache is a unit: %d units", len(units))
	}
	rep, err := trimCaches(context.Background(), liveTestOpts(cache, tools, time.Now))
	if err != nil || rep.Removed != 1 {
		t.Fatalf("%+v %v", rep, err)
	}
	if !exists(filepath.Join(cache, "go-build/ab/h-d/sqlc")) || !exists(filepath.Join(cache, "go-build/fuzz/example.com/p/FuzzX/0123")) {
		t.Error("a used cached executable or the fuzz corpus was deleted")
	}
	if exists(filepath.Join(cache, "go-build/cc/cold-d")) {
		t.Error("a cold cached executable was kept")
	}
}

// A kill between writing a plan and renaming it leaves .tmp- files in the
// cache root; a pass removes them by their exact name once they are old.
func TestTrimRemovesStalePlanTmpFiles(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	cacheFixture(t, cache, cacheLockFile, 0, now)
	old := now.Add(-2 * time.Hour)
	stale := []string{".kran-trim-plan.json.tmp-0a1b2c3d", ".kran-live-trim-progress.json.tmp-ffffffff"}
	keep := []string{".kran-trim-plan.json.tmp-0a1b2c3e", "go-build/aa/.kran-trim-plan.json.tmp-0a1b2c3d", ".kran-trim-plan.json.tmp-XYZ", "notes.tmp-0a1b2c3d", ".kran-trim-plan.json.tmp-0a1b2c3d4"}
	for _, f := range append(append([]string{}, stale...), keep...) {
		at := old
		if f == keep[0] {
			at = now // young: a pass may be writing it
		}
		cacheFixture(t, cache, f, 10, at)
	}
	for _, o := range []cacheTrimOpts{liveTestOpts(cache, tools, time.Now), func() cacheTrimOpts { o := liveTestOpts(cache, tools, time.Now); o.Live = false; return o }()} {
		if _, err := trimCaches(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range stale {
		if exists(filepath.Join(cache, f)) {
			t.Errorf("%s was left", f)
		}
	}
	for _, f := range keep {
		if !exists(filepath.Join(cache, f)) {
			t.Errorf("%s was removed", f)
		}
	}
}

// A plan is read from a volume jobs write: an entry that is not a unit a
// scan would make of it (outside the root, a whole directory the trim
// never deletes, a mise flag the root does not match) is skipped.
func TestResumeSkipsPlanEntriesThatAreNotUnits(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	old := now.Add(-9 * 24 * time.Hour)
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "home/work/keep.txt", 1<<20, old)
	cacheFixture(t, cache, "cargo/bin/tool", 1<<20, old)
	cacheFixture(t, cache, "go-build/fuzz/x/corpus", 1<<20, old)
	cacheFixture(t, cache, "npm/_cacache/index", 1<<20, old)
	outside := filepath.Join(filepath.Dir(cache), "outside")
	cacheFixture(t, filepath.Dir(cache), "outside/file", 1<<20, old)
	o := liveTestOpts(cache, tools, time.Now)
	o.Live = false
	var entries []planEntry
	for _, p := range []string{filepath.Join(cache, "home/work"), filepath.Join(cache, "cargo"), filepath.Join(cache, "go-build/fuzz"),
		filepath.Join(cache, "go-build"), cache, outside, filepath.Join(cache, "x", "..", "home", "work")} {
		entries = append(entries, planEntry{Path: p, Root: cache, Size: 1 << 20, Last: old})
	}
	entries = append(entries, planEntry{Path: filepath.Join(cache, "npm/_cacache"), Root: cache, Size: 1 << 20, Last: old, Mise: true},
		planEntry{Path: filepath.Join(cache, "npm/_cacache"), Root: outside, Size: 1 << 20, Last: old},
		planEntry{Path: filepath.Join(cache, "npm/_cacache"), Root: cache, Size: 1 << 20, Last: old})
	saveTrimPlan(o, &trimPlan{Made: now.Add(-time.Minute), Cache: cache, Tools: tools, Used: 1 << 30, Target: 0, Entries: entries})
	rep, err := trimCaches(context.Background(), o)
	if err != nil || rep.Removed != 1 {
		t.Fatalf("%+v %v: want only the valid npm entry", rep, err)
	}
	for _, p := range []string{"home/work/keep.txt", "cargo/bin/tool", "go-build/fuzz/x/corpus"} {
		if !exists(filepath.Join(cache, p)) {
			t.Errorf("a plan entry that is no unit took %s", p)
		}
	}
	if !exists(filepath.Join(outside, "file")) {
		t.Error("a plan entry outside the cache root was deleted")
	}
	if exists(filepath.Join(cache, "npm/_cacache")) {
		t.Error("the valid entry was not deleted")
	}
}

// The daemon's cutoff: the oldest running container job's start less an
// hour; none without a container job.
func TestLiveCutoffIsTheOldestJobStartLessAnHour(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	if c := m.liveCutoff(); !c.IsZero() {
		t.Fatalf("a cutoff without jobs: %v", c)
	}
	now := m.now()
	m.jobsMu.Lock()
	m.jobs["new"] = &jobState{id: "new", spec: superSpec{Docker: &dockerStep{}}, done: make(chan struct{}), started: now.Add(-10 * time.Minute)}
	m.jobs["old"] = &jobState{id: "old", spec: superSpec{Docker: &dockerStep{}}, done: make(chan struct{}), started: now.Add(-5 * time.Hour)}
	m.jobs["native"] = &jobState{id: "native", done: make(chan struct{}), started: now.Add(-9 * time.Hour)}
	m.jobs["ended"] = &jobState{id: "ended", spec: superSpec{Docker: &dockerStep{}}, done: func() chan struct{} { c := make(chan struct{}); close(c); return c }(), started: now.Add(-9 * time.Hour)}
	m.jobsMu.Unlock()
	if got, want := m.liveCutoff(), now.Add(-6*time.Hour-cacheClockMargin); !got.Equal(want) {
		t.Errorf("cutoff %v, want %v (oldest start less an hour and the clock margin)", got, want)
	}
	m.jobsMu.Lock()
	for id := range m.jobs {
		delete(m.jobs, id)
	}
	m.jobsMu.Unlock()
}
