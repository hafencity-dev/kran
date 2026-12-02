package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job's nested root container left entries of uid 0 in a slot; the sync,
// which is not root, could not delete them and the next job given the slot
// failed before it started (2026-12-02). These tests hold the cure:
// repairSlotOwner's confinement, withOwnerRepair's decision, and what Diff,
// Commit and the pool do with a slot that cannot be repaired.

const ownerRepo = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type chownRec struct {
	t     *testing.T
	paths []string // the path of what each call changed, resolved through /proc/self/fd
	inos  []uint64 // and its inode
	nlink []uint64
}

// chown records the inode the descriptor stands for (the walk changes
// descriptors, never names).
func (r *chownRec) chown(fd int, uid, gid int) error {
	if r.t != nil {
		r.t.Helper()
	}
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	r.paths = append(r.paths, p)
	r.inos = append(r.inos, uint64(st.Ino))
	r.nlink = append(r.nlink, uint64(st.Nlink))
	return nil
}

// needWalk skips a test of the repair walk where it does not run.
func needWalk(t *testing.T) {
	t.Helper()
	if !ownerWalkSupported {
		t.Skip("the repair walk runs on Linux only")
	}
}

// runRepair is repairSlotOwner as the unit tests call it.
func runRepair(base, sub string, uid, gid int, chown func(fd int, uid, gid int) error) (ownerRepair, error) {
	return repairSlotOwner(base, sub, repairOpts{Uid: uid, Gid: gid, Chown: chown})
}

func mkfile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every entry below the slot is given back, the symlinks themselves and not
// what they point at; nothing outside the slot (another slot, a directory a
// symlink of the slot points to, a file it points to) is touched or even
// entered.
func TestRepairSlotOwnerStaysInsideTheSlot(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "a.txt"), "a")
	mkfile(t, filepath.Join(slot, ".proof", "out", "x.json"), "x")
	mkfile(t, filepath.Join(slot, "src", "deep", "er", "f.go"), "f")
	outside := filepath.Join(base, "outside")
	mkfile(t, filepath.Join(outside, "secret.txt"), "s")
	mkfile(t, filepath.Join(outside, "sub", "more.txt"), "m")
	sibling := filepath.Join(base, ownerRepo, "1")
	mkfile(t, filepath.Join(sibling, "other.txt"), "o")
	if err := os.Symlink(outside, filepath.Join(slot, "link-to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(slot, "link-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../1", filepath.Join(slot, "link-to-sibling")); err != nil {
		t.Fatal(err)
	}

	rec := &chownRec{}
	// Every entry is foreign to this owner.
	rep, err := runRepair(base, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec.chown)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range rec.paths {
		rel, err := filepath.Rel(slot, p)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("chown reached %s, outside the slot %s", p, slot)
		}
		got = append(got, rel)
	}
	sort.Strings(got)
	want := []string{".", ".proof", ".proof/out", ".proof/out/x.json", "a.txt", "link-to-dir", "link-to-file", "link-to-sibling", "src", "src/deep", "src/deep/er", "src/deep/er/f.go"}
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("entries given back:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if rep.Changed != len(want) || len(rep.Sample) != ownerSample {
		t.Fatalf("report %+v, want %d changed and a sample of %d", rep, len(want), ownerSample)
	}
}

// A directory swapped for a symlink to elsewhere between its stat and its
// opening is not entered: nothing outside the slot is given back.
func TestRepairSlotOwnerSurvivesADirectorySwappedForASymlink(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "d", "f"), "f")
	outside := filepath.Join(base, "outside")
	mkfile(t, filepath.Join(outside, "secret.txt"), "s")
	swapped := false
	beforeOwnerOpen = func(rel string) {
		if rel != "d" || swapped {
			return
		}
		swapped = true
		if err := os.RemoveAll(filepath.Join(slot, "d")); err != nil {
			t.Error(err)
		}
		if err := os.Symlink(outside, filepath.Join(slot, "d")); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { beforeOwnerOpen = nil })
	rec := &chownRec{}
	if _, err := runRepair(base, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec.chown); err != nil {
		t.Fatal(err)
	}
	if !swapped {
		t.Fatal("the hook did not run")
	}
	for _, p := range rec.paths {
		if strings.HasPrefix(p, outside) {
			t.Fatalf("followed the swapped directory into %s", p)
		}
	}
}

// What is already the owner's is left alone: only foreign entries are
// given back.
func TestRepairSlotOwnerLeavesOwnEntriesAlone(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "mine.txt"), "m")
	rec := &chownRec{}
	rep, err := runRepair(base, ownerRepo+"/0", os.Getuid(), os.Getgid(), rec.chown)
	if err != nil || rep.Changed != 0 || len(rec.paths) != 0 {
		t.Fatalf("own entries: %+v %v, chowned %v", rep, err, rec.paths)
	}
}

// The slot itself, or the repo directory above it, replaced by a symlink to
// elsewhere is never entered.
func TestRepairSlotOwnerNeverFollowsASymlinkedSlot(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	mkfile(t, filepath.Join(outside, "secret.txt"), "s")
	if err := os.MkdirAll(filepath.Join(base, ownerRepo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, ownerRepo, "0")); err != nil {
		t.Fatal(err)
	}
	rec := &chownRec{}
	if _, err := runRepair(base, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec.chown); err == nil || !(errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)) {
		t.Fatalf("a symlinked slot: %v, want ELOOP or ENOTDIR", err)
	}
	for _, p := range rec.paths {
		if strings.HasPrefix(p, outside) || strings.HasSuffix(p, "/0") {
			t.Fatalf("followed or changed the symlinked slot: %s", p)
		}
	}

	base2 := t.TempDir()
	mkfile(t, filepath.Join(base2, "elsewhere", "0", "f"), "f")
	if err := os.Symlink(filepath.Join(base2, "elsewhere"), filepath.Join(base2, ownerRepo)); err != nil {
		t.Fatal(err)
	}
	rec2 := &chownRec{}
	_, err := runRepair(base2, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec2.chown)
	if err == nil || !(errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)) {
		t.Fatalf("a symlinked repo directory: %v, want ELOOP or ENOTDIR", err)
	}
	if len(rec2.paths) != 0 {
		t.Fatalf("followed the symlinked repo directory: %v", rec2.paths)
	}
}

