package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A slot a job with fsync off used before the last boot of its machine is
// cleared before it is handed out again; slots no such job used, and slots
// of the same boot, keep their files (SPEC §6.8).
func TestSlotsClearedWhenBootIDChanges(t *testing.T) {
	var boot atomic.Value
	boot.Store("boot-A")
	te := newTestEnv(t, func(o *Options, tun *tunables) {
		o.FsyncOff = true
		tun.bootID = func(slotLoc) string { return boot.Load().(string) }
	})
	ctx := context.Background()
	acquire := func() (proto.SlotRef, *slot) {
		t.Helper()
		ref, err := te.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		s, err := te.m.pool.lookup(ref)
		if err != nil {
			t.Fatal(err)
		}
		return ref, s
	}
	// two slots, both with kept files (a node_modules); only one was used
	// by a job with fsync off
	refA, sA := acquire()
	refB, _ := acquire()
	for _, ref := range []proto.SlotRef{refA, refB} {
		dir := filepath.Join(ref.Path, "node_modules")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "kept"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := te.m.markFsyncOff(ctx, sA); err != nil {
		t.Fatal(err)
	}
	te.m.ReleaseSlot(refA)
	te.m.ReleaseSlot(refB)
	kept := func(ref proto.SlotRef) bool {
		_, err := os.Stat(filepath.Join(ref.Path, "node_modules", "kept"))
		return err == nil
	}
	hold := func() (proto.SlotRef, proto.SlotRef) { // both slots at once
		a, _ := acquire()
		b, _ := acquire()
		return a, b
	}

	// same boot (a daemon restart, not a crash): nothing is touched
	a, b := hold()
	if !kept(a) || !kept(b) {
		t.Fatalf("same boot: files cleared (a %v, b %v)", kept(a), kept(b))
	}
	te.m.ReleaseSlot(a)
	te.m.ReleaseSlot(b)

	// a restart of the daemon reads the marks from disk
	te2 := newTestEnv(t, func(o *Options, tun *tunables) {
		o.StateDir = te.m.opts.StateDir
		o.FsyncOff = true
		tun.bootID = func(slotLoc) string { return boot.Load().(string) }
	})
	boot.Store("boot-B")
	var cleared, untouched int
	var refs []proto.SlotRef
	for range 2 {
		ref, err := te2.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		refs = append(refs, ref)
		if kept(ref) {
			untouched++
		} else {
			cleared++
		}
	}
	if cleared != 1 || untouched != 1 {
		t.Fatalf("after a reboot: %d slots cleared, %d untouched; want the one an fsync-off job used cleared and the other untouched", cleared, untouched)
	}
	if !strings.Contains(te2.log.buf.String(), "fsync off ran in it before the last boot") {
		t.Errorf("the clearing is not logged:\n%s", te2.log.buf.String())
	}
	// the mark is gone: the slot is clean in boot B
	for _, r := range refs {
		te2.m.ReleaseSlot(r)
	}
	for range 2 {
		ref, _ := te2.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
		defer te2.m.ReleaseSlot(ref)
		var meta slotMeta
		s, _ := te2.m.pool.lookup(ref)
		readJSON(te2.m.pool.metaPath(s), &meta)
		if meta.NoFsyncBoot != "" && meta.NoFsyncBoot != "boot-B" {
			t.Errorf("slot mark %q after the reboot", meta.NoFsyncBoot)
		}
	}
}

// A boot ID that cannot be read marks the slot so it is cleared at its
// next use, never kept on a guess.
func TestSlotMarkWithUnreadableBootID(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) {
		o.FsyncOff = true
		tun.bootID = func(slotLoc) string { return "" }
	})
	ctx := context.Background()
	ref, _ := te.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
	s, _ := te.m.pool.lookup(ref)
	if err := te.m.markFsyncOff(ctx, s); err != nil {
		t.Fatal(err)
	}
	if s.meta.NoFsyncBoot != tornMark {
		t.Fatalf("mark = %q, want %q", s.meta.NoFsyncBoot, tornMark)
	}
	f := filepath.Join(ref.Path, "kept")
	os.WriteFile(f, []byte("x"), 0o644)
	te.m.ReleaseSlot(ref)
	ref, _ = te.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
	if _, err := os.Stat(f); err == nil {
		t.Errorf("a slot marked with an unreadable boot ID kept its files")
	}
}

