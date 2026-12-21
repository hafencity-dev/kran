package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"bytes"
	"encoding/json"
	"github.com/hafencity-dev/kran/internal/proto"
	"golang.org/x/sys/unix"
)

func TestCacheUnitDepth(t *testing.T) {
	for _, tc := range []struct {
		tools bool
		path  string
		want  string // the unit, "" = never deleted
	}{
		{false, "go-build/ab/abcdef-d", "go-build/ab/abcdef-d"},
		{false, "go-build/trim.txt", ""},
		{false, "gomod/github.com/x/y@v1.2.3/go.mod", "gomod/github.com/x/y@v1.2.3"},
		{false, "gomod/golang.org/x/sys@v0.1.0", "gomod/golang.org/x/sys@v0.1.0"},
		{false, "gomod/cache/download/github.com/x/y/@v/v1.2.3.zip", "gomod/cache/download/github.com/x/y/@v/v1.2.3.zip"},
		{false, "gomod/cache/download/github.com/x/y/@v/list", ""},
		{false, "gomod/cache/download/github.com/x/y/@v/v1.2.3.lock", ""},
		{false, "gomod/cache/vcs/0123abcd/HEAD", "gomod/cache/vcs/0123abcd"},
		{false, "pnpm-store/v10/files/00/abc", "pnpm-store/v10"},
		{false, "npm/_cacache/index-v5/x", "npm/_cacache"},
		{false, "uv/archive-v0/x", "uv"},
		{false, "pip/http/x", "pip"},
		{false, "mise/node/x.tar.gz", "mise/node"},
		{false, "cargo/bin/cargo-nextest", ""},
		{false, "cargo/registry/cache/index.crates.io-1/serde-1.0.0.crate", "cargo/registry/cache/index.crates.io-1/serde-1.0.0.crate"},
		{false, "cargo/registry/src/index.crates.io-1/serde-1.0.0/src/lib.rs", "cargo/registry/src/index.crates.io-1/serde-1.0.0"},
		{false, "cargo/git/checkouts/foo-123/abc/file", "cargo/git/checkouts/foo-123"},
		{false, "home/.cache/ms-playwright/chromium-1/chrome", "home/.cache/ms-playwright"},
		{false, "home/.npm/_cacache/x", "home/.npm/_cacache"},
		{false, "home/.gitconfig", ""},
		{false, "home/.ssh/known_hosts", ""},
		{false, "home/project/notes.txt", ""},
		{false, "mise-state/x", ""},
		{false, ".kran-lock", ""},
		{false, "somethingelse/x", ""},
		{true, "mise/installs/node/24.8.0/bin/node", "mise/installs/node/24.8.0"},
		{true, "mise/installs/node/24", "mise/installs/node/24"},
		{true, "mise/downloads/go/1.25.1/go.tar.gz", "mise/downloads/go/1.25.1"},
		{true, "mise/shims/node", ""},
		{true, "bin/kran-sync", ""},
	} {
		parts := strings.Split(tc.path, "/")
		d := cacheUnitDepth(tc.tools, parts)
		got := ""
		if d > 0 {
			got = strings.Join(parts[:d], "/")
		}
		if got != tc.want {
			t.Errorf("%s (tools=%v): unit %q, want %q", tc.path, tc.tools, got, tc.want)
		}
	}
}