// Paths that could leave the slot, and owners kran never syncs as, are
// refused before anything is opened.
func TestRepairSlotOwnerRefusesWhatCouldEscape(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	mkfile(t, filepath.Join(base, "victim.txt"), "v")
	mkfile(t, filepath.Join(base, ownerRepo, "0", "f"), "f")
	uid, gid := os.Getuid()+1, os.Getgid()
	for _, sub := range []string{
		ownerRepo + "/../..", ownerRepo + "/..", "../" + ownerRepo + "/0", ownerRepo + "/0/../1", "/etc",
		ownerRepo + "/0/sub", ownerRepo, "", ".", "x y/0", ".hidden/0", ownerRepo + "/00", ownerRepo + "/-1", ownerRepo + "/0\x00",
	} {
		rec := &chownRec{}
		if _, err := runRepair(base, sub, uid, gid, rec.chown); err == nil || len(rec.paths) != 0 {
			t.Errorf("slot %q: err %v, chowned %v: want a refusal", sub, err, rec.paths)
		}
	}
	for _, o := range [][2]int{{0, gid}, {-1, gid}, {uid, -1}} {
		rec := &chownRec{}
		if _, err := runRepair(base, ownerRepo+"/0", o[0], o[1], rec.chown); err == nil || len(rec.paths) != 0 {
			t.Errorf("owner %v: err %v, chowned %v: want a refusal", o, err, rec.paths)
		}
	}
	for _, b := range []string{"relative/base", base + "/../" + filepath.Base(base), base + "/"} {
		rec := &chownRec{}
		if _, err := runRepair(b, ownerRepo+"/0", uid, gid, rec.chown); err == nil || len(rec.paths) != 0 {
			t.Errorf("base %q: err %v, chowned %v: want a refusal", b, err, rec.paths)
		}
	}
}

// A slot that is not there is nothing to repair.
func TestRepairSlotOwnerMissingSlotIsNothing(t *testing.T) {
	needWalk(t)
	rep, err := runRepair(t.TempDir(), ownerRepo+"/0", os.Getuid()+1, os.Getgid(), (&chownRec{}).chown)
	if err != nil || rep.Changed != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	rep, err = runRepair(filepath.Join(t.TempDir(), "gone"), ownerRepo+"/0", os.Getuid()+1, os.Getgid(), (&chownRec{}).chown)
	if err != nil || rep.Changed != 0 {
		t.Fatalf("no base: %+v %v", rep, err)
	}
}

// ---- the decision ----

func denied(what string) error {
	return fmt.Errorf("apply: remove %s: %w", what, unix.EACCES)
}

type repairProbe struct {
	calls int
	rep   ownerRepair
	err   error
}

func (p *repairProbe) hook(ctx context.Context, s *slot) (ownerRepair, error) {
	p.calls++
	return p.rep, p.err
}

// usedSlot is a slot that held files (not fresh).
func usedSlot(t *testing.T, te *testEnv) *slot {
	t.Helper()
	ref := te.slot(ownerRepo, map[string]string{"f": "x"}, proto.RuntimeNative)
	s, err := te.m.pool.lookup(ref)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A step that fails with a permission error on a slot that held files is
// repaired and run again; the second run succeeds, the job never sees it.
func TestOwnerRepairPermissionDeniedRepairsAndRetries(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Changed: 2, Sample: []string{".l255-proof/out", ".l255-proof/out/parser_branch.json"}}}
	te.m.tun.repairOwner = probe.hook
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		if runs == 1 {
			return denied(".l255-proof/out/parser_branch.json")
		}
		return nil
	})
	if err != nil || runs != 2 || probe.calls != 1 {
		t.Fatalf("err %v, runs %d, repairs %d: want success on the second run after one repair", err, runs, probe.calls)
	}
	log := te.log.String()
	for _, want := range []string{".l255-proof/out/parser_branch.json", "gave 2 entries of another user back", "trying the step again"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
}

// The errno an error carried across the helper's answer counts too.
func TestOwnerRepairRecognisesTheHelpersText(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Changed: 1}}
	te.m.tun.repairOwner = probe.hook
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		if runs == 1 {
			return applyFailure(applyResult{Error: "remove .l255-proof/out/parser_branch.json: permission denied", Errno: "EACCES"})
		}
		return nil
	})
	if err != nil || runs != 2 || probe.calls != 1 {
		t.Fatalf("err %v, runs %d, repairs %d", err, runs, probe.calls)
	}
}

// Repair impossible (no root to be had): the slot is out of use, and the
// reason names the entry and what kran did.
func TestOwnerRepairImpossibleTakesTheSlotOutOfUse(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{err: errors.New("no container runtime to get root with (docker is not installed)")}
	te.m.tun.repairOwner = probe.hook
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		return denied(".l255-proof/out/parser_branch.json")
	})
	if !errors.Is(err, ErrSlotUnusable) || runs != 1 || probe.calls != 1 {
		t.Fatalf("err %v, runs %d, repairs %d: want ErrSlotUnusable after one run and one repair", err, runs, probe.calls)
	}
	for _, want := range []string{".l255-proof/out/parser_branch.json", "no container runtime to get root with", "taken out of use", "another is given"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason lacks %q: %v", want, err)
		}
	}
	if !errors.Is(err, unix.EACCES) {
		t.Errorf("the cause is lost: %v", err)
	}
}

// A repair that gave entries back but the step still fails: out of use,
// after one retry only.
func TestOwnerRepairThatDoesNotHelpTakesTheSlotOutOfUse(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Changed: 1, Sample: []string{"x"}}}
	te.m.tun.repairOwner = probe.hook
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		return denied("x/y")
	})
	if !errors.Is(err, ErrSlotUnusable) || runs != 2 || probe.calls != 1 {
		t.Fatalf("err %v, runs %d, repairs %d: want one repair and one retry, then out of use", err, runs, probe.calls)
	}
	if !strings.Contains(err.Error(), "still fails") {
		t.Errorf("the reason: %v", err)
	}
}

// Nothing of another user's found: no retry that cannot help.
func TestOwnerRepairWithNothingToGiveBackDoesNotRetry(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{}
	te.m.tun.repairOwner = probe.hook
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		return denied("x")
	})
	if !errors.Is(err, ErrSlotUnusable) || runs != 1 {
		t.Fatalf("err %v, runs %d", err, runs)
	}
}

