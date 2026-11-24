package execenv

import (
	"context"
	"os"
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
		t.Fatalf("reserve with disk_reserve 8 under floor 10 = %d, want 10", got)
	}
	m.opts.DiskReserve = 20
	if got := m.reserveFor(1000); got != 20 {
		t.Fatalf("reserve with disk_reserve 20 over floor 10 = %d, want 20", got)
	}
	m.opts.DiskReserve, m.opts.DiskFloor = 0, 0
	total := int64(148) << 30
	if got, want := m.reserveFor(total), max(diskReserve(total), diskFloor(total)); got != want {
		t.Fatalf("automatic reserve = %d, want %d", got, want)
	}
	m.opts.DiskReserve = 8 << 30 // floor automatic: 10 GiB on a 148 GiB disk
	if got := m.reserveFor(total); got != diskFloor(total) || got != 10<<30 {
		t.Fatalf("reserve with disk_reserve 8 GiB on a 148 GiB disk = %d, want the 10 GiB floor", got)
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