// cacheFixture writes a file of size bytes last used at t.
func cacheFixture(tb testing.TB, root, rel string, size int, at time.Time) {
	tb.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		tb.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		tb.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestTrimCaches(t *testing.T) {
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	setup := func(t *testing.T) (string, string) {
		base := t.TempDir()
		cache, tools := filepath.Join(base, "cache"), filepath.Join(base, "tools")
		cacheFixture(t, cache, cacheLockFile, 0, now)
		cacheFixture(t, cache, "go-build/aa/old-d", 1<<20, now.Add(-9*day))
		cacheFixture(t, cache, "go-build/bb/new-d", 1<<20, now.Add(-time.Minute))
		cacheFixture(t, cache, "npm/_cacache/index", 1<<20, now.Add(-5*day))
		cacheFixture(t, cache, "home/.gitconfig", 1<<20, now.Add(-30*day)) // never a cache
		cacheFixture(t, cache, "home/.cache/pw/chrome", 1<<20, now.Add(-3*day))
		cacheFixture(t, cache, "gomod/example.com/m@v1.0.0/go.mod", 1<<20, now.Add(-8*day))
		// Go makes extracted modules read-only.
		os.Chmod(filepath.Join(cache, "gomod/example.com/m@v1.0.0"), 0o555)
		cacheFixture(t, tools, "mise/installs/node/20.1.0/bin/node", 1<<20, now.Add(-7*day))
		cacheFixture(t, tools, "mise/installs/node/24.8.0/bin/node", 1<<20, now.Add(-2*time.Minute))
		os.Symlink("20.1.0", filepath.Join(tools, "mise/installs/node/20"))
		os.Symlink("24.8.0", filepath.Join(tools, "mise/installs/node/24"))
		// A trim interrupted earlier left its trash.
		cacheFixture(t, cache, cacheTrashDir+"/abc/x", 1<<20, now)
		t.Cleanup(func() { removeAllForce(base) })
		return cache, tools
	}
	disk := func(free, total int64) func(string) (int64, int64, error) {
		return func(string) (int64, int64, error) { return free, total, nil }
	}
	opts := func(cache, tools string, budget int64, free int64) cacheTrimOpts {
		return cacheTrimOpts{Cache: cache, Tools: tools, Budget: budget, Floor: 10 * gib, Recent: time.Hour,
			Now: func() time.Time { return now }, DiskSpace: disk(free, 100*gib)}
	}

	t.Run("under-budget", func(t *testing.T) {
		cache, tools := setup(t)
		pruned := false
		o := opts(cache, tools, 100<<20, 50*gib)
		o.Prune = func(context.Context, string, string) { pruned = true }
		rep, err := trimCaches(context.Background(), o)
		if err != nil || rep.Removed != 0 || pruned || rep.Used < 8<<20 {
			t.Fatalf("%+v %v pruned=%v", rep, err, pruned)
		}
		if exists(filepath.Join(cache, cacheTrashDir, "abc")) {
			t.Error("trash left over")
		}
	})

	t.Run("over-budget-lru", func(t *testing.T) {
		cache, tools := setup(t)
		pruned := false
		o := opts(cache, tools, 5<<20, 50*gib) // 8 MiB of files plus directories
		o.Prune = func(context.Context, string, string) { pruned = true }
		rep, err := trimCaches(context.Background(), o)
		if err != nil || !pruned {
			t.Fatalf("%+v %v", rep, err)
		}
		// Down to 80% of the budget, oldest first: go-build/aa (9d), the
		// module (8d), node 20 (7d), npm (5d), …; what was used within
		// the hour stays.
		for _, gone := range []string{"go-build/aa/old-d", "gomod/example.com/m@v1.0.0", "npm/_cacache"} {
			if exists(filepath.Join(cache, gone)) {
				t.Errorf("%s kept", gone)
			}
		}
		if exists(filepath.Join(tools, "mise/installs/node/20.1.0")) || exists(filepath.Join(tools, "mise/installs/node/20")) {
			t.Error("node 20.1.0 or its alias kept")
		}
		for _, kept := range []string{"home/.gitconfig", "go-build/bb/new-d", cacheLockFile} {
			if !exists(filepath.Join(cache, kept)) {
				t.Errorf("%s removed", kept)
			}
		}
		if !exists(filepath.Join(tools, "mise/installs/node/24")) {
			t.Error("node 24 alias removed")
		}
		if rep.Removed < 4 || rep.Reclaimed < 4<<20 || rep.After > rep.Budget || rep.Used-rep.After != rep.Reclaimed {
			t.Errorf("report %+v", rep)
		}
	})

	t.Run("recent-entries-stay", func(t *testing.T) {
		cache, tools := setup(t)
		rep, err := trimCaches(context.Background(), opts(cache, tools, 2<<20, 50*gib))
		if err != nil || rep.Skipped != "" {
			t.Fatalf("%+v %v", rep, err)
		}
		if !exists(filepath.Join(cache, "go-build/bb/new-d")) || !exists(filepath.Join(tools, "mise/installs/node/24.8.0")) {
			t.Error("entries used within the hour were removed")
		}
		if exists(filepath.Join(cache, "home/.cache/pw")) {
			t.Error("3-day-old home cache kept although over budget")
		}
		if !exists(filepath.Join(cache, "home/.gitconfig")) {
			t.Error("home file removed")
		}
		_ = rep
	})

	// What kran may not delete (a file in the home) is over budget by
	// itself: emptying the caches would not help.
	t.Run("not-trimmable", func(t *testing.T) {
		cache, tools := setup(t)
		rep, err := trimCaches(context.Background(), opts(cache, tools, 1<<20, 50*gib))
		if err != nil || rep.Removed != 0 || !strings.Contains(rep.Skipped, "not cache entries") {
			t.Fatalf("%+v %v", rep, err)
		}
		if !exists(filepath.Join(cache, "go-build/aa/old-d")) {
			t.Error("cache entry removed")
		}
	})

	// Within budget, but the disk keeps less free than its reserve (25 GiB
	// of 100): trim what it lacks, keeping what was used just now.
	t.Run("below-reserve", func(t *testing.T) {
		cache, tools := setup(t)
		rep, err := trimCaches(context.Background(), opts(cache, tools, 100*gib, 25*gib-(3<<20)))
		if err != nil || rep.Removed == 0 || rep.Reserve != 25*gib || rep.Reclaimed < 3<<20 {
			t.Fatalf("%+v %v", rep, err)
		}
		if exists(filepath.Join(cache, "go-build/aa/old-d")) || !exists(filepath.Join(cache, "go-build/bb/new-d")) {
			t.Error("not least recently used first, or a recent entry went above the floor")
		}
		if rep.Futile {
			t.Error("futile although entries it may delete later are left")
		}
	})

	t.Run("disk-below-floor", func(t *testing.T) {
		cache, tools := setup(t)
		// Within budget, but the Docker disk has less free than its floor:
		// trim what the floor lacks, recent entries included.
		rep, err := trimCaches(context.Background(), opts(cache, tools, 100*gib, 10*gib-(20<<20)))
		if err != nil || rep.Removed == 0 {
			t.Fatalf("%+v %v", rep, err)
		}
		if exists(filepath.Join(cache, "go-build/bb/new-d")) {
			t.Error("disk short: recent entries should go too")
		}
		// Everything it may delete is gone and the disk is still short:
		// another trim cannot help, so none is waited for (SPEC §6.2).
		if !rep.Futile {
			t.Errorf("not futile: %+v", rep)
		}
		if !exists(filepath.Join(cache, "home/.gitconfig")) {
			t.Error("home file removed")
		}
	})
}

// A container job that starts stops a running cache trim first, and no
// trim starts until the job is tracked.
func TestHoldCachesStopsTrim(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { <-ctx.Done(); close(done) }()
	m.ct.mu.Lock()
	m.ct.running, m.ct.done = cancel, done
	m.ct.mu.Unlock()
	release := m.holdCaches(context.Background())
	select {
	case <-done:
	default:
		t.Fatal("trim not stopped")
	}
	m.ct.mu.Lock()
	m.ct.running, m.ct.done = nil, nil
	holds := m.ct.holds
	m.ct.mu.Unlock()
	if holds != 1 {
		t.Fatalf("holds %d", holds)
	}
	m.tun.cacheTrimEvery = time.Hour
	m.maybeTrimCaches(context.Background()) // no Docker here: returns at once
	release()
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	if m.ct.holds != 0 || m.ct.running != nil {
		t.Fatalf("after release: holds %d running %v", m.ct.holds, m.ct.running != nil)
	}
}

// Container jobs are refused while the Docker disk (as the last trim
// measured it) is below the floor, and the next reaper pass trims.
func TestDockerDiskFloor(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor = 10 * gib })
	m := te.m
	if err := m.checkDockerDiskFloor(); err != nil {
		t.Fatalf("no measurement yet: %v", err)
	}
	m.ct.mu.Lock()
	m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt, m.ct.last = 4*gib, 100*gib, m.now(), m.now()
	m.ct.mu.Unlock()
	err := m.checkDockerDiskFloor()
	if !errors.Is(err, ErrDiskFloor) || !strings.Contains(err.Error(), "Docker disk") {
		t.Fatalf("low disk: %v", err)
	}
	if _, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer); !errors.Is(err, ErrDiskFloor) {
		t.Fatalf("container slot below the floor: %v", err)
	}
	m.ct.mu.Lock()
	due := m.ct.last.IsZero()
	m.ct.diskFree = 50 * gib
	m.ct.mu.Unlock()
	if !due {
		t.Error("no trim requested")
	}
	if err := m.checkDockerDiskFloor(); err != nil {
		t.Fatalf("enough disk: %v", err)
	}
}