// Other failures, and a permission error on a slot that never held files
// (the node's own breakage, not a foreign entry), pass through untouched.
func TestOwnerRepairLeavesOtherFailuresAlone(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Changed: 1}}
	te.m.tun.repairOwner = probe.hook
	other := errors.New("sync to testnode: no space left on device")
	if err := te.m.withOwnerRepair(context.Background(), s, func() error { return other }); err != other || probe.calls != 0 {
		t.Fatalf("a failure that is no permission: %v, repairs %d", err, probe.calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := te.m.withOwnerRepair(ctx, s, func() error { return denied("x") }); errors.Is(err, ErrSlotUnusable) || probe.calls != 0 {
		t.Fatalf("a cancelled step: %v, repairs %d", err, probe.calls)
	}
	fresh, err := te.m.pool.acquire(context.Background(), ownerRepo, "other", locHost)
	if err != nil {
		t.Fatal(err)
	}
	if !te.m.pool.isFresh(fresh) {
		t.Fatal("test setup: the slot is not fresh")
	}
	denial := denied("x")
	if err := te.m.withOwnerRepair(context.Background(), fresh, func() error { return denial }); err != denial || probe.calls != 0 {
		t.Fatalf("a permission error on a fresh slot: %v, repairs %d", err, probe.calls)
	}
}

// ---- Diff, Commit and the pool, with a real permission error ----

// lockSlot makes the slot's directory unreadable to its owner, so the next
// sync of it fails with a real "permission denied" (as an entry of uid 0
// does), and restores it at the end of the test so the temp directory can
// be removed.
func lockSlot(t *testing.T, te *testEnv, ref proto.SlotRef) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission: the failure cannot be made")
	}
	if err := os.Chmod(ref.Path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ref.Path, 0o755) })
	return ref.Path
}

func manifestOf(files map[string]string) *proto.Manifest {
	mf := &proto.Manifest{RepoID: ownerRepo, Root: "/origin/" + ownerRepo}
	mt := time.Date(2025, 1, 2, 3, 4, 5, 6, time.UTC).UnixNano()
	names := make([]string, 0, len(files))
	for p := range files {
		names = append(names, p)
	}
	sort.Strings(names)
	for _, p := range names {
		c := files[p]
		mf.Entries = append(mf.Entries, proto.ManifestEntry{Path: p, Kind: proto.EntryFile, Mode: 0o644, Size: int64(len(c)), MTime: mt, Hash: hashOf(c)})
	}
	return mf
}

func putAll(t *testing.T, m *manager, files map[string]string) {
	t.Helper()
	for _, c := range files {
		if err := m.PutBlob(context.Background(), hashOf(c), int64(len(c)), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
}

// The case of the fault: Diff of a slot with an entry the sync may not
// change fails with "permission denied"; kran gives the entry back and the
// same Diff goes through in the same slot, no job lost.
func TestDiffRepairsTheSlotAndGoesThrough(t *testing.T) {
	te := newTestEnv(t)
	files := map[string]string{"f.txt": "one"}
	ref := te.slot(ownerRepo, files, proto.RuntimeNative)
	te.m.ReleaseSlot(ref)
	ref2, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil || ref2.Index != ref.Index {
		t.Fatalf("%v %+v %+v", err, ref, ref2)
	}
	path := lockSlot(t, te, ref2)
	probe := &repairProbe{rep: ownerRepair{Changed: 1, Sample: []string{"."}}}
	te.m.tun.repairOwner = func(ctx context.Context, s *slot) (ownerRepair, error) {
		os.Chmod(path, 0o755) // what giving the entry back does
		return probe.hook(ctx, s)
	}
	next := map[string]string{"f.txt": "one", "g.txt": "two"}
	putAll(t, te.m, next)
	plan, err := te.m.Diff(context.Background(), ref2, manifestOf(next))
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if plan.Slot != ref2 || !plan.Committed || probe.calls != 1 {
		t.Fatalf("plan %+v, repairs %d: want the same slot, committed, one repair", plan, probe.calls)
	}
	if b, err := os.ReadFile(filepath.Join(path, "g.txt")); err != nil || string(b) != "two" {
		t.Fatalf("g.txt: %q %v", b, err)
	}
}

// A slot that cannot be repaired is taken out of use and Diff hands the job
// a fresh one: the job is not failed, the new ref is in the plan, the old
// slot is never handed out again and does not take a place of the repo's
// cap.
func TestDiffTakesAnUnrepairableSlotOutOfUseAndGivesAnother(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.SlotsPerRepo = 2 })
	files := map[string]string{"f.txt": "one"}
	ref := te.slot(ownerRepo, files, proto.RuntimeNative)
	te.m.ReleaseSlot(ref)
	ref2, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil || ref2.Index != ref.Index {
		t.Fatalf("%v %+v %+v", err, ref, ref2)
	}
	lockSlot(t, te, ref2)
	probe := &repairProbe{err: errors.New("no container runtime to get root with (docker is not installed)")}
	te.m.tun.repairOwner = probe.hook
	next := map[string]string{"f.txt": "one", "g.txt": "two"}
	putAll(t, te.m, next)
	plan, err := te.m.Diff(context.Background(), ref2, manifestOf(next))
	if err != nil {
		t.Fatalf("Diff failed the job: %v", err)
	}
	if plan.Slot.Index == ref2.Index || plan.Slot.RepoID != ownerRepo {
		t.Fatalf("plan slot %+v, want another slot than %+v", plan.Slot, ref2)
	}
	if probe.calls != 1 {
		t.Fatalf("%d repairs", probe.calls)
	}
	// The new slot is the job's: it holds the manifest's files (the blobs
	// were in the store, so Diff committed).
	if !plan.Committed {
		t.Fatalf("plan %+v: the new slot was not brought up to date", plan)
	}
	if b, err := os.ReadFile(filepath.Join(plan.Slot.Path, "g.txt")); err != nil || string(b) != "two" {
		t.Fatalf("g.txt in the new slot: %q %v", b, err)
	}
	if _, err := te.m.pool.lookup(plan.Slot); err != nil {
		t.Fatalf("the job's new slot is not its own: %v", err)
	}
	// The old one is out of use: another acquire never gets it, and it
	// leaves room (SlotsPerRepo is 2: the new slot and one more).
	old, _ := te.m.pool.lookup(ref2)
	if old != nil {
		t.Fatalf("the old slot is still the job's")
	}
	// A failure here is a wait for a place the cap does not give: bounded
	// only so that failing does not hang the run.
	wait, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	third, err := te.m.AcquireSlot(wait, ownerRepo, "wt3", proto.RuntimeNative)
	if err != nil {
		t.Fatalf("the unusable slot took a place of the cap: %v", err)
	}
	if third.Index == ref2.Index || third.Index == plan.Slot.Index {
		t.Fatalf("third slot %d, old %d, new %d", third.Index, ref2.Index, plan.Slot.Index)
	}
	log := te.log.String()
	for _, want := range []string{"no container runtime to get root with", "taken out of use", "the job got slot"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	// The reaper deletes it at once, not after the idle time.
	got := te.m.pool.stale(24*time.Hour, nil)
	if len(got) != 1 || got[0].index != ref2.Index {
		t.Fatalf("stale: %d slots, want the unusable one", len(got))
	}
}

// Commit cannot give another slot (the blobs it writes were sent for this
// one's plan): it takes the slot out of use and answers ErrSlotUnusable,
// which the daemon answers as "busy".
func TestCommitOfAnUnrepairableSlotTakesItOutOfUse(t *testing.T) {
	te := newTestEnv(t)
	files := map[string]string{"f.txt": "one"}
	ref := te.slot(ownerRepo, files, proto.RuntimeNative)
	te.m.ReleaseSlot(ref)
	ref2, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	next := map[string]string{"f.txt": "one", "g.txt": "two"}
	mf := manifestOf(next)
	// Not stored: Diff plans only; Commit does the writing.
	plan, err := te.m.Diff(context.Background(), ref2, mf)
	if err != nil || plan.Committed || len(plan.Missing) == 0 {
		t.Fatalf("plan %+v %v", plan, err)
	}
	putAll(t, te.m, next)
	lockSlot(t, te, ref2)
	te.m.tun.repairOwner = (&repairProbe{err: errors.New("no root")}).hook
	err = te.m.Commit(context.Background(), ref2, mf)
	if !errors.Is(err, ErrSlotUnusable) {
		t.Fatalf("Commit: %v, want ErrSlotUnusable", err)
	}
	// The origin lets the reservation go after the "busy" answer.
	te.m.ReleaseSlot(ref2)
	third, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil || third.Index == ref2.Index {
		t.Fatalf("after the commit, acquire gave %+v %v: the unusable slot %d must not come back", third, err, ref2.Index)
	}
}

// With room for one slot per repo only, the unusable slot does not hold the
// place: the job gets a new slot (its index is the next one).
func TestDiffReplacesTheOnlySlotOfARepo(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.SlotsPerRepo = 1 })
	files := map[string]string{"f.txt": "one"}
	ref := te.slot(ownerRepo, files, proto.RuntimeNative)
	te.m.ReleaseSlot(ref)
	ref2, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	lockSlot(t, te, ref2)
	te.m.tun.repairOwner = (&repairProbe{err: errors.New("no root")}).hook
	mf := manifestOf(files)
	// With the one slot out of use, the replacement is a new index, which
	// the cap allows (the unusable slot does not count), and it is empty.
	plan, err := te.m.Diff(context.Background(), ref2, mf)
	if err != nil || plan.Slot.Index == ref2.Index {
		t.Fatalf("plan %+v %v", plan, err)
	}
}

