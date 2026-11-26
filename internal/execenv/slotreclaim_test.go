package execenv

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Under disk pressure idle slots go, least recently used first, until the
// reserve is back; a slot in use stays.
func TestReclaimSlotsLRU(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
	var refs []proto.SlotRef
	for i := 0; i < 4; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	// Released at different times: slot 2 oldest, then 0; 1 newest; 3 stays busy.
	for _, i := range []int{2, 0, 1} {
		clock = clock.Add(time.Hour)
		m.ReleaseSlot(refs[i])
	}
	m.opts.DiskReserve = 100
	// Each removal frees 40 bytes: from 20 free, two reach the reserve.
	free := int64(20)
	m.reclaimSlots(ctx, locHost, "the disk", func() (int64, int64, error) {
		f := free
		free += 40
		return f, 1000, nil
	})
	var removed []string
	for _, r := range refs {
		if _, err := os.Stat(r.Path); err != nil {
			removed = append(removed, r.Path[len(r.Path)-1:])
		}
	}
	if strings.Join(removed, ",") != "0,2" {
		t.Fatalf("removed slots %v, want the two least recently used (2, then 0)", removed)
	}
	log := te.log.String()
	if !strings.Contains(log, "removing idle slot") {
		t.Errorf("not logged:\n%s", log)
	}
	// Still short: everything idle goes, the busy slot never.
	free = -1000
	m.reclaimSlots(ctx, locHost, "the disk", func() (int64, int64, error) { return free, 1000, nil })
	if _, err := os.Stat(refs[1].Path); err == nil {
		t.Error("idle slot 1 kept under pressure")
	}
	if _, err := os.Stat(refs[3].Path); err != nil {
		t.Errorf("busy slot removed: %v", err)
	}
	if !strings.Contains(te.log.String(), "no idle slot is left") {
		t.Errorf("not logged:\n%s", te.log.String())
	}
}

// Above the floor a slot used within slotReclaimMinIdle stays: the next
// job would sync the whole workspace again. Below the floor it goes.
func TestReclaimSlotsKeepsRecentAboveFloor(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
	var refs []proto.SlotRef
	for i := 0; i < 2; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	m.ReleaseSlot(refs[0])
	clock = clock.Add(time.Hour)
	m.ReleaseSlot(refs[1]) // used just now
	clock = clock.Add(5 * time.Minute)
	m.opts.DiskReserve, m.opts.DiskFloor = 100, 10
	space := func(free int64) func() (int64, int64, error) {
		return func() (int64, int64, error) { return free, 1000, nil }
	}
	m.reclaimSlots(ctx, locHost, "the disk", space(50))
	if _, err := os.Stat(refs[0].Path); err == nil {
		t.Error("slot idle for an hour kept under pressure")
	}
	if _, err := os.Stat(refs[1].Path); err != nil {
		t.Fatalf("slot used 5 minutes ago removed above the floor: %v", err)
	}
	m.reclaimSlots(ctx, locHost, "the disk", space(5))
	if _, err := os.Stat(refs[1].Path); err == nil {
		t.Error("recent slot kept below the floor")
	}
}

func TestParseDF(t *testing.T) {
	free, total, err := parseDF("     Avail        1B-blocks\n10276630528 103865303040\n")
	if err != nil || free != 10276630528 || total != 103865303040 {
		t.Fatalf("%d %d %v", free, total, err)
	}
	if _, _, err := parseDF("garbage"); err == nil {
		t.Error("garbage parsed")
	}
}

// A configured reserve under the disk's floor counts as the floor: with
// disk_reserve 8 and floor 10 (mariuspc 2026-11-24, in GiB), idle slots go
// while the disk has less than 10 free, not only below 8.
func TestReserveNeverBelowTheFloor(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	m.opts.DiskReserve, m.opts.DiskFloor = 8, 10
	if got := m.reserveFor(1000); got != 10 {
		t.Errorf("reserve with disk_reserve 8 under floor 10 = %d, want 10", got)
	}
	m.opts.DiskReserve = 20
	if got := m.reserveFor(1000); got != 20 {
		t.Errorf("reserve with disk_reserve 20 over floor 10 = %d, want 20", got)
	}
	m.opts.DiskReserve, m.opts.DiskFloor = 0, 0
	total := int64(148) << 30
	if got, want := m.reserveFor(total), total/5; got != want { // 29.6 GiB: max(25 GiB, 20 %)
		t.Errorf("automatic reserve on a 148 GiB disk = %d, want %d (20 %%)", got, want)
	}
	m.opts.DiskReserve = 8 << 30 // floor automatic: 10 GiB on a 148 GiB disk
	if got := m.reserveFor(total); got != 10<<30 {
		t.Errorf("reserve with disk_reserve 8 GiB on a 148 GiB disk = %d, want the 10 GiB floor", got)
	}

	ctx := context.Background()
	ref, err := m.AcquireSlot(ctx, testRepo, "wta", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"f": "x"})
	m.ReleaseSlot(ref)
	m.opts.DiskReserve, m.opts.DiskFloor = 8, 10
	free := int64(9) // above the configured reserve, below the floor
	m.reclaimSlots(ctx, locHost, "the disk", func() (int64, int64, error) {
		f := free
		free += 40
		return f, 1000, nil
	})
	if _, err := os.Stat(ref.Path); err == nil {
		t.Fatal("idle slot kept with 9 free under the floor of 10 (disk_reserve 8)")
	}
}