// A trim overdue by cacheStarveAfter while the Docker disk keeps less free
// than its reserve is starved; then new container slots are refused (the
// runtime reports why) until the trim ran.
func TestCacheTrimStarvedPause(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib }) // the floor is the host disk's; only the reserve matters here
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	set := func(last time.Time, free int64, at time.Time) {
		m.ct.mu.Lock()
		m.ct.last, m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = last, free, 100*gib, at
		m.ct.mu.Unlock()
	}
	starved := func() bool {
		m.ct.mu.Lock()
		defer m.ct.mu.Unlock()
		return m.trimStarvedLocked(now)
	}
	overdue := now.Add(-(cacheTrimEvery + cacheStarveAfter + time.Minute))
	set(overdue, 15*gib, now)
	if !starved() {
		t.Error("overdue trim with a tight disk is not starved")
	}
	set(overdue, 30*gib, now)
	if starved() {
		t.Error("starved although the disk keeps its reserve")
	}
	set(overdue, 15*gib, now.Add(-time.Hour))
	if starved() {
		t.Error("starved on a stale disk measurement")
	}
	set(now.Add(-cacheTrimEvery), 15*gib, now)
	if starved() {
		t.Error("starved right when the trim became due")
	}

	m.ct.mu.Lock()
	m.ct.pause = now
	m.ct.mu.Unlock()
	_, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "trimming its caches") {
		t.Fatalf("container slot during a trim pause: %v", err)
	}
	if _, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeNative); err != nil {
		t.Fatalf("native slot during a trim pause: %v", err)
	}
}