// A permission error on a slot the node's own user cannot even make (a
// fresh slot) is not turned into a slot swap: it fails as before and counts.
func TestDiffOfAFreshSlotWithAPermissionErrorFailsAsBefore(t *testing.T) {
	te := newTestEnv(t)
	ref, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ref.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	lockSlot(t, te, ref)
	probe := &repairProbe{rep: ownerRepair{Changed: 1}}
	te.m.tun.repairOwner = probe.hook
	_, err = te.m.Diff(context.Background(), ref, manifestOf(map[string]string{"f": "x"}))
	if err == nil || errors.Is(err, ErrSlotUnusable) || probe.calls != 0 {
		t.Fatalf("err %v, repairs %d: want the plain failure", err, probe.calls)
	}
}

// ---- the helper's op and its argv ----

// The throwaway container of a host slot's repair mounts only that slot,
// drops every capability but the three the walk needs, has no network and a
// read-only root.
func TestHostRepairContainerMountsOnlyThatSlot(t *testing.T) {
	te := newTestEnv(t)
	args := te.m.hostRepairArgs("kran-runner:x", "/state/slots/"+ownerRepo+"/0", ownerRepo+"/0")
	joined := strings.Join(args, " ")
	for _, want := range []string{"--network none", "--cap-drop ALL", "--cap-add CHOWN", "--cap-add DAC_OVERRIDE", "--cap-add FOWNER", "--read-only",
		"--security-opt no-new-privileges", "--pull=never", "type=bind,src=/state/slots/" + ownerRepo + "/0,dst=/slot/" + ownerRepo + "/0", "internal apply --base /slot"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the container lacks %q: %s", want, joined)
		}
	}
	mounts := 0
	for _, a := range args {
		if strings.HasPrefix(a, "type=") {
			mounts++
		}
		if strings.Contains(a, "docker.sock") || a == "--privileged" || a == "--network=host" {
			t.Errorf("unexpected argument %q", a)
		}
	}
	if mounts != 1 {
		t.Errorf("%d mounts, want only the slot", mounts)
	}
}

// The helper's repair op runs as root only: a helper run as a user refuses
// and says so, and touches nothing.
func TestApplyRepairOpRefusesToRunAsAUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root the op would really chown")
	}
	base := t.TempDir()
	mkfile(t, filepath.Join(base, ownerRepo, "0", "f"), "f")
	var out strings.Builder
	var in strings.Builder
	if err := writeAFJSON(&in, afReq, applyReq{Op: "repair", Slot: ownerRepo + "/0", Uid: os.Getuid() + 1, Gid: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if err := serveApply(base, strings.NewReader(in.String()), &out); err != nil {
		t.Fatal(err)
	}
	_, payload, err := readAF(strings.NewReader(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	// Not root: it refuses, saying so.
	if !strings.Contains(string(payload), "repair needs root") {
		t.Fatalf("first frame %s: want the refusal to run as a user", payload)
	}
}

// ---- the slot's identity (host slots: the engine resolves a bind source) ----

// A slot that is a symlink, or below a repo directory that is one, is
// refused before any container is started: the engine would mount the
// link's target and the repair would change that.
func TestSlotIdentityRefusesASymlink(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "etc")
	mkfile(t, filepath.Join(outside, "passwd"), "x")
	mkfile(t, filepath.Join(root, ownerRepo, "0", "f"), "f")
	if _, err := slotIdentity(root, ownerRepo, 0); err != nil {
		t.Fatalf("a plain slot: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, ownerRepo, "1")); err != nil {
		t.Fatal(err)
	}
	if id, err := slotIdentity(root, ownerRepo, 1); err == nil {
		t.Fatalf("a symlinked slot was opened: %+v", id)
	}
	other := "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	if err := os.Symlink(filepath.Join(root, ownerRepo), filepath.Join(root, other)); err != nil {
		t.Fatal(err)
	}
	if id, err := slotIdentity(root, other, 0); err == nil {
		t.Fatalf("a slot below a symlinked repo directory was opened: %+v", id)
	}
}

// The walk starts only in the directory the daemon checked: another one
// (what the engine mounted after a swap) is refused before the first change.
func TestRepairSlotOwnerRefusesAnotherDirectoryThanTheOneChecked(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	mkfile(t, filepath.Join(base, ownerRepo, "0", "f"), "f")
	mkfile(t, filepath.Join(base, ownerRepo, "1", "g"), "g")
	id0, err := slotIdentity(base, ownerRepo, 0)
	if err != nil {
		t.Fatal(err)
	}
	rec := &chownRec{}
	_, err = repairSlotOwner(base, ownerRepo+"/1", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown, Ident: &id0})
	if err == nil || len(rec.paths) != 0 {
		t.Fatalf("another directory than the one checked: err %v, chowned %v", err, rec.paths)
	}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown, Ident: &id0})
	if err != nil || rep.Changed == 0 {
		t.Fatalf("the checked directory: %+v %v", rep, err)
	}
}

