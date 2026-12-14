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
	if gone := p2.stale(3*24*time.Hour, nil); len(gone) != 0 {
		t.Fatalf("reaper removed a slot acquired an hour ago: %s/%d", gone[0].repo, gone[0].index)
	}
	now = now.Add(4 * 24 * time.Hour)
	if gone := p2.stale(3*24*time.Hour, nil); len(gone) != 1 {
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
	gone := p.stale(3*24*time.Hour, nil)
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

// The slots per repository scale with the machine's CPUs (at least 8), while
// slots beyond BaseSlotsPerRepo remain disk-gated (SPEC §6.7).
func TestSlotsPerRepoFollowsCPUs(t *testing.T) {
	for cpus, want := range map[int]int{1: 8, 8: 8, 10: 10, 20: 20, 28: 28} {
		if got := SlotsPerRepo(cpus); got != want {
			t.Errorf("%d CPUs: %d slots, want %d", cpus, got, want)
		}
	}
}

// Persisted repo byte size in slot.json survives a daemon restart so
// disk-aware slot growth beyond BaseSlotsPerRepo works immediately without
// waiting for a fresh commit first.
func TestSlotSizePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("cd", 32)
	p := newSlotPool(layout{state: dir}, "n", clock, 8)
	p.room = func(slotLoc) (int64, int64, time.Time, bool) { return 100 << 30, 25 << 30, now, true }

	s0, err := p.acquire(context.Background(), repo, "wt", locHost)
	if err != nil {
		t.Fatal(err)
	}
	p.setManifest(s0, &proto.Manifest{RepoID: repo, Entries: []proto.ManifestEntry{{Path: "a", Size: 2 << 30}}})
	p.release(s0)

	// Reload into a fresh pool (simulating a daemon restart with empty memory).
	p2 := newSlotPool(layout{state: dir}, "n", clock, 8)
	p2.room = func(slotLoc) (int64, int64, time.Time, bool) { return 100 << 30, 25 << 30, now, true }
	var held []*slot
	for i := 0; i < 6; i++ {
		s, err := p2.acquire(context.Background(), repo, "wt"+string(rune('0'+i)), locHost)
		if err != nil {
			t.Fatalf("acquire slot %d after restart: %v", i, err)
		}
		held = append(held, s)
	}
	for _, s := range held {
		p2.release(s)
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
	p.room = func(slotLoc) (int64, int64, time.Time, bool) { return free, reserve, now, true }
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
	// Each slot holds 10 GiB of files, all four filled (on the disk's
	// reading): 100 GiB free less 10 keeps 25.
	for _, s := range held {
		p.setManifest(s, tenGiB)
	}
	p.setManifest(take(), tenGiB)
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
	p.setManifest(take(), tenGiB)
	if rep := p.report(); rep.Repos[0].Busy != 6 || rep.Repos[0].Max != 6 || rep.FreeFor(repo, "host") != 0 {
		t.Fatalf("report with all six in use: %+v", rep)
	}
	wctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := p.acquire(wctx, repo, "", locHost); err == nil || !strings.Contains(err.Error(), "all 6 slots") {
		t.Fatalf("a seventh: %v", err)
	}
	cancel()
	// An unseen repository may have four (its size is not known here).
	free = 20 << 30
	if rep := p.report(); rep.FreeFor(strings.Repeat("cd", 32), "host") != 4 {
		t.Fatalf("tight disk: %+v", rep)
	}
	for _, s := range held {
		p.release(s)
	}
	now = now.Add(25 * time.Hour)
	gone := p.stale(3*24*time.Hour, nil)
	var idx []int
	for _, s := range gone {
		idx = append(idx, s.index)
	}
	if len(gone) != 2 || gone[0].index < 4 || gone[1].index < 4 {
		t.Fatalf("after a day unused removed %v, want slots 4 and 5", idx)
	}
}

var tenGiB = &proto.Manifest{Entries: []proto.ManifestEntry{{Path: "f", Size: 10 << 30}}}

// burstPool: a pool of 14 per repository whose four base slots are in
// use and filled with 10 GiB each; the disk has 40 GiB free with a 25 GiB
// reserve: room for exactly one more slot.
func burstPool(t *testing.T, at func() time.Time) (*slotPool, string, *time.Time) {
	t.Helper()
	now := time.Now()
	clock := func() time.Time { return now }
	p := newSlotPool(layout{state: t.TempDir()}, "n", clock, 14)
	p.room = func(slotLoc) (int64, int64, time.Time, bool) { return 40 << 30, 25 << 30, at(), true }
	repo := strings.Repeat("ab", 32)
	for i := 0; i < 4; i++ {
		s, err := p.acquire(context.Background(), repo, "", locVolume)
		if err != nil {
			t.Fatal(err)
		}
		p.setManifest(s, tenGiB)
	}
	return p, repo, &now
}

// tryAcquire acquires without waiting: an error when no slot is free and
// none may be made.
func tryAcquire(p *slotPool, repo string, loc slotLoc) (*slot, error) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return p.acquire(ctx, repo, "", loc)
}