// The pause for a starved trim is bounded in all (SPEC §6.2): it ends
// after cachePauseMax whether it still waits for container jobs or for the
// trim itself; any end of the trim (a timeout too) ends it; it is not
// started when the last trim could not help; and its reason says since
// when, what it waits for and until when.
func TestCacheTrimPauseIsBoundedAndVisible(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	overdue := now.Add(-(cacheTrimEvery + cacheStarveAfter + time.Minute))
	m.ct.mu.Lock()
	m.ct.last, m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = overdue, 15*gib, 100*gib, now
	if m.pauseStepLocked(now, true) || m.ct.pause.IsZero() {
		t.Fatal("a starved trim with container jobs running starts no pause")
	}
	m.ct.mu.Unlock()
	r := m.cachePauseReason()
	until := now.Add(cachePauseMax).Local().Format("15:04")
	for _, want := range []string{"kran is trimming its caches on the Docker disk (15 GiB free, it keeps 25 GiB)",
		"since " + now.Local().Format("15:04") + " container jobs wait for 0 running container jobs to end", "at most until " + until} {
		if !strings.Contains(r, want) {
			t.Errorf("reason %q lacks %q", r, want)
		}
	}
	// The trim runs: the reason says so; past the bound the pause ends
	// although the trim still runs.
	m.ct.mu.Lock()
	m.ct.running, m.ct.trimAt = func() {}, now.Add(5*time.Minute)
	m.ct.mu.Unlock()
	if r := m.cachePauseReason(); !strings.Contains(r, "the trim runs since "+now.Add(5*time.Minute).Local().Format("15:04")) || !strings.Contains(r, "at most until "+until) {
		t.Errorf("reason while the trim runs: %q", r)
	}
	later := now.Add(cachePauseMax + time.Second)
	m.ct.mu.Lock()
	if m.pauseStepLocked(later, false) || !m.ct.pause.IsZero() {
		t.Fatal("the pause outlived its bound while the trim ran")
	}
	// Any end of the trim ends a pause: here one that timed out.
	m.ct.pause = later
	m.trimEndedLocked(cacheReport{}, context.DeadlineExceeded)
	if !m.ct.pause.IsZero() || m.ct.running != nil {
		t.Fatal("a trim that timed out kept the pause")
	}
	// Bounded also while container jobs never end.
	m.ct.pause = now
	if m.pauseStepLocked(later, true) || !m.ct.pause.IsZero() {
		t.Fatal("the pause outlived its bound while container jobs ran")
	}
	// A trim that could not help: no pause for the next one.
	m.ct.last = overdue
	m.trimEndedLocked(cacheReport{Total: 100 * gib, Free: 15 * gib, Reserve: 25 * gib, Futile: true}, nil)
	m.ct.last, m.ct.diskAt = overdue, now
	if m.trimStarvedLocked(now) {
		t.Fatal("starved after a trim that left nothing it may delete")
	}
	m.ct.mu.Unlock()
	if r := m.cachePauseReason(); r != "" {
		t.Fatalf("reason without a pause: %q", r)
	}
}

// Review fix-next 4: a futile trim's judgement lapses after a trim
// period, or as soon as the Docker disk has less free than that trim left.
func TestCacheTrimFutileLapses(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	m.trimEndedLocked(cacheReport{Total: 100 * gib, Free: 15 * gib, Reserve: 25 * gib, Futile: true}, nil)
	overdue := now.Add(-(cacheTrimEvery + cacheStarveAfter + time.Minute))
	m.ct.last, m.ct.diskFree, m.ct.diskAt = overdue, 15*gib, now
	if m.trimStarvedLocked(now) {
		t.Fatal("starved right after a futile trim")
	}
	// Something grew: the disk has less free than the trim left.
	m.ct.diskFree = 14 * gib
	if !m.trimStarvedLocked(now) {
		t.Fatal("still futile although the disk filled up since")
	}
	// A trim period later, also with the disk as the trim left it.
	m.ct.diskFree = 15 * gib
	later := now.Add(cacheTrimEvery + time.Second)
	m.ct.last, m.ct.diskAt = later.Add(-(cacheTrimEvery + cacheStarveAfter + time.Minute)), later
	if !m.trimStarvedLocked(later) {
		t.Fatal("the futile judgement did not lapse after a trim period")
	}
}