// What a job leaves behind does not hold a slot: a directory without write
// (0500) or search/read bit and a read-only file inside are deleted by the
// helper's removal (macbook-main 2026-11-24: "openfdat ... permission
// denied" on the same slot every pass).
func TestRemoveTreeForceDeletesWhatJobsLeave(t *testing.T) {
	root := filepath.Join(t.TempDir(), "slot")
	for _, d := range []string{"a/ro", "a/none", "a/ro/deeper"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(root, "a/ro/f"), []byte("x"), 0o400)
	os.WriteFile(filepath.Join(root, "a/ro/deeper/g"), []byte("x"), 0o400)
	os.WriteFile(filepath.Join(root, "a/none/h"), []byte("x"), 0o400)
	for _, d := range []struct {
		p string
		m os.FileMode
	}{{"a/ro/deeper", 0o500}, {"a/ro", 0o500}, {"a/none", 0o000}} {
		if err := os.Chmod(filepath.Join(root, d.p), d.m); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // if the test fails, leave nothing the cleanup cannot remove
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	if err := removeTreeForce(root); err != nil {
		t.Fatalf("removeTreeForce: %v", err)
	}
	if _, err := os.Lstat(root); !os.IsNotExist(err) {
		t.Fatalf("slot still there: %v", err)
	}
	// Through the helper's request, as the volume layout runs it.
	root2 := filepath.Join(t.TempDir(), "repoid", "0")
	os.MkdirAll(filepath.Join(root2, "d"), 0o755)
	os.WriteFile(filepath.Join(root2, "d", "f"), []byte("x"), 0o400)
	os.Chmod(filepath.Join(root2, "d"), 0o500)
	base := filepath.Dir(filepath.Dir(root2))
	rid := filepath.Base(filepath.Dir(root2))
	toApply, hostW := io.Pipe()
	var out bytes.Buffer
	go func() { writeAFJSON(hostW, afReq, applyReq{Op: "remove", Slot: rid + "/0"}); hostW.Close() }()
	serveApply(base, toApply, &out)
	if _, b, _ := readAF(&out); !strings.Contains(string(b), `"ok":true`) {
		t.Fatalf("remove through the helper: %s", b)
	}
	if _, err := os.Lstat(root2); !os.IsNotExist(err) {
		t.Fatalf("slot still there: %v", err)
	}
}

// A slot that cannot be deleted is skipped, with a back-off, and the next
// idle slot is taken in the same pass; it is logged once, not every pass.
// (The old code returned at the first failure and picked the same least
// recently used slot again on every pass.)
func TestReclaimSkipsASlotThatCannotBeDeleted(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
	var refs []proto.SlotRef
	for i := 0; i < 3; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	for _, i := range []int{1, 0, 2} { // slot 1 is the least recently used
		clock = clock.Add(time.Hour)
		m.ReleaseSlot(refs[i])
	}
	stuck := refs[1].Path
	m.tun.removeSlotErr = func(s *slot) error {
		if m.pool.hostPath(s) == stuck {
			return errors.New("apply: openfdat: permission denied")
		}
		return nil
	}
	m.opts.DiskReserve, m.opts.DiskFloor = 100, 10
	short := func() (int64, int64, error) { return 5, 1000, nil } // below the floor: everything idle may go
	m.reclaimSlots(ctx, locHost, "the disk", short)
	if _, err := os.Stat(stuck); err != nil {
		t.Fatalf("the undeletable slot vanished: %v", err)
	}
	for _, i := range []int{0, 2} {
		if _, err := os.Stat(refs[i].Path); err == nil {
			t.Errorf("idle slot %d was not taken after the stuck one", i)
		}
	}
	// The next passes leave it alone and say nothing more about it.
	clock = clock.Add(time.Minute)
	n := strings.Count(te.log.String(), "permission denied")
	m.reclaimSlots(ctx, locHost, "the disk", short)
	m.reclaimSlots(ctx, locHost, "the disk", short)
	if got := strings.Count(te.log.String(), "permission denied"); got != n || n != 1 {
		t.Errorf("the failure is logged %d times (was %d), want once per back-off:\n%s", got, n, te.log.String())
	}
	// After the back-off it is tried again, and the back-off doubles.
	clock = clock.Add(slotStuckBackoff + time.Minute)
	m.reclaimSlots(ctx, locHost, "the disk", short)
	if got := strings.Count(te.log.String(), "permission denied"); got != 2 {
		t.Errorf("not tried again after the back-off (%d logs)", got)
	}
	// Once it can be deleted, it goes and the record is dropped.
	m.tun.removeSlotErr = nil
	clock = clock.Add(slotStuckBackoff*2 + time.Minute)
	m.reclaimSlots(ctx, locHost, "the disk", short)
	if _, err := os.Stat(stuck); err == nil {
		t.Error("the slot stayed after it could be deleted")
	}
}

// The pass stays bounded by slotReclaimMax even when every slot fails.
func TestReclaimFailuresStayBounded(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	m.opts.DiskReserve, m.opts.DiskFloor = 100, 10
	var refs []proto.SlotRef
	for i := 0; i < 3; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	for _, r := range refs {
		m.ReleaseSlot(r)
	}
	calls := 0
	m.tun.removeSlotErr = func(*slot) error { calls++; return errors.New("rm: cannot remove: Permission denied") }
	m.reclaimSlots(ctx, locHost, "the disk", func() (int64, int64, error) { return 5, 1000, nil })
	if calls != 3 || m.pool.evictLRUSkipping(locHost, time.Time{}, m.slotStuck) != nil {
		t.Errorf("tried %d slots; every failed slot must be skipped afterwards", calls)
	}
}