// B1 (review): ten acquires in a row against one disk reading make one
// extra slot, not ten: a slot made and not filled yet is charged as full.
func TestSlotBurstChargesUnfilledSlots(t *testing.T) {
	var p *slotPool
	var repo string
	p, repo, _ = burstPool(t, func() time.Time { return p.now() })
	made := 0
	for i := 0; i < 10; i++ {
		if _, err := tryAcquire(p, repo, locVolume); err == nil {
			made++
		}
	}
	if made != 1 {
		t.Fatalf("a burst made %d extra slots against one reading; room for 1", made)
	}
}

// On a disk read before the slots were made (the Docker disk, read every
// few minutes), a slot made after the reading is charged even once filled.
func TestSlotBurstChargesSlotsAfterTheReading(t *testing.T) {
	var reading time.Time
	p, repo, now := burstPool(t, func() time.Time { return reading })
	// The base slots were made and filled before the reading; it is five
	// minutes old now.
	reading = now.Add(time.Minute)
	*now = now.Add(6 * time.Minute)
	s, err := tryAcquire(p, repo, locVolume)
	if err != nil {
		t.Fatalf("the first extra slot: %v", err)
	}
	p.setManifest(s, tenGiB) // filled, but not on the 5-minute-old reading
	p.release(s)
	if _, err := tryAcquire(p, repo, locVolume); err != nil {
		t.Fatalf("the free extra slot is reused: %v", err)
	}
	if _, err := tryAcquire(p, repo, locVolume); err == nil {
		t.Fatal("a second extra slot made against a reading that does not show the first")
	}
}

// After a restart no slot's size is known: no growth beyond the base until
// one of the repository's slots is filled again.
func TestSlotNoGrowthWhileSizeUnknown(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("cd", 32)
	room := func(slotLoc) (int64, int64, time.Time, bool) { return 500 << 30, 25 << 30, now, true }
	p := newSlotPool(layout{state: dir}, "n", clock, 14)
	p.room = room
	for i := 0; i < 4; i++ {
		s, err := p.acquire(context.Background(), repo, "", locHost)
		if err != nil {
			t.Fatal(err)
		}
		p.release(s)
	}
	// Reload with no manifest ever committed: size is genuinely unknown, so
	// growth stays capped at BaseSlotsPerRepo (4) until the first commit.
	p2 := newSlotPool(layout{state: dir}, "n", clock, 14)
	p2.room = room
	var held []*slot
	for i := 0; i < 4; i++ {
		s, err := tryAcquire(p2, repo, locHost)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, s)
	}
	if _, err := tryAcquire(p2, repo, locHost); err == nil {
		t.Fatal("a fifth slot made while the repository's size is unknown")
	}
	if rep := p2.report(); rep.Repos[0].Max != 4 || rep.FreeFor(repo, "host") != 0 {
		t.Fatalf("report while the size is unknown: %+v", rep)
	}
	p2.setManifest(held[0], tenGiB)
	if _, err := tryAcquire(p2, repo, locHost); err != nil {
		t.Fatalf("no fifth slot once the size is known: %v", err)
	}
}