// TestTrimNeverKeepsACutMiseInstallWithoutItsMarker: a job killed in the
// middle of a mise install leaves a half install directory in the tools
// volume and mise's "incomplete" marker in the cache volume; the marker
// makes the next job install again. A trim that removes the marker's
// entry removes the half install with it (and its version aliases), even
// when the install was used just now; a whole install whose cache entry
// goes stays.
func TestTrimNeverKeepsACutMiseInstallWithoutItsMarker(t *testing.T) {
	now := time.Date(2026, 11, 20, 19, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	base := t.TempDir()
	cache, tools := filepath.Join(base, "cache"), filepath.Join(base, "tools")
	t.Cleanup(func() { removeAllForce(base) })
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "mise/go/1.24.9/"+miseIncomplete, 0, now.Add(-9*day))
	cacheFixture(t, cache, "mise/node/remote-versions", 1<<10, now.Add(-9*day))
	cacheFixture(t, cache, "go-build/aa/old-d", 1<<20, now.Add(-8*day))
	cacheFixture(t, tools, "mise/installs/go/1.24.9/src/half", 1<<20, now.Add(-time.Minute))
	os.Symlink("1.24.9", filepath.Join(tools, "mise/installs/go/1.24"))
	cacheFixture(t, tools, "mise/installs/node/24.8.0/bin/node", 1<<20, now.Add(-time.Minute))
	rep, err := trimCaches(context.Background(), cacheTrimOpts{Cache: cache, Tools: tools, Budget: 1 << 20, Floor: 10 * gib,
		Recent: time.Hour, Now: func() time.Time { return now },
		DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(cache, "mise/go")) {
		t.Fatalf("the marker's entry was kept: %+v", rep)
	}
	if exists(filepath.Join(tools, "mise/installs/go/1.24.9")) || exists(filepath.Join(tools, "mise/installs/go/1.24")) {
		t.Fatal("the cut install (or its alias) stays without the marker: every later job of go 1.24.9 would fail")
	}
	if exists(filepath.Join(cache, "mise/node")) || !exists(filepath.Join(tools, "mise/installs/node/24.8.0/bin/node")) {
		t.Fatal("a whole install went with its cache entry, or the cache entry stayed")
	}
	if rep.Used-rep.After != rep.Reclaimed || rep.Reclaimed < 2<<20 {
		t.Fatalf("report %+v", rep)
	}
}

// A trim never leaves a Go module version half there: measured on
// 2026-11-23, a trim removed cache/download/<module>/@v/<version>.info
// (read least) and left the .mod, .zip and extracted source, after which
// `go list -m -json all` with GOPROXY=off failed ("module lookup disabled
// by GOPROXY=off") for every module it had touched. Each version is
// wholly there (extracted directory and every download file) or wholly
// gone, aged by the newest use of any of its parts.
func TestTrimNeverLeavesAGoModuleVersionHalfThere(t *testing.T) {
	now := time.Date(2026, 11, 23, 16, 31, 0, 0, time.UTC)
	day := 24 * time.Hour
	base := t.TempDir()
	t.Cleanup(func() { removeAllForce(base) })
	cache := filepath.Join(base, "cache")
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "home/.gitconfig", 1<<10, now.Add(-30*day))
	type ver struct {
		mod, ver string
		age      time.Duration // of the parts but .info
	}
	vers := []ver{
		{"example.com/!big/m", "v1.0.0", 8 * day},                 // old
		{"example.com/new/m", "v2.0.0+incompatible", time.Minute}, // used just now
	}
	var wholes [][]string
	for _, v := range vers {
		dl := "gomod/cache/download/" + v.mod + "/@v/" + v.ver
		dir := "gomod/" + v.mod + "@" + v.ver
		files := []string{dl + ".info", dl + ".mod", dl + ".zip", dl + ".ziphash", dl + ".lock", dir + "/go.mod", dir + "/x.go"}
		for _, f := range files {
			size, age := 1<<10, v.age
			if strings.HasSuffix(f, ".zip") || strings.HasSuffix(f, "/x.go") {
				size = 1 << 20
			}
			if strings.HasSuffix(f, ".info") && v.age > time.Hour {
				age = 40 * day // the least recently read file of all
			}
			cacheFixture(t, cache, f, size, now.Add(-age))
		}
		wholes = append(wholes, append(files, dir))
		os.Chmod(filepath.Join(cache, dir), 0o555) // Go's module cache is read-only
	}
	rep, err := trimCaches(context.Background(), cacheTrimOpts{Cache: cache, Budget: 4 << 20, Floor: 10 * gib, Recent: time.Hour,
		Now: func() time.Time { return now }, DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }})
	if err != nil || rep.Removed == 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	for i, files := range wholes {
		n := 0
		for _, f := range files {
			if exists(filepath.Join(cache, f)) {
				n++
			}
		}
		switch {
		case n != 0 && n != len(files):
			t.Errorf("%s@%s is half there: %d of %d parts left", vers[i].mod, vers[i].ver, n, len(files))
		case i == 0 && n != 0:
			t.Errorf("the old version stayed, so nothing was trimmed")
		case i == 1 && n == 0:
			t.Errorf("the version used just now was removed")
		}
	}
	if !exists(filepath.Join(cache, "home/.gitconfig")) {
		t.Error("home file removed")
	}
}

// Cutting the removal of a module version at any rename (the trim stops by
// SIGKILL) leaves it whole, or in a state Go repairs offline: .info and .mod
// still there. A failed rename puts everything back. The .partial file of a
// download goes with its unit.
func TestTrimCutAtAnyStepLeavesAGoModuleVersionRepairable(t *testing.T) {
	now := time.Date(2026, 11, 23, 16, 31, 0, 0, time.UTC)
	exts := []string{".info", ".mod", ".zip", ".ziphash", ".lock", ".partial"}
	for fail := 0; fail < 7; fail++ { // the rename that fails; 7: none
		t.Run(strconv.Itoa(fail), func(t *testing.T) {
			base := t.TempDir()
			t.Cleanup(func() { removeAllForce(base) })
			cache := filepath.Join(base, "cache")
			cacheFixture(t, cache, cacheLockFile, 0, now)
			dl := "gomod/cache/download/example.com/m/@v/v1.0.0"
			dir := "gomod/example.com/m@v1.0.0"
			files := []string{dir + "/go.mod"}
			for _, e := range exts {
				files = append(files, dl+e)
			}
			for _, f := range files {
				cacheFixture(t, cache, f, 1<<10, now.Add(-30*24*time.Hour))
			}
			units, err := func() (map[string]*cacheUnit, error) {
				_, u, err := scanCaches(cacheTrimOpts{Cache: cache})
				return u, err
			}()
			if err != nil {
				t.Fatal(err)
			}
			u := units[filepath.Join(cache, dir)]
			if u == nil || len(u.members) != 7 {
				t.Fatalf("unit %+v", u)
			}
			n := 0
			cacheRename = func(a, b string) error {
				if n++; n-1 == fail {
					return errors.New("injected")
				}
				if n-1 > fail {
					t.Fatalf("rename %d after the cut", n-1)
				}
				return os.Rename(a, b)
			}
			t.Cleanup(func() { cacheRename = os.Rename })
			rerr := removeCacheUnit(u)
			cacheRename = os.Rename
			has := func(f string) bool { return exists(filepath.Join(cache, f)) }
			if fail == 7 {
				if rerr != nil || has(dir) || has(dl+".info") {
					t.Fatalf("whole removal: %v", rerr)
				}
				return
			}
			if rerr == nil {
				t.Fatal("injected failure not reported")
			}
			for _, f := range append(files, dir) {
				if !has(f) {
					t.Errorf("%s not put back after a failure at rename %d", f, fail)
				}
			}
		})
	}
	// A kill (no rollback) after k renames leaves a suffix of the order:
	// every state of it keeps .info and .mod until the last two renames.
	order := []string{"/m@v1.0.0", "/v.partial", "/v.lock", "/v.zip", "/v.ziphash", "/v.mod", "/v.info"}
	ranks := make([]int, len(order))
	for i, m := range order {
		ranks[i] = goModMemberRank(m)
	}
	if !sort.IntsAreSorted(ranks) || ranks[0] != 0 || ranks[5] != 2 || ranks[6] != 3 {
		t.Fatalf("removal order %v: the extracted directory first, .mod then .info last", ranks)
	}
}