// A rootless engine is no way to get root for a host slot: no container is
// started, and the reason says so.
func TestRootlessEngineIsNoWayToRepairAHostSlot(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	bin := filepath.Join(t.TempDir(), "docker")
	started := filepath.Join(t.TempDir(), "started")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> "+started+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	te.m.rtMu.Lock()
	te.m.dk = &dockerEnv{cli: bin, cliEnv: []string{"PATH=/usr/bin:/bin"}, ready: true,
		info: dockerInfo{SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"}}}
	te.m.rtMu.Unlock()
	runs := 0
	err := te.m.withOwnerRepair(context.Background(), s, func() error {
		runs++
		return denied(".x/out.json")
	})
	if !errors.Is(err, ErrSlotUnusable) || runs != 1 {
		t.Fatalf("err %v, runs %d", err, runs)
	}
	if !strings.Contains(err.Error(), "rootless") || !strings.Contains(err.Error(), "taken out of use") {
		t.Errorf("the reason does not say why: %v", err)
	}
	if b, _ := os.ReadFile(started); len(b) != 0 {
		t.Fatalf("the docker CLI was run: %s", b)
	}
}

// ---- hard links and mount points ----

// A regular file of another user with more than one link is not given back
// (its other name may be outside the slot); it is counted and named, and the
// slot's other entries are.
func TestRepairSlotOwnerLeavesHardLinkedFilesAlone(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "plain.txt"), "p")
	mkfile(t, filepath.Join(slot, "d", "linked.txt"), "l")
	outside := filepath.Join(base, "outside.txt")
	if err := os.Link(filepath.Join(slot, "d", "linked.txt"), outside); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	rec := &chownRec{}
	rep, err := runRepair(base, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec.chown)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rec.paths {
		if strings.HasSuffix(p, "linked.txt") {
			t.Fatalf("a file with two links was given back: %s", p)
		}
	}
	if rep.Linked != 1 || len(rep.LinkedSample) != 1 || rep.LinkedSample[0] != "d/linked.txt" {
		t.Fatalf("report %+v: want the linked file counted and named", rep)
	}
	var plain bool
	for _, p := range rec.paths {
		plain = plain || strings.HasSuffix(p, "plain.txt")
	}
	if !plain {
		t.Fatalf("the plain file was not given back: %v", rec.paths)
	}
	if !strings.Contains(rep.leftAlone(), "1 files of another user with more than one link (d/linked.txt)") {
		t.Errorf("the reason: %q", rep.leftAlone())
	}
}

// A mount point inside the slot (a bind mount from the same file system is
// not another device) is not entered and not changed; the mount table says
// where they are.
func TestRepairSlotOwnerDoesNotEnterAMountPointOfTheMountTable(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "mnt", "inside.txt"), "i")
	mkfile(t, filepath.Join(slot, "a", "b.txt"), "b")
	mkfile(t, filepath.Join(slot, "filemount"), "f")
	rec := &chownRec{}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown,
		Mounts: func() ([]string, error) {
			return []string{"/", slot, slot + "/mnt", slot + "/filemount", base + "/elsewhere"}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rec.paths {
		if strings.Contains(p, "/mnt") || strings.HasSuffix(p, "filemount") {
			t.Fatalf("a mount point or what is below it was changed: %s", p)
		}
	}
	if rep.Skipped != 2 || rep.Changed == 0 {
		t.Fatalf("report %+v: want two mount points skipped and the rest given back", rep)
	}
}

// Without the mount table nothing is changed.
func TestRepairSlotOwnerNeedsTheMountTable(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	mkfile(t, filepath.Join(base, ownerRepo, "0", "f"), "f")
	rec := &chownRec{}
	_, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown,
		Mounts: func() ([]string, error) { return nil, errors.New("no /proc") }})
	if err == nil || len(rec.paths) != 0 || !strings.Contains(err.Error(), "mount table") {
		t.Fatalf("err %v, chowned %v", err, rec.paths)
	}
}

func TestParseMountinfo(t *testing.T) {
	got := parseMountinfo("22 28 0:21 / /sys rw,nosuid shared:7 - sysfs sysfs rw\n" +
		"99 28 8:1 /x /work/a\\040b/c\\134d rw - ext4 /dev/sda1 rw\n\nshort line\n")
	want := []string{"/sys", "/work/a b/c\\d"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("%q, want %q", got, want)
	}
}

// A directory on another device than the slot's is neither entered nor
// changed, whatever the mount table says (here it says nothing).
func TestRepairSlotOwnerDoesNotEnterAnotherDevice(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "other-device", "inside.txt"), "i")
	mkfile(t, filepath.Join(slot, "same", "x.txt"), "x")
	rec := &chownRec{}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown,
		Mounts: func() ([]string, error) { return nil, nil },
		AfterStat: func(rel string, st *unix.Stat_t) {
			if rel == "other-device" {
				st.Dev++
			}
		}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rec.paths {
		if strings.Contains(p, "other-device") {
			t.Fatalf("a directory of another device was changed or entered: %s", p)
		}
	}
	if rep.Skipped != 1 || rep.Changed == 0 {
		t.Fatalf("report %+v", rep)
	}
}

