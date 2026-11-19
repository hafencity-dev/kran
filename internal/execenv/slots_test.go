package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A slot acquired for the first time and not released before the daemon
// restarted (crash, upgrade, origin gone) used to carry a zero last-used
// time, so the reaper at the next start deleted it at once ("unused since
// 0001-01-01") and threw away the warm workspace.
func TestFreshSlotSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	l := layout{state: dir}
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("ab", 32)

	p := newSlotPool(l, "n", clock, proto.BaseSlotsPerRepo)
	s, err := p.acquire(context.Background(), repo, "/w", locHost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(p.hostPath(s), "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The daemon dies here: no release.

	now = now.Add(time.Hour)
	p2 := newSlotPool(l, "n", clock, proto.BaseSlotsPerRepo)
	if gone := p2.stale(3 * 24 * time.Hour); len(gone) != 0 {
		t.Fatalf("reaper removed a slot acquired an hour ago: %s/%d", gone[0].repo, gone[0].index)
	}
	now = now.Add(4 * 24 * time.Hour)
	if gone := p2.stale(3 * 24 * time.Hour); len(gone) != 1 {
		t.Fatalf("slot unused for four days kept (%d removed)", len(gone))
	}
}

// Slot metadata without a last-used time (an older kran wrote it at
// acquisition) falls back to the file times instead of counting as
// unused since year one.
func TestSlotWithoutLastUsedUsesFileTimes(t *testing.T) {
	dir := t.TempDir()
	l := layout{state: dir}
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("cd", 32)
	slots := l.repoSlots(repo)
	for _, idx := range []string{"0", "1"} {
		if err := os.MkdirAll(filepath.Join(slots, idx), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(slots, idx+".json"), []byte(`{"hint":"/w","last_used":"0001-01-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := now.Add(-5 * 24 * time.Hour)
	for _, f := range []string{filepath.Join(slots, "1"), filepath.Join(slots, "1.json")} {
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	p := newSlotPool(l, "n", clock, proto.BaseSlotsPerRepo)
	gone := p.stale(3 * 24 * time.Hour)
	if len(gone) != 1 || gone[0].index != 1 {
		var idx []int
		for _, s := range gone {
			idx = append(idx, s.index)
		}
		t.Fatalf("removed slots %v, want only the one untouched for five days", idx)
	}
}

// Diff commits right away when the blob store holds everything the slot
// lacks; with blobs missing it leaves the slot alone until Commit.
func TestDiffCommitsWhenNothingIsMissing(t *testing.T) {
	te := newTestEnv(t)
	ctx := context.Background()
	repo := strings.Repeat("ef", 32)
	ref, err := te.m.AcquireSlot(ctx, repo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2025, 1, 2, 3, 4, 5, 6, time.UTC).UnixNano()
	mf := &proto.Manifest{RepoID: repo, Entries: []proto.ManifestEntry{
		{Path: "a.txt", Mode: 0o644, Size: 1, MTime: mt, Hash: hashOf("a")},
		{Path: "d/b.txt", Mode: 0o755, Size: 1, MTime: mt, Hash: hashOf("b")},
	}}
	te.m.PutBlob(ctx, hashOf("a"), 1, strings.NewReader("a"))

	plan, err := te.m.Diff(ctx, ref, mf)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Committed || len(plan.Missing) != 1 || plan.Missing[0] != hashOf("b") {
		t.Fatalf("plan with a missing blob: %+v", plan)
	}
	if _, err := os.Stat(filepath.Join(ref.Path, "a.txt")); !os.IsNotExist(err) {
		t.Fatal("Diff wrote into the slot although a blob was missing")
	}
	te.m.PutBlob(ctx, hashOf("b"), 1, strings.NewReader("b"))
	if err := te.m.Commit(ctx, ref, mf); err != nil {
		t.Fatal(err)
	}

	// A job leaves an extra file and edits a synced one: the next Diff of
	// the same manifest repairs both and reports Committed.
	os.WriteFile(filepath.Join(ref.Path, "build.out"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(ref.Path, "a.txt"), []byte("edited"), 0o644)
	plan, err = te.m.Diff(ctx, ref, mf)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Committed || len(plan.Missing) != 0 || plan.Changed != 1 || plan.Deleted != 1 {
		t.Fatalf("plan: %+v", plan)
	}
	if b, _ := os.ReadFile(filepath.Join(ref.Path, "a.txt")); string(b) != "a" {
		t.Fatalf("a.txt = %q after Diff", b)
	}
	if _, err := os.Stat(filepath.Join(ref.Path, "build.out")); !os.IsNotExist(err) {
		t.Fatal("extra file survived")
	}
	// Commit of the same manifest has nothing left to do (an older origin
	// still sends it), even if the slot changed meanwhile.
	os.WriteFile(filepath.Join(ref.Path, "late.txt"), []byte("x"), 0o644)
	if err := te.m.Commit(ctx, ref, mf); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ref.Path, "late.txt")); err != nil {
		t.Fatal("Commit after a committing Diff rescanned the slot")
	}
	// Another manifest is committed in full.
	mf2 := &proto.Manifest{RepoID: repo, Entries: mf.Entries[:1]}
	if err := te.m.Commit(ctx, ref, mf2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(ref.Path, "d/b.txt")); !os.IsNotExist(err) {
		t.Fatal("Commit of another manifest skipped")
	}
}

// The slots per repository follow the machine (SPEC §6.7): one per two
// CPUs, at least 4.
func TestSlotsPerRepoFollowsCPUs(t *testing.T) {
	for cpus, want := range map[int]int{1: 4, 8: 4, 10: 5, 20: 10, 28: 14} {
		if got := SlotsPerRepo(cpus); got != want {
			t.Errorf("%d CPUs: %d slots, want %d", cpus, got, want)
		}
	}
}

// A pool of six hands out six slots of one repository, the seventh waits;
// beyond the base four a new slot is made only while the disk keeps its
// reserve after a slot as large as the repository's files; the report
// says so; slots beyond four go after a day unused, the first four after
// the long idle time.
func TestSlotPoolPerMachineAndDisk(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("ab", 32)
	p := newSlotPool(layout{state: dir}, "n", clock, 6)
	free, reserve := int64(100<<30), int64(25<<30)
	p.room = func(slotLoc) (int64, int64, bool) { return free, reserve, true }
	ctx := context.Background()
	var held []*slot
	take := func() *slot {
		t.Helper()
		s, err := p.acquire(ctx, repo, "", locHost)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, s)
		return s
	}
	for i := 0; i < 4; i++ {
		take()
	}
	// Each slot holds 10 GiB of files: 100 GiB free less 10 keeps 25.
	p.setManifest(held[0], &proto.Manifest{Entries: []proto.ManifestEntry{{Path: "f", Size: 10 << 30}}})
	take()
	// 30 GiB free less 10 leaves less than the 25 GiB reserve: no sixth.
	free = 30 << 30
	if rep := p.report(); len(rep.Repos) != 1 || rep.Repos[0].Busy != 5 || rep.Repos[0].Max != 5 || rep.PerRepo != 6 {
		t.Fatalf("report on a tight disk: %+v", rep)
	}
	wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := p.acquire(wctx, repo, "", locHost); err == nil {
		t.Fatal("a sixth slot made although the disk would fall below its reserve")
	}
	cancel()
	// Room again: the sixth, then all six in use.
	free = 100 << 30
	take()
	if rep := p.report(); rep.Repos[0].Busy != 6 || rep.Repos[0].Max != 6 || rep.FreeFor(repo, "host") != 0 {
		t.Fatalf("report with all six in use: %+v", rep)
	}
	wctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := p.acquire(wctx, repo, "", locHost); err == nil || !strings.Contains(err.Error(), "all 6 slots") {
		t.Fatalf("a seventh: %v", err)
	}
	cancel()
	// A disk that keeps no room beyond the base: an unseen repository may
	// have four.
	free = 20 << 30
	if rep := p.report(); rep.FreeFor(strings.Repeat("cd", 32), "host") != 4 {
		t.Fatalf("tight disk: %+v", rep)
	}
	for _, s := range held {
		p.release(s)
	}
	now = now.Add(25 * time.Hour)
	gone := p.stale(3 * 24 * time.Hour)
	var idx []int
	for _, s := range gone {
		idx = append(idx, s.index)
	}
	if len(gone) != 2 || gone[0].index < 4 || gone[1].index < 4 {
		t.Fatalf("after a day unused removed %v, want slots 4 and 5", idx)
	}
}