func TestGoModPartialBelongsToItsUnit(t *testing.T) {
	key, ex, ok := goModVersionKey(strings.Split("gomod/cache/download/example.com/m/@v/v1.0.0.partial", "/"))
	if !ok || ex || key != "gomod/example.com/m@v1.0.0" {
		t.Fatalf("%q %v %v", key, ex, ok)
	}
}

// A container job that starts stops a trim (it is killed); the next pass
// goes on with the same plan, in least-recently-used order, without
// scanning the cache volume again, and completes; an entry of the plan
// that a job used in between stays (SPEC §6.2, 2026-11-27: mariuspc's
// caches grew from 20 to 60 GB while each pass was stopped).
func TestTrimResumesWhereAStartingJobStoppedIt(t *testing.T) {
	now := time.Date(2026, 11, 27, 22, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	base := t.TempDir()
	cache, tools := filepath.Join(base, "cache"), filepath.Join(base, "tools")
	t.Cleanup(func() { removeAllForce(base) })
	cacheFixture(t, cache, cacheLockFile, 0, now)
	const n = 40
	entry := func(i int) string { return fmt.Sprintf("go-build/%02x/entry", i) }
	for i := 0; i < n; i++ { // entry 0 is the least recently used
		cacheFixture(t, cache, entry(i), 1<<20, now.Add(-time.Duration(n-i)*day))
	}
	clock := now
	o := cacheTrimOpts{Cache: cache, Tools: tools, Budget: 10 << 20, Floor: 1 << 20, Reserve: 1 << 20, Recent: time.Hour,
		Now: func() time.Time { return clock }, DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
	scans := 0
	oldScan, oldRemove := onCacheScan, afterTrimRemove
	t.Cleanup(func() { onCacheScan, afterTrimRemove = oldScan, oldRemove })
	onCacheScan = func(root string) {
		if root == cache {
			scans++
		}
	}

	// Pass 1: a job starts after 20 deletions (the trim is stopped).
	ctx, cancel := context.WithCancel(context.Background())
	removed := 0
	afterTrimRemove = func() {
		if removed++; removed == 20 {
			cancel()
		}
	}
	rep1, err := trimCaches(ctx, o)
	if err != nil || rep1.Removed != 20 {
		t.Fatalf("pass 1: %+v %v", rep1, err)
	}
	if !exists(filepath.Join(cache, cachePlanFile)) || !exists(filepath.Join(cache, cacheProgressFile)) {
		t.Fatal("a stopped pass left no plan to resume")
	}
	for i := 0; i < 20; i++ {
		if exists(filepath.Join(cache, entry(i))) {
			t.Fatalf("pass 1 kept %s, not least recently used first", entry(i))
		}
	}
	// Between the passes a job uses entry 25 (in the plan, not reached).
	cacheFixture(t, cache, entry(25), 1<<20, now.Add(30*time.Minute))
	clock = now.Add(40 * time.Minute)

	// Pass 2: nothing stops it.
	afterTrimRemove = func() {}
	scans = 0
	rep2, err := trimCaches(context.Background(), o)
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if scans != 0 {
		t.Errorf("pass 2 scanned the cache volume %d times instead of resuming", scans)
	}
	if exists(filepath.Join(cache, cachePlanFile)) || exists(filepath.Join(cache, cacheProgressFile)) {
		t.Error("a completed pass left its plan")
	}
	if rep2.Removed == 0 || rep2.After > rep2.Budget*8/10+(1<<20) {
		t.Errorf("pass 2 did not complete the trim: %+v", rep2)
	}
	if !exists(filepath.Join(cache, entry(25))) {
		t.Error("an entry a job used since the plan was made was removed")
	}
	// Least recently used first across both passes: whatever stays is
	// newer than whatever went (entry 25 aside).
	lastGone, firstKept := -1, n
	for i := 0; i < n; i++ {
		if i == 25 {
			continue
		}
		if exists(filepath.Join(cache, entry(i))) {
			firstKept = min(firstKept, i)
		} else {
			lastGone = i
		}
	}
	if lastGone > firstKept {
		t.Errorf("entry %d went while the older entry %d stayed", lastGone, firstKept)
	}
	// A fresh scan agrees with the report.
	used, _, _ := scanCaches(o)
	if used > o.Budget {
		t.Errorf("caches use %d bytes after both passes, over the %d budget", used, o.Budget)
	}

	// A plan older than cachePlanMaxAge is not resumed: a new pass scans.
	for i := 0; i < n; i++ {
		cacheFixture(t, cache, entry(i), 1<<20, now.Add(-time.Duration(n-i)*day))
	}
	ctx, cancel = context.WithCancel(context.Background())
	removed = 0
	afterTrimRemove = func() {
		if removed++; removed == 5 {
			cancel()
		}
	}
	trimCaches(ctx, o)
	afterTrimRemove = func() {}
	clock = clock.Add(cachePlanMaxAge + time.Minute)
	scans = 0
	if _, err := trimCaches(context.Background(), o); err != nil || scans == 0 {
		t.Errorf("an old plan was resumed (scans %d, %v)", scans, err)
	}
}

// A live pass (jobs hold the caches shared) deletes only GOCACHE files no
// Go command used for liveRecent, nothing else, also when the rest alone
// is over the target and when the disk is below its floor (SPEC §6.2;
// 2026-11-27 mariuspc: 50 of 67 GB of its caches were Go's build cache,
// and its container jobs never all ended).
func TestLiveTrimDeletesOnlyColdBuildCache(t *testing.T) {
	now := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	base := t.TempDir()
	cache, tools := filepath.Join(base, "cache"), filepath.Join(base, "tools")
	t.Cleanup(func() { removeAllForce(base) })
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "go-build/aa/cold-a", 4<<20, now.Add(-3*time.Hour))
	cacheFixture(t, cache, "go-build/ab/cold-d", 4<<20, now.Add(-2*day))
	cacheFixture(t, cache, "go-build/bb/warm-d", 4<<20, now.Add(-90*time.Minute)) // used within liveRecent
	cacheFixture(t, cache, "gomod/example.com/m@v1.0.0/go.mod", 4<<20, now.Add(-9*day))
	cacheFixture(t, cache, "npm/_cacache/index", 4<<20, now.Add(-9*day))
	cacheFixture(t, cache, "home/.cache/pw/chrome", 4<<20, now.Add(-9*day))
	cacheFixture(t, tools, "mise/installs/node/20.1.0/bin/node", 4<<20, now.Add(-9*day))
	o := cacheTrimOpts{Cache: cache, Tools: tools, Budget: 4 << 20, Floor: 1 << 20, Reserve: 1 << 20, Recent: time.Hour, Live: true,
		Now: func() time.Time { return now }, DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
	pruned := false
	o.Prune = func(context.Context, string, string) { pruned = true }
	rep, err := trimCaches(context.Background(), o)
	if err != nil || rep.Skipped != "" || rep.Removed != 2 || rep.Futile {
		t.Fatalf("live pass: %+v %v", rep, err)
	}
	if pruned {
		t.Error("a live pass ran the tools' own pruning")
	}
	for _, gone := range []string{"go-build/aa/cold-a", "go-build/ab/cold-d"} {
		if exists(filepath.Join(cache, gone)) {
			t.Errorf("%s kept", gone)
		}
	}
	for _, kept := range []string{"go-build/bb/warm-d", "gomod/example.com/m@v1.0.0/go.mod", "npm/_cacache/index", "home/.cache/pw/chrome"} {
		if !exists(filepath.Join(cache, kept)) {
			t.Errorf("a live pass removed %s", kept)
		}
	}
	if !exists(filepath.Join(tools, "mise/installs/node/20.1.0")) {
		t.Error("a live pass removed a mise install")
	}
	// Below the floor a full pass takes recent entries too; a live one never.
	cacheFixture(t, cache, "go-build/cc/warm2-d", 4<<20, now.Add(-30*time.Minute))
	o.DiskSpace = func(string) (int64, int64, error) { return 512 << 20, 100 * gib, nil }
	if _, err := trimCaches(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(cache, "go-build/cc/warm2-d")) || !exists(filepath.Join(cache, "go-build/bb/warm-d")) {
		t.Error("a live pass below the floor removed build cache used within liveRecent")
	}

	// A full pass's plan is never resumed by a live pass (it would delete
	// more than may go beside jobs), and a live pass never overwrites it:
	// the two keep plan files of their own.
	full := o
	full.Live, full.DiskSpace = false, func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }
	saveTrimPlan(full, &trimPlan{Made: now, Cache: cache, Tools: tools, Used: 1 << 30, Target: 0,
		Entries: []planEntry{{Path: filepath.Join(cache, "npm/_cacache"), Root: cache, Size: 4 << 20, Last: now.Add(-9 * day)}}})
	if _, _, ok := loadTrimPlan(o); ok {
		t.Error("a live pass took a full pass's plan")
	}
	saveTrimPlan(o, &trimPlan{Made: now, Cache: cache, Tools: tools, Live: true, Used: 1 << 30,
		Entries: []planEntry{{Path: filepath.Join(cache, "go-build/bb/warm-d"), Root: cache, Size: 4 << 20, Last: now.Add(-3 * time.Hour)}}})
	if p, _, ok := loadTrimPlan(full); !ok || p.Live || len(p.Entries) != 1 || p.Entries[0].Path != filepath.Join(cache, "npm/_cacache") {
		t.Error("a live pass's plan overwrote or hid the full pass's plan")
	}
	if p, _, ok := loadTrimPlan(o); !ok || !p.Live {
		t.Error("a live pass lost its own plan")
	}
}

// `kran internal cache-trim`: while a job holds the cache lock (shared),
// a plain trim skips and a --live one runs its live pass; while another
// trim holds it exclusively, a --live one stays out.
func TestCacheTrimLiveBesideAJob(t *testing.T) {
	base := t.TempDir()
	cache, tools := filepath.Join(base, "cache"), filepath.Join(base, "tools")
	t.Cleanup(func() { removeAllForce(base) })
	old := time.Now().Add(-3 * time.Hour)
	cacheFixture(t, cache, cacheLockFile, 0, time.Now())
	for i := 0; i < 8; i++ {
		cacheFixture(t, cache, fmt.Sprintf("go-build/%02x/e-d", i), 1<<20, old)
	}
	cacheFixture(t, cache, "npm/_cacache/index", 1<<20, old.Add(-48*time.Hour))
	hold := func(how int) func() {
		f, err := os.Open(filepath.Join(cache, cacheLockFile))
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Flock(int(f.Fd()), how|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		return func() { f.Close() }
	}
	run := func(args ...string) cacheReport {
		var out, errb bytes.Buffer
		if code := cacheTrimCLI(append([]string{"--cache", cache, "--tools", tools, "--budget", "1", "--reserve", "1", "--floor", "1"}, args...), &out, &errb); code != 0 {
			t.Fatalf("exit %d: %s", code, errb.String())
		}
		var rep cacheReport
		if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
			t.Fatalf("%v: %q", err, out.String())
		}
		return rep
	}
	job := hold(unix.LOCK_SH)
	if rep := run(); rep.Skipped != "a job is using the caches" || rep.Removed != 0 {
		t.Fatalf("plain trim beside a job: %+v", rep)
	}
	if rep := run("--live"); rep.Skipped != "" || rep.Removed != 8 {
		t.Fatalf("live trim beside a job: %+v", rep)
	}
	if !exists(filepath.Join(cache, "npm/_cacache/index")) {
		t.Error("a live trim removed npm's cache beside a job")
	}
	job()
	other := hold(unix.LOCK_EX) // another daemon's full trim
	defer other()
	if rep := run("--live"); rep.Skipped != "another trim is running" {
		t.Fatalf("live trim beside a full trim: %+v", rep)
	}
}

// A container job that starts stops a full trim, never a live one.
func TestHoldCachesLeavesALiveTrim(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.ct.mu.Lock()
	m.ct.running, m.ct.done, m.ct.live = cancel, make(chan struct{}), true
	m.ct.mu.Unlock()
	release := m.holdCaches(context.Background())
	release()
	if ctx.Err() != nil {
		t.Fatal("a starting job stopped a live trim")
	}
	// A live pass's end leaves a starved-trim pause alone: it waits for a full pass.
	m.ct.mu.Lock()
	m.ct.pause = m.now()
	m.ct.running, m.ct.done, m.ct.live = func() {}, make(chan struct{}), true
	m.trimEndedLocked(cacheReport{}, nil)
	stillPaused := !m.ct.pause.IsZero()
	m.ct.mu.Unlock()
	if !stillPaused {
		t.Error("a live pass ended a pause that waits for a full pass")
	}
}

func TestVMFloorUsesLatestDiskReading(t *testing.T) {
	m := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor = 10 * gib }).m
	now := m.now()
	m.ct.diskAt, m.ct.diskFree, m.ct.diskTotal = now.Add(-time.Minute), 8*gib, 200*gib
	in := &proto.RuntimeInside{Time: now, DiskReadAt: now.Add(-10 * time.Second), DiskFree: 14 * gib, DiskTotal: 200 * gib}
	m.opts.VMInside = func() *proto.RuntimeInside { return in }
	if err := m.checkDockerDiskFloor(); err != nil {
		t.Fatalf("fresh recovery ignored: %v", err)
	}
	m.setDockerDisk(7*gib, 200*gib)
	if err := m.checkDockerDiskFloor(); !errors.Is(err, ErrDiskFloor) {
		t.Fatal("cached df superseded a newer low reading")
	}
	m.ct.diskAt, m.ct.diskFree = now.Add(-time.Minute), 18*gib
	in.DiskFree = 6 * gib
	if err := m.checkDockerDiskFloor(); !errors.Is(err, ErrDiskFloor) {
		t.Fatal("fresh low reading ignored")
	}
}

func TestSlotReportSeesRecoveredVMBeforeTheNextJob(t *testing.T) {
	m := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskReserve = 25 * gib; o.SlotsPerRepo = 8 }).m
	now := m.now()
	m.ct.diskAt, m.ct.diskFree, m.ct.diskTotal = now.Add(-5*time.Minute), 8*gib, 200*gib
	in := &proto.RuntimeInside{Time: now, DiskReadAt: now.Add(-2 * time.Minute), DiskFree: 50 * gib, DiskTotal: 200 * gib}
	m.opts.VMInside = func() *proto.RuntimeInside { return in }
	m.Slots()
	if free, _, _, _ := m.slotRoom(locVolume); free != 8*gib {
		t.Fatal("expired reading displaced the last slot measurement")
	}
	in.DiskReadAt = now
	m.Slots()
	if free, _, _, _ := m.slotRoom(locVolume); free != 50*gib {
		t.Errorf("workspace capacity is still based on %d bytes free", free)
	}
}