// The reason says what was left alone.
func TestOwnerRepairNamesWhatWasLeftAlone(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Linked: 2, LinkedSample: []string{"a/x", "a/y"}, Skipped: 1}}
	te.m.tun.repairOwner = probe.hook
	err := te.m.withOwnerRepair(context.Background(), s, func() error { return denied("a/x") })
	if !errors.Is(err, ErrSlotUnusable) {
		t.Fatalf("%v", err)
	}
	for _, want := range []string{"2 files of another user with more than one link (a/x, a/y)", "1 mount points inside the slot were not entered"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason lacks %q: %v", want, err)
		}
	}
}

// When what was left alone is what still blocks the step, the reason says
// so too, with the count.
func TestOwnerRepairThatLeavesLinkedFilesSaysSoWhenTheStepStillFails(t *testing.T) {
	te := newTestEnv(t)
	s := usedSlot(t, te)
	probe := &repairProbe{rep: ownerRepair{Changed: 3, Sample: []string{"a"}, Linked: 1, LinkedSample: []string{"d/l.txt"}}}
	te.m.tun.repairOwner = probe.hook
	err := te.m.withOwnerRepair(context.Background(), s, func() error { return denied("d/l.txt") })
	if !errors.Is(err, ErrSlotUnusable) || !strings.Contains(err.Error(), "1 files of another user with more than one link (d/l.txt)") ||
		!strings.Contains(err.Error(), "taken out of use") {
		t.Fatalf("%v", err)
	}
}

// ---- the real chown never follows a symlink ----

// chownFd changes the inode its descriptor stands for: fchownat on the
// descriptor with an empty path and AT_EMPTY_PATH, never a name (this case
// fails, on any machine, when the call is made by name or follows a link).
func TestChownFdChangesTheDescriptorNotAName(t *testing.T) {
	needWalk(t)
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "target"), "t")
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(filepath.Join(dir, "link"), oPath|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	type call struct {
		path  string
		flags int
	}
	var calls []call
	old := fchownat
	fchownat = func(dirfd int, path string, uid, gid, f int) error {
		calls = append(calls, call{path, f})
		return old(dirfd, path, uid, gid, f)
	}
	t.Cleanup(func() { fchownat = old })
	if err := chownFd(fd, os.Getuid(), os.Getgid()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].path != "" || calls[0].flags&atEmptyPath == 0 {
		t.Fatalf("fchownat calls %+v: want one with an empty path and AT_EMPTY_PATH", calls)
	}
}

// The effect, where the account has a second group to give: the descriptor of
// a symlink opened O_PATH|O_NOFOLLOW gives the symlink the group, its target
// does not get it.
func TestChownFdChangesTheLinkNotItsTarget(t *testing.T) {
	needWalk(t)
	groups, _ := os.Getgroups()
	other := -1
	for _, g := range groups {
		if g != os.Getgid() {
			other = g
		}
	}
	if other < 0 {
		t.Skip("the account has no second group to give")
	}
	dir := t.TempDir()
	mkfile(t, filepath.Join(dir, "target"), "t")
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(filepath.Join(dir, "link"), oPath|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := chownFd(fd, os.Getuid(), other); err != nil {
		t.Fatal(err)
	}
	var link, target unix.Stat_t
	if err := unix.Lstat(filepath.Join(dir, "link"), &link); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(filepath.Join(dir, "target"), &target); err != nil {
		t.Fatal(err)
	}
	if int(link.Gid) != other || int(target.Gid) == other {
		t.Fatalf("link group %d, target group %d, want the link %d and not the target", link.Gid, target.Gid, other)
	}
}

// ---- a slot given in place must not stay busy without a holder ----

// After Diff gave the job another slot, a later error of the same Diff (here
// the new slot's own sync failing) returns no new ref: the slot is released
// at once, not left busy until the abandoned-slot pass.
func TestDiffReleasesTheReplacementSlotWhenItsOwnSyncFails(t *testing.T) {
	te := newTestEnv(t)
	files := map[string]string{"f.txt": "one"}
	ref := te.slot(ownerRepo, files, proto.RuntimeNative)
	te.m.ReleaseSlot(ref)
	ref2, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	lockSlot(t, te, ref2)
	te.m.tun.repairOwner = (&repairProbe{err: errors.New("no root")}).hook
	var replacement string
	te.m.tun.afterReplaceSlot = func(next *slot) {
		// The new slot's directory cannot be read: its sync fails, as a
		// plain failure (a fresh slot is not swapped again).
		p := te.m.pool.hostPath(next)
		replacement = p
		os.MkdirAll(p, 0o755)
		os.Chmod(p, 0)
	}
	t.Cleanup(func() {
		if replacement != "" {
			os.Chmod(replacement, 0o755)
		}
	})
	_, err = te.m.Diff(context.Background(), ref2, manifestOf(files))
	if err == nil || errors.Is(err, ErrSlotUnusable) {
		t.Fatalf("Diff: %v, want the plain failure of the new slot's sync", err)
	}
	if busy := te.m.pool.busySlots(); len(busy) != 0 {
		t.Fatalf("slots still busy after the failed Diff: %v", busy)
	}
}

// A torn slot (a job with fsync off ran in it before the last boot) whose
// files cannot be deleted nor given back is out of use also at the last try
// of AcquireSlot: the answer is the error, and the slot is never handed out
// (it was released, and so handed out again, before).
func TestAcquireTakesEveryUnusableTornSlotOutOfUse(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.SlotsPerRepo = 3 })
	te.m.tun.bootID = func(slotLoc) string { return "boot-2" }
	te.m.tun.repairOwner = (&repairProbe{err: errors.New("no root")}).hook
	te.m.tun.wipeFault = func(*slot) error { return denied("node_modules/.bin/x") }
	var refs []proto.SlotRef
	for i := 0; i < 3; i++ {
		ref, err := te.m.AcquireSlot(context.Background(), ownerRepo, fmt.Sprintf("wt%d", i), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, ownerRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	for _, ref := range refs {
		s, err := te.m.pool.lookup(ref)
		if err != nil {
			t.Fatal(err)
		}
		te.m.pool.mu.Lock()
		s.meta.NoFsyncBoot = "boot-1" // a job with fsync off ran in an earlier boot
		te.m.pool.mu.Unlock()
		te.m.ReleaseSlot(ref)
	}
	_, err := te.m.AcquireSlot(context.Background(), ownerRepo, "wt0", proto.RuntimeNative)
	if !errors.Is(err, ErrSlotUnusable) {
		t.Fatalf("AcquireSlot: %v, want ErrSlotUnusable after the third", err)
	}
	te.m.pool.mu.Lock()
	var unusable int
	for _, s := range te.m.pool.repos[poolKey(ownerRepo, locHost)] {
		if s.unusable {
			unusable++
		}
		if s.busy {
			t.Errorf("slot %d is busy", s.index)
		}
	}
	te.m.pool.mu.Unlock()
	if unusable != 3 {
		t.Fatalf("%d slots out of use, want all 3 (the last one released instead)", unusable)
	}
}

// The words of an error are not read: a file a job named "permission denied"
// in an unrelated failure starts no repair; an errno carried across the
// helper's answer does.
func TestPermissionDeniedReadsTheTypeNotTheWords(t *testing.T) {
	if permissionDenied(errors.New("sync: write permission denied: no space left on device")) {
		t.Error("the words of an error were taken for a permission error")
	}
	if permissionDenied(applyFailure(applyResult{Error: "remove permission denied/operation not permitted: input/output error"})) {
		t.Error("a helper's answer without an errno was taken for a permission error")
	}
	for _, e := range []string{"EACCES", "EPERM"} {
		err := applyFailure(applyResult{Error: "remove x: whatever", Errno: e})
		if !permissionDenied(err) {
			t.Errorf("%s carried across the helper's answer was not recognised", e)
		}
		if !strings.Contains(err.Error(), "remove x: whatever") {
			t.Errorf("the helper's words are lost: %v", err)
		}
	}
	if permissionErrno(fmt.Errorf("remove x: %w", unix.EACCES)) != "EACCES" || permissionErrno(errors.New("permission denied")) != "" {
		t.Error("permissionErrno")
	}
}

// The helper's answer carries the errno of a permission failure (a real one:
// the slot's directory cannot be read), and the host's error unwraps to it.
func TestApplyResultCarriesThePermissionErrno(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory without permission")
	}
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "f"), "f")
	if err := os.Chmod(slot, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(slot, 0o755) })
	var in strings.Builder
	if err := writeAFJSON(&in, afReq, applyReq{Op: "check", Slot: ownerRepo + "/0", Manifest: manifestOf(map[string]string{"f": "f"})}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := serveApply(base, strings.NewReader(in.String()), &out); err != nil {
		t.Fatal(err)
	}
	ty, b, err := readAF(strings.NewReader(out.String()))
	if err != nil || ty != afResult {
		t.Fatalf("%c %v", ty, err)
	}
	var res applyResult
	if err := json.Unmarshal(b, &res); err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Errno != "EACCES" {
		t.Fatalf("result %+v: want a failure carrying EACCES", res)
	}
	if err := applyFailure(res); !permissionDenied(err) || !errors.Is(err, unix.EACCES) {
		t.Fatalf("the host's error %v does not unwrap to the errno", err)
	}
}