// What the filter treats as durable: the shared caches and tools and a
// shared home; the workspace is the job's even when the home is the same
// directory or contains it; a fresh home dies with the job.
func TestFsyncRulesForTheJob(t *testing.T) {
	cases := []struct {
		root, home string
		fresh      bool
		real       map[string]bool
	}{
		{"/work/p", "/home/u", false, map[string]bool{"/kran/cache/gomod/a": true, "/kran/tools/x": true, "/home/u/.npmrc": true, "/work/p/f": false, "/tmp/f": false}},
		{"/home/u", "/home/u", false, map[string]bool{"/home/u/f": false, "/kran/cache/x": true}},
		{"/home/u/proj", "/home/u", false, map[string]bool{"/home/u/.cache/z": true, "/home/u/proj/n": false}},
		{"/work/p", "/work/p", true, map[string]bool{"/work/p/f": false, "/kran/cache/x": true}},
		{"/work/p", "/home/u", true, map[string]bool{"/home/u/f": false}},
	}
	for _, c := range cases {
		r, ok := parseFsyncRules(fsyncRulesFor(c.root, c.home, c.fresh))
		if !ok {
			t.Fatalf("%+v: rules refused", c)
		}
		for p, want := range c.real {
			if got := r.isReal(p); got != want {
				t.Errorf("root %s home %s fresh %v: isReal(%s) = %v, want %v", c.root, c.home, c.fresh, p, got, want)
			}
		}
	}
}

// When the mark cannot be written the job must not run with fsync off, and
// the slot is not marked in memory either.
func TestMarkFsyncOffFailsWhenTheMarkCannotBeWritten(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) {
		o.FsyncOff = true
		tun.bootID = func(slotLoc) string { return "boot-A" }
	})
	ctx := context.Background()
	ref, _ := te.m.AcquireSlot(ctx, testRepo, "", proto.RuntimeNative)
	s, _ := te.m.pool.lookup(ref)
	dir := te.m.pool.l.repoSlots(testRepo)
	os.Chmod(dir, 0o500)
	defer os.Chmod(dir, 0o700)
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	if err := te.m.markFsyncOff(ctx, s); err == nil {
		t.Fatal("markFsyncOff succeeded in a directory that cannot be written")
	}
	if s.meta.NoFsyncBoot != "" {
		t.Errorf("the slot is marked in memory (%q) though the mark is not on disk", s.meta.NoFsyncBoot)
	}
}

// A marked slot's metadata is written through a synced file and directory
// and reads back whole.
func TestWriteSlotMetaWithMarkRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "0.json")
	if err := writeSlotMeta(path, slotMeta{Hint: "wt", NoFsyncBoot: "boot-A"}); err != nil {
		t.Fatal(err)
	}
	var got slotMeta
	if err := readJSON(path, &got); err != nil || got.NoFsyncBoot != "boot-A" || got.Hint != "wt" {
		t.Fatalf("read back %+v, %v", got, err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(path)); len(ents) != 1 {
		t.Errorf("a temp file was left: %v", ents)
	}
}

// An unreadable boot ID is read again before a slot is cleared.
func TestRetryRead(t *testing.T) {
	n := 0
	got := retryRead(3, time.Millisecond, func() string {
		n++
		if n < 3 {
			return ""
		}
		return "id"
	})
	if got != "id" || n != 3 {
		t.Errorf("got %q after %d reads", got, n)
	}
	if got := retryRead(3, time.Millisecond, func() string { return "" }); got != "" {
		t.Errorf("got %q for an unreadable ID", got)
	}
}