// B2 (review): a slot the reaper takes stays in the pool until its files
// are gone; meanwhile neither it nor its index is handed out, and it
// counts as in use; once forgotten its index is free again.
func TestSlotBeingRemovedIsNotHandedOut(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	clock := func() time.Time { return now }
	repo := strings.Repeat("ef", 32)
	p := newSlotPool(layout{state: dir}, "n", clock, 8)
	var held []*slot
	for i := 0; i < 6; i++ {
		s, err := tryAcquire(p, repo, locHost)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, s)
	}
	p.release(held[4])
	p.release(held[5])
	now = now.Add(25 * time.Hour)
	gone := p.stale(3*24*time.Hour, nil)
	if len(gone) != 2 {
		t.Fatalf("stale took %d slots, want slots 4 and 5", len(gone))
	}
	if again := p.stale(3*24*time.Hour, nil); len(again) != 0 {
		t.Fatal("a slot being removed was taken twice")
	}
	s, err := tryAcquire(p, repo, locHost)
	if err != nil {
		t.Fatal(err)
	}
	if s.index == 4 || s.index == 5 || p.hostPath(s) == p.hostPath(gone[0]) || p.hostPath(s) == p.hostPath(gone[1]) {
		t.Fatalf("handed out index %d while slots %d and %d are being removed", s.index, gone[0].index, gone[1].index)
	}
	if rep := p.report(); rep.Repos[0].Busy != 5 || rep.Repos[0].Slots != 5 {
		t.Fatalf("report while removing: %+v", rep)
	}
	for _, g := range gone {
		if err := p.forget(g); err != nil {
			t.Fatal(err)
		}
	}
	s2, err := tryAcquire(p, repo, locHost)
	if err != nil || s2.index != 4 {
		t.Fatalf("after the removal: index %v, %v; want 4", s2, err)
	}
}

// B2 (review), through the reaper: while gcSlots deletes the files of
// idle slots 4 and 5, a job acquires a slot (interleaved by the hook,
// before the deletion of each): it gets another index, and its directory
// survives the deletion.
func TestReaperDeletionInterleavedWithAcquire(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.SlotsPerRepo = 8 })
	m := te.m
	m.pool.room = nil // no disk bound here: this is about the removal
	ctx := context.Background()
	var refs []proto.SlotRef
	for i := 0; i < 6; i++ {
		r, err := m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, r)
	}
	m.ReleaseSlot(refs[4])
	m.ReleaseSlot(refs[5])
	m.pool.mu.Lock()
	for _, s := range m.pool.repos[poolKey(testRepo, locHost)] {
		if s.index >= 4 {
			s.meta.LastUsed = time.Now().Add(-25 * time.Hour)
		}
	}
	m.pool.mu.Unlock()
	var got []proto.SlotRef
	removing := map[int]bool{4: true, 5: true} // until each is deleted
	m.tun.beforeRemoveSlot = func(s *slot) {
		r, err := m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
		if err != nil {
			t.Errorf("acquire during the removal of slot %d: %v", s.index, err)
			return
		}
		if removing[r.Index] {
			t.Errorf("handed out index %d while it was being removed", r.Index)
		}
		if err := os.MkdirAll(r.Path, 0o755); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(filepath.Join(r.Path, "mine"), []byte("x"), 0o644); err != nil {
			t.Error(err)
		}
		got = append(got, r)
		delete(removing, s.index) // gcSlots deletes it right after this hook
	}
	if err := m.gcSlots(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("%d acquisitions during the removal, want 2", len(got))
	}
	for _, r := range got {
		if _, err := os.Stat(filepath.Join(r.Path, "mine")); err != nil {
			t.Errorf("slot %d's files were deleted under it: %v", r.Index, err)
		}
	}
}

// Adversarial Scenario 9: Mac sparse VM disk floor under concurrent slot
// creation. Even when the Linux VM guest disk looks roomy (200 GiB free),
// slotRoom must clamp available headroom to HostFree - proto.VMHostDiskFloor
// so a burst of slot creations cannot breach the Mac's 30 GiB host disk floor.
func TestConcurrentSlotCreationRespectsVMHostDiskFloor(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	hostFree := proto.VMHostDiskFloor + 15*gib // 15 GiB above 30 GiB floor
	te := newTestEnv(t, func(o *Options, _ *tunables) {
		o.SlotsPerRepo = 14
		o.VMDisk = func() *proto.VMHostDisk {
			return &proto.VMHostDisk{
				Time:      now,
				Files:     []string{"/Users/test/.colima/_lima/default/diffdisk"},
				HostFree:  hostFree,
				HostTotal: 500 * gib,
				Apparent:  200 * gib,
				Allocated: 100 * gib, // sparse: Grow() = 100 GiB > HostFree -> Bounds() == true
			}
		}
	})
	m := te.m
	m.now = func() time.Time { return now }
	m.pool.now = m.now
	m.ct.mu.Lock()
	m.ct.diskFree = 180 * gib
	m.ct.diskTotal = 200 * gib
	m.ct.diskAt = now
	m.ct.mu.Unlock()

	repo := strings.Repeat("ef", 32)
	// Fill the 4 base slots with 10 GiB each so the pool knows the repo size.
	for i := 0; i < 4; i++ {
		s, err := m.pool.acquire(context.Background(), repo, "", locVolume)
		if err != nil {
			t.Fatalf("base slot %d: %v", i, err)
		}
		m.pool.setManifest(s, tenGiB)
	}
	// Guest disk has 180 GiB free (plenty for 10 extra slots!), but Mac host
	// only has 15 GiB above VMHostDiskFloor -> only 1 extra 10 GiB slot fits!
	made := 0
	for i := 0; i < 8; i++ {
		if _, err := tryAcquire(m.pool, repo, locVolume); err == nil {
			made++
		}
	}
	if made != 1 {
		t.Fatalf("made %d extra slots with 15 GiB above Mac host disk floor (10 GiB/slot), want exactly 1", made)
	}
	// Drop host free right to the floor: zero additional headroom.
	hostFree = proto.VMHostDiskFloor
	free, res, _, ok := m.slotRoom(locVolume)
	if !ok || free-res > 0 {
		t.Fatalf("at VMHostDiskFloor: slotRoom returned free=%d res=%d ok=%v, want 0 headroom", free, res, ok)
	}
}