// ---- a directory is changed through the descriptor it was checked by ----

// A directory swapped for another one after it was opened and checked (the
// same mount, so the device and inode checks of the opening cannot help) does
// not receive the change: the change goes to the descriptor, which is still
// the original.
func TestRepairSlotOwnerChangesADirectoryThroughItsDescriptor(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "d", "f"), "f")
	mkfile(t, filepath.Join(slot, "decoy", "g"), "g")
	var orig unix.Stat_t
	if err := unix.Stat(filepath.Join(slot, "d"), &orig); err != nil {
		t.Fatal(err)
	}
	swapped := false
	afterOwnerOpen = func(rel string) {
		if rel != "d" || swapped {
			return
		}
		swapped = true
		// d goes away under another name and the decoy takes its name.
		if err := os.Rename(filepath.Join(slot, "d"), filepath.Join(slot, "d.moved")); err != nil {
			t.Error(err)
		}
		if err := os.Rename(filepath.Join(slot, "decoy"), filepath.Join(slot, "d")); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { afterOwnerOpen = nil })
	rec := &chownRec{}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown})
	if err != nil || !swapped {
		t.Fatalf("%+v %v swapped %v", rep, err, swapped)
	}
	found := false
	for _, ino := range rec.inos {
		found = found || ino == uint64(orig.Ino)
	}
	if !found {
		t.Fatalf("the directory that was checked (inode %d) was not the one changed (%v)", orig.Ino, rec.inos)
	}
}

// The repair op of the helper changes by descriptor with AT_EMPTY_PATH.
func TestTheHelpersRepairChangesByDescriptor(t *testing.T) {
	needWalk(t)
	if o := realRepairOpts(1, 1, nil); o.Chown == nil {
		t.Fatalf("the helper's repair options %+v", o)
	}
}

// The pool counts the slots it took out of use, and the node reports them.
func TestSlotStateCountsSlotsTakenOutOfUse(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot(ownerRepo, map[string]string{"f": "x"}, proto.RuntimeNative)
	if st := te.m.Slots(); st.TakenOut != 0 || st.Unusable != 0 {
		t.Fatalf("before: %+v", st)
	}
	s, err := te.m.pool.lookup(ref)
	if err != nil {
		t.Fatal(err)
	}
	te.m.pool.quarantine(s)
	te.m.pool.quarantine(s) // twice: one slot
	if st := te.m.Slots(); st.TakenOut != 1 || st.Unusable != 1 {
		t.Fatalf("after: %+v, want one slot taken out and still there", st)
	}
	st := te.m.Slots()
	if got := st.UnusableWords(); !strings.Contains(got, "1 workspace slots taken out of use") {
		t.Fatalf("words %q", got)
	}
}

// ---- every entry is looked at and changed through one descriptor ----

// A regular file swapped for a hard link to an outside file between the walk's
// look at it and its change (the hook stands for a process that wins the
// race) leaves the outside file alone: the change goes to the inode that was
// looked at, through the descriptor, and the outside inode is never changed.
func TestRepairSlotOwnerSwapOfAFileForALinkToAnOutsideFileChangesNothingOutside(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	mkfile(t, filepath.Join(slot, "f"), "inside")
	outsideFile := filepath.Join(base, "outside.txt")
	mkfile(t, outsideFile, "outside")
	var out, in unix.Stat_t
	if err := unix.Stat(outsideFile, &out); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(filepath.Join(slot, "f"), &in); err != nil {
		t.Fatal(err)
	}
	swapped := false
	rec := &chownRec{}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown,
		BeforeChown: func(rel string) {
			if rel != "f" || swapped {
				return
			}
			swapped = true
			if err := os.Remove(filepath.Join(slot, "f")); err != nil {
				t.Error(err)
			}
			if err := os.Link(outsideFile, filepath.Join(slot, "f")); err != nil {
				t.Skipf("no hard links here: %v", err)
			}
		}})
	if err != nil || !swapped {
		t.Fatalf("%+v %v swapped %v", rep, err, swapped)
	}
	for i, ino := range rec.inos {
		if ino == uint64(out.Ino) {
			t.Fatalf("the outside file (inode %d) was changed (%s)", out.Ino, rec.paths[i])
		}
	}
	found := false
	for _, ino := range rec.inos {
		found = found || ino == uint64(in.Ino)
	}
	if !found {
		t.Fatalf("the file that was looked at (inode %d) was not the one changed: %v", in.Ino, rec.inos)
	}
}

