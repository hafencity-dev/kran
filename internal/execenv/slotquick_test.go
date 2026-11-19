package execenv

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A slot passed from one worktree to another keeps a file whose size and
// nanosecond mtime equal the new manifest's (copied trees with preserved
// times, pinned mtimes) while its content differs (review round 2 (i)).
// The commit writes it: the slot's last committed hash differs. After a
// restart, when that manifest is not known and another worktree held the
// slot last, matching files are hashed.
func TestSlotPassedBetweenWorktreesGetsItsOwnContent(t *testing.T) {
	ctx := context.Background()
	te := newTestEnv(t)
	repo := testRepo
	read := func(ref proto.SlotRef) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(ref.Path, "f"))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	acquire := func(m *manager, hint string) proto.SlotRef {
		t.Helper()
		ref, err := m.AcquireSlot(ctx, repo, hint, proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	a := acquire(te.m, "wt-a")
	te.commit(a, repo, map[string]string{"f": "content a"})
	te.m.ReleaseSlot(a)
	b := acquire(te.m, "wt-b")
	if b.Path != a.Path {
		t.Fatalf("wt-b got %s, not the slot wt-a released (%s)", b.Path, a.Path)
	}
	te.commit(b, repo, map[string]string{"f": "content b"}) // same size, same mtime
	if got := read(b); got != "content b" {
		t.Fatalf("wt-b's slot holds %q", got)
	}
	te.m.ReleaseSlot(b)

	// A restart: the slot's last manifest is not known any more.
	o := Options{StateDir: te.dir, NodeName: "testnode", Self: testBinary(t), Namespace: "kran-test", Logf: te.log.logf, DiskFloor: 1, DiskReserve: 1, SlotsPerRepo: proto.BaseSlotsPerRepo}
	m2, err := newManagerWith(o, testTunables())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { te.killAll(m2) })
	te2 := &testEnv{t: t, m: m2, dir: te.dir, log: te.log}
	c := acquire(m2, "wt-c")
	if c.Path != a.Path {
		t.Fatalf("wt-c got %s after the restart, not %s", c.Path, a.Path)
	}
	te2.commit(c, repo, map[string]string{"f": "content c"})
	if got := read(c); got != "content c" {
		t.Fatalf("after a restart, wt-c's slot holds %q", got)
	}
}

// The quick check's exceptions: only files whose hash in the slot's last
// commit differs (or that it lacked); nothing to hash when that commit is
// known; everything matching when it is not and another worktree held it.
func TestQuickCheckFor(t *testing.T) {
	prev := &proto.Manifest{Entries: []proto.ManifestEntry{
		{Path: "same", Kind: proto.EntryFile, Hash: "h1"},
		{Path: "changed", Kind: proto.EntryFile, Hash: "h2"},
	}}
	next := &proto.Manifest{Entries: []proto.ManifestEntry{
		{Path: "same", Kind: proto.EntryFile, Hash: "h1"},
		{Path: "changed", Kind: proto.EntryFile, Hash: "h3"},
		{Path: "new", Kind: proto.EntryFile, Hash: "h4"},
		{Path: "dir", Kind: proto.EntryDir},
	}}
	q := quickCheckFor(prev, next, true)
	if q.hashAll || len(q.stale) != 2 || !q.stale["changed"] || !q.stale["new"] {
		t.Fatalf("with the last commit known: %+v", q)
	}
	if q := quickCheckFor(nil, next, true); !q.hashAll {
		t.Fatalf("unknown last commit, another worktree: %+v", q)
	}
	if q := quickCheckFor(nil, next, false); q.hashAll || q.stale != nil {
		t.Fatalf("unknown last commit, the same worktree: %+v", q)
	}
}

// A slot the reaper released (acquired and unused for too long) and that
// was acquired again: the first holder's ref acts on nothing, so its late
// commit, start or release never touches the new holder's slot (review
// round 2 (i), the second path). A ref without a generation (an older
// node's) is taken as before.
func TestStaleSlotRefActsOnNothing(t *testing.T) {
	ctx := context.Background()
	te := newTestEnv(t)
	repo := testRepo
	first, err := te.m.AcquireSlot(ctx, repo, "wt-a", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	s, err := te.m.pool.lookup(first)
	if err != nil {
		t.Fatal(err)
	}
	te.m.pool.release(s) // what the reaper does
	second, err := te.m.AcquireSlot(ctx, repo, "wt-b", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	if second.Path != first.Path || second.Gen == first.Gen || first.Gen == 0 {
		t.Fatalf("refs %+v and %+v", first, second)
	}
	mf := &proto.Manifest{RepoID: repo}
	if err := te.m.Commit(ctx, first, mf); err == nil {
		t.Fatal("the first holder's commit went into the second holder's slot")
	}
	if _, err := te.m.Start(ctx, StartRequest{Spec: proto.JobSpec{ID: newJobID(), Argv: []string{"true"}}, Slot: first, Runtime: proto.RuntimeNative}); err == nil {
		t.Fatal("the first holder's job started in the second holder's slot")
	}
	te.m.ReleaseSlot(first)
	if _, err := te.m.pool.lookup(second); err != nil {
		t.Fatalf("the first holder's release freed the second's slot: %v", err)
	}
	old := second
	old.Gen = 0
	if err := te.m.Commit(ctx, old, mf); err != nil {
		t.Fatalf("a ref without a generation: %v", err)
	}
}