// Review BUG 7: when the Mac host disk reading is older (t=0, 15 GiB headroom)
// than the guest reading (t=20s, 12 GiB headroom) and a 10 GiB slot was filled
// in between (t=10s), slotRoom must conservatively retain the older host
// timestamp (t=0) whenever h.Bounds() is true so the 10 GiB slot is charged
// against the 15 GiB host headroom and a second 10 GiB slot cannot breach
// VMHostDiskFloor.
func TestSlotRoomRetainsOlderHostTimestampWhenHostBounds(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	now := t0
	te := newTestEnv(t, func(o *Options, _ *tunables) {
		o.SlotsPerRepo = 14
		o.DiskReserve = 25 * gib
		o.VMDisk = func() *proto.VMHostDisk {
			return &proto.VMHostDisk{
				Time:      t0, // older host reading: 15 GiB above floor
				Files:     []string{"/Users/test/.colima/_lima/default/diffdisk"},
				HostFree:  proto.VMHostDiskFloor + 15*gib,
				HostTotal: 500 * gib,
				Apparent:  200 * gib,
				Allocated: 100 * gib, // Grow() = 100 GiB > HostFree -> Bounds() == true
			}
		}
	})
	m := te.m
	m.now = func() time.Time { return now }
	m.pool.now = m.now
	m.ct.mu.Lock()
	m.ct.diskFree = 37 * gib // 12 GiB guest headroom (< 15 GiB host headroom)
	m.ct.diskTotal = 200 * gib
	m.ct.diskAt = t0.Add(-time.Second)
	m.ct.mu.Unlock()

	repo := strings.Repeat("aa", 32)
	// Fill 4 base slots at t=t0-2s (before both readings).
	now = t0.Add(-2 * time.Second)
	for i := 0; i < 4; i++ {
		s, err := m.pool.acquire(context.Background(), repo, "", locVolume)
		if err != nil {
			t.Fatalf("base slot %d: %v", i, err)
		}
		m.pool.setManifest(s, tenGiB)
	}
	// At t=t0+10s, create and fill a 5th 10 GiB slot (after host reading t0!).
	now = t0.Add(10 * time.Second)
	s5, err := tryAcquire(m.pool, repo, locVolume)
	if err != nil {
		t.Fatalf("5th slot should fit: %v", err)
	}
	m.pool.setManifest(s5, tenGiB)

	// At t=t0+20s, guest reading refreshes showing 12 GiB headroom (< 15 GiB host),
	// while host reading is STILL at t0 (has not seen the 10 GiB 5th slot yet!).
	now = t0.Add(20 * time.Second)
	m.ct.mu.Lock()
	m.ct.diskFree = 37 * gib
	m.ct.diskAt = now
	m.ct.mu.Unlock()

	_, _, at, ok := m.slotRoom(locVolume)
	if !ok || !at.Equal(t0) {
		t.Fatalf("slotRoom timestamp = %v (ok=%v), want older host timestamp %v", at, ok, t0)
	}
	// Because at == t0, the 10 GiB slot created at t0+10s is charged against the
	// 12 GiB headroom -> a 6th 10 GiB slot must be REFUSED!
	if _, err := tryAcquire(m.pool, repo, locVolume); err == nil {
		t.Fatal("6th 10 GiB slot was created despite only 5 GiB remaining above Mac VMHostDiskFloor!")
	}
}