// A FIFO of another user with a second name (outside the slot, say) is left
// alone like a regular file with one; a FIFO with one name is given back.
// The walk never opens it for reading, so it cannot block.
func TestRepairSlotOwnerLeavesAHardLinkedFifoAlone(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	if err := os.MkdirAll(slot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(slot, "fifo-own"), 0o644); err != nil {
		t.Skipf("no FIFOs here: %v", err)
	}
	if err := unix.Mkfifo(filepath.Join(slot, "fifo-linked"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside-fifo")
	if err := os.Link(filepath.Join(slot, "fifo-linked"), outside); err != nil {
		t.Skipf("no hard links here: %v", err)
	}
	rec := &chownRec{}
	rep, err := runRepair(base, ownerRepo+"/0", os.Getuid()+1, os.Getgid(), rec.chown)
	if err != nil {
		t.Fatal(err)
	}
	var own, linked bool
	for _, p := range rec.paths {
		own = own || strings.HasSuffix(p, "fifo-own")
		linked = linked || strings.HasSuffix(p, "fifo-linked") || strings.HasSuffix(p, "outside-fifo")
	}
	if !own || linked {
		t.Fatalf("changed %v: want fifo-own given back and the linked one left alone", rec.paths)
	}
	if rep.Linked != 1 || len(rep.LinkedSample) != 1 || rep.LinkedSample[0] != "fifo-linked" {
		t.Fatalf("report %+v: want the linked FIFO counted and named", rep)
	}
}

// The slot directory is opened once, its descriptor compared with the
// identity the node checked, and the walk goes on below that descriptor: a
// slot swapped for another directory at any later moment (the hooks stand
// for a process that does it just before the walk lists the slot, and just
// after) changes nothing of the other directory.
func TestRepairSlotOwnerWalksTheSlotItOpenedAndComparedNotTheNameItHasLater(t *testing.T) {
	needWalk(t)
	base := t.TempDir()
	slot := filepath.Join(base, ownerRepo, "0")
	decoy := filepath.Join(base, ownerRepo, "1")
	mkfile(t, filepath.Join(slot, "real.txt"), "r")
	mkfile(t, filepath.Join(decoy, "decoy.txt"), "d")
	id, err := slotIdentity(base, ownerRepo, 0)
	if err != nil {
		t.Fatal(err)
	}
	var decoyIno unix.Stat_t
	if err := unix.Stat(filepath.Join(decoy, "decoy.txt"), &decoyIno); err != nil {
		t.Fatal(err)
	}
	swap := func(rel string) {
		if rel != "." {
			return
		}
		if _, err := os.Lstat(slot + ".moved"); err == nil {
			return
		}
		if err := os.Rename(slot, slot+".moved"); err != nil {
			t.Error(err)
		}
		if err := os.Rename(decoy, slot); err != nil {
			t.Error(err)
		}
	}
	beforeOwnerOpen, afterOwnerOpen = swap, swap
	t.Cleanup(func() { beforeOwnerOpen, afterOwnerOpen = nil, nil })
	rec := &chownRec{}
	rep, err := repairSlotOwner(base, ownerRepo+"/0", repairOpts{Uid: os.Getuid() + 1, Gid: os.Getgid(), Chown: rec.chown, Ident: &id})
	if err != nil {
		t.Fatalf("%+v %v", rep, err)
	}
	if _, err := os.Lstat(slot + ".moved"); err != nil {
		t.Fatal("the hook did not swap the slot")
	}
	for i, ino := range rec.inos {
		if ino == uint64(decoyIno.Ino) {
			t.Fatalf("the directory that took the slot's name was changed: %s", rec.paths[i])
		}
	}
	var real bool
	for _, p := range rec.paths {
		real = real || strings.HasSuffix(p, "real.txt")
	}
	if !real {
		t.Fatalf("the slot that was compared was not walked: %v", rec.paths)
	}
}

// The SPEC says what the walk does (its §6.2 paragraph on entries of another
// user): the rules the code holds are in the text, and the claim the earlier
// text made for regular files only is gone.
func TestSpecStatesWhatTheRepairWalkHolds(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "SPEC.md"))
	if err != nil {
		t.Skipf("no SPEC.md here: %v", err)
	}
	spec := strings.Join(strings.Fields(string(b)), " ")
	for _, want := range []string{
		"Every non-directory of another user with more than one link (a regular file, a FIFO, a socket, a device node) is left alone",
		"`O_PATH|O_NOFOLLOW` below its parent's descriptor",
		"`fchownat` with an empty path and `AT_EMPTY_PATH`",
		"nothing is looked at or changed by name",
		"fstat of the slot directory it opens, once, before the first change",
	} {
		if !strings.Contains(spec, want) {
			t.Errorf("SPEC.md lacks %q", want)
		}
	}
	if strings.Contains(spec, "a regular file of another user with more than one link is not given back") {
		t.Error("SPEC.md still says the hard-link rule holds for regular files only")
	}
}

// repoRoot is the directory with go.mod above this package.
func repoRoot(t *testing.T) string {
	t.Helper()
	d, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		up := filepath.Dir(d)
		if up == d {
			t.Skip("no go.mod above the test directory")
		}
		d = up
	}
}

// The real-Docker tests' image build must stay free of container processes:
// a RUN step would run in a container the CPU bound of the tests does not
// reach (the build is not a `docker run`).
func TestOwnerRunnerImageHasNoRunStep(t *testing.T) {
	for _, line := range strings.Split(ownerRunnerDockerfile, "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.EqualFold(f[0], "RUN") {
			t.Fatalf("the Dockerfile has a RUN step: %q", line)
		}
	}
	if !strings.HasPrefix(ownerRunnerDockerfile, "FROM ") || !strings.Contains(ownerRunnerDockerfile, "COPY kran ") {
		t.Fatalf("the Dockerfile lost its base or its kran binary: %q", ownerRunnerDockerfile)
	}
}
