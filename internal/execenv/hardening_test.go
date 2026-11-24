package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// volumeReclaimDocker is a docker CLI stand-in on a macOS-like node after an
// upgrade: this version's image is not built, the old sync helper runs, `df`
// reports free space that grows by 30 GiB per slot removed, and the root
// removal of a slot in the helper deletes its directory in dir/vol.
func volumeReclaimDocker(t *testing.T, base int64) (*dockerEnv, string) {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "vol"), 0o755)
	script := `#!/bin/sh
d="` + dir + `"
case "$1" in
inspect) echo "true old-image"; exit 0 ;;
image) echo "No such image" >&2; exit 1 ;;
exec)
  case "$*" in
  *"--user 0"*" rm -rf --one-file-system -- "*)
    for a in "$@"; do p="$a"; done
    echo "$p" >> "$d/rms"; rm -rf "$d/vol${p#/kran/slots}"; exit 0 ;;
  *" df "*)
    n=$(wc -l < "$d/rms" 2>/dev/null || echo 0)
    echo "Avail 1B-blocks"; echo "$(( ` + fmt.Sprint(base) + ` + n * 32212254720 )) 107374182400"; exit 0 ;;
  esac ;;
esac
echo "unexpected: $*" >&2; exit 1
`
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}, dir
}

// After an upgrade on a node whose Docker disk is short of floor + image,
// the room is made through the running helper, as root, with no image built
// and no helper binary known (syncBin empty): the slots go and none is
// marked stuck (review of aa516c4: every removal failed "no sync helper
// runs", was marked stuck for hours and the build was refused forever).
func TestRoomForImageAfterUpgradeRemovesSlotsWithoutAnImage(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dk, dir := volumeReclaimDocker(t, 5*gib)
	forgetImage(m)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	m.opts.DiskFloor, m.opts.DiskReserve = 10*gib, 1
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		repo := fmt.Sprintf("%064x", i+1)
		s, err := m.pool.acquire(ctx, repo, "", locVolume)
		if err != nil {
			t.Fatal(err)
		}
		m.pool.release(s)
	}
	if err := m.makeRoomForImage(ctx, dk); err != nil {
		t.Fatalf("makeRoomForImage: %v\n%s", err, te.log.String())
	}
	b, _ := os.ReadFile(filepath.Join(dir, "rms"))
	if n := strings.Count(string(b), "\n"); n == 0 || !strings.Contains(string(b), "/kran/slots/") {
		t.Fatalf("no slot was removed through the helper: %q\n%s", b, te.log.String())
	}
	if len(m.stuck) != 0 {
		t.Errorf("slots marked stuck: %v", m.stuck)
	}
	if strings.Contains(te.log.String(), "no sync helper") {
		t.Errorf("the removal waited for the helper binary:\n%s", te.log.String())
	}
}

// An error that is the runtime's or the disk's, not the slot's, ends the
// pass and marks nothing.
func TestReclaimEndsOnARuntimeErrorAndMarksNothing(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	m.opts.DiskReserve, m.opts.DiskFloor = 100, 10
	for i := 0; i < 3; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		m.ReleaseSlot(ref)
	}
	calls := 0
	m.tun.removeSlotErr = func(*slot) error { calls++; return fmt.Errorf("%w: no sync helper runs", ErrRuntimeUnavailable) }
	m.reclaimSlots(ctx, locHost, "the disk", func() (int64, int64, error) { return 5, 1000, nil })
	if calls != 1 || len(m.stuck) != 0 {
		t.Fatalf("tried %d slots, %d marked stuck; want one try and none stuck", calls, len(m.stuck))
	}
}

// The guard's reclaim aims at max(reserve, floor + image), and takes slots
// used a minute ago for it.
func TestReclaimToATargetTakesRecentSlots(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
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
		m.ReleaseSlot(r) // all just used
	}
	free := int64(150) // above the reserve (100): the plain pass does nothing
	space := func() (int64, int64, error) { f := free; free += 100; return f, 1000, nil }
	m.reclaimSlots(ctx, locHost, "the disk", space)
	for _, r := range refs {
		if _, err := os.Stat(r.Path); err != nil {
			t.Fatalf("a slot went above the reserve: %v", err)
		}
	}
	free = 150
	m.reclaimSlotsTo(ctx, locHost, "the disk", space, 300) // floor + image = 300
	gone := 0
	for _, r := range refs {
		if _, err := os.Stat(r.Path); err != nil {
			gone++
		}
	}
	if gone != 2 { // 150 -> 250 -> 350 >= 300 after two removals
		t.Fatalf("%d slots removed to reach the target, want 2", gone)
	}
}

// A disk that cannot be measured does not hold a build back, and says so; a
// reading older than 2*cacheTrimEvery does not count as a measurement.
func TestImageBuildOnAnUnmeasuredDiskIsLoud(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, _ := scriptedDocker(t)
	forgetImage(m)
	m.tun.dockerDisk = func() (int64, int64, error) { return 0, 0, errors.New("no helper") }
	if err := m.makeRoomForImage(context.Background(), dk); err != nil {
		t.Fatalf("an unmeasured disk refused the build: %v", err)
	}
	if !strings.Contains(te.log.String(), "WARNING: the Docker disk") {
		t.Errorf("no loud line:\n%s", te.log.String())
	}
	// A stale reading is not used.
	m.tun.dockerDisk = nil
	m.ct.mu.Lock()
	m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = 1, 100*gib, m.now().Add(-3*cacheTrimEvery)
	m.ct.mu.Unlock()
	if _, _, err := m.dockerDiskNow(context.Background(), dk); err == nil {
		t.Error("a reading older than 2*cacheTrimEvery was used")
	}
	m.ct.mu.Lock()
	m.ct.diskAt = m.now()
	m.ct.mu.Unlock()
	if free, _, err := m.dockerDiskNow(context.Background(), dk); err != nil || free != 1 {
		t.Errorf("a fresh reading was not used: %d %v", free, err)
	}
}

// A slot's back-off entry goes with the slot (deleted by the TTL pass or
// the reclaim), and a new slot object never inherits one.
func TestBackoffEntryDroppedWithTheSlot(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	ref, err := m.AcquireSlot(ctx, testRepo, "wta", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"f": "x"})
	m.ReleaseSlot(ref)
	m.tun.slotMaxIdle = 0
	clock := time.Now().Add(time.Hour)
	m.pool.now = func() time.Time { return clock }
	s := m.pool.evictLRU(locHost, time.Time{})
	m.markStuck(s, errors.New("permission denied"))
	if !m.slotStuck(s) {
		t.Fatal("not marked")
	}
	if err := m.removeSlot(ctx, s); err != nil {
		t.Fatal(err)
	}
	if len(m.stuck) != 0 {
		t.Errorf("the entry survived the slot's deletion: %v", m.stuck)
	}
}

// A directory in the manifest with mode 0555 stays 0555 after a file below
// it was replaced: the apply loosens it to write and puts it back.
func TestApplyRestoresLoosenedDirectoryModes(t *testing.T) {
	f := newFixture(t)
	mk := func(content string) *proto.Manifest {
		return &proto.Manifest{Entries: []proto.ManifestEntry{
			{Path: "d", Kind: proto.EntryDir, Mode: 0o555},
			f.file("d/f", content, 0o644),
		}}
	}
	f.commit(mk("one"))
	m2 := mk("two")
	f.commit(m2)
	verifySlot(t, f.slot, m2)
	fi, err := os.Stat(filepath.Join(f.slot, "d"))
	if err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("d is %v (%v), want 0555", fi.Mode().Perm(), err)
	}
	os.Chmod(filepath.Join(f.slot, "d"), 0o755)
}

// The chmod fallback for kernels without fchmodat2 opens O_PATH and never
// follows a symlink.
func TestChmodFallbackNeverFollowsASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	os.WriteFile(target, []byte("x"), 0o600)
	os.Symlink(target, filepath.Join(dir, "lnk"))
	os.WriteFile(filepath.Join(dir, "f"), nil, 0o000)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := chmodNoFollowFallback(fd, "f", 0o640); err != nil {
		t.Fatalf("file: %v", err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "f")); fi.Mode().Perm() != 0o640 {
		t.Errorf("f is %v", fi.Mode().Perm())
	}
	if err := chmodNoFollowFallback(fd, "lnk", 0o777); err == nil {
		t.Error("a symlink was chmod'ed")
	}
	if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o600 {
		t.Errorf("the target's mode changed: %v", fi.Mode().Perm())
	}
}

// The removal never leaves the slot: a symlink inside it, pointing out, is
// removed as a link; a parent swapped for a symlink is refused.
func TestRemoveSlotTreeNeverFollowsSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(root, "outside")
	os.MkdirAll(filepath.Join(outside, "0"), 0o755)
	os.WriteFile(filepath.Join(outside, "0", "keep"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(outside, "file"), []byte("x"), 0o644)
	os.Chmod(outside, 0o500)
	t.Cleanup(func() { os.Chmod(outside, 0o755) })

	base := filepath.Join(root, "base")
	os.MkdirAll(filepath.Join(base, "repo", "0", "d"), 0o755)
	os.Symlink(outside, filepath.Join(base, "repo", "0", "d", "out"))
	os.Symlink(filepath.Join(outside, "file"), filepath.Join(base, "repo", "0", "flnk"))
	if err := removeSlotTree(base, "repo/0"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o500 {
		t.Fatalf("the link's target changed: %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "file")); err != nil {
		t.Fatalf("the link's target was removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(base, "repo", "0")); !os.IsNotExist(err) {
		t.Fatal("slot not removed")
	}

	// A parent that is a symlink: refused, the target untouched.
	base2 := filepath.Join(root, "base2")
	os.MkdirAll(base2, 0o755)
	os.Symlink(outside, filepath.Join(base2, "repo"))
	if err := removeSlotTree(base2, "repo/0"); err == nil {
		t.Error("a parent symlink was followed")
	}
	if _, err := os.Stat(filepath.Join(outside, "0", "keep")); err != nil {
		t.Fatalf("the target of the parent symlink lost a file: %v", err)
	}

	// A directory swapped for a symlink while the removal runs.
	base3 := filepath.Join(root, "base3")
	os.MkdirAll(filepath.Join(base3, "repo", "0", "sub"), 0o755)
	os.WriteFile(filepath.Join(base3, "repo", "0", "sub", "f"), nil, 0o644)
	removeAllAtHook = func(name string) {
		if name == "sub" {
			os.RemoveAll(filepath.Join(base3, "repo", "0", "sub"))
			os.Symlink(outside, filepath.Join(base3, "repo", "0", "sub"))
		}
	}
	defer func() { removeAllAtHook = nil }()
	removeSlotTree(base3, "repo/0")
	removeAllAtHook = nil
	if _, err := os.Stat(filepath.Join(outside, "0", "keep")); err != nil {
		t.Fatalf("a swapped directory sent the removal outside: %v", err)
	}
	if fi, _ := os.Stat(outside); fi.Mode().Perm() != 0o500 {
		t.Fatalf("the swap's target changed mode: %v", fi.Mode().Perm())
	}
}

// An old image with several tags: docker refuses its id without --force, so
// the tag goes.
func TestReaperFallsBackToTheTagWhenTheIdHasSeveral(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	real := dk.cli + ".real"
	os.Rename(dk.cli, real)
	os.WriteFile(dk.cli, []byte("#!/bin/sh\ncase \"$1 $2 $3\" in \"image rm sha256:\"*) echo \"$3\" >> \""+dir+"/refused\"; echo \"image is referenced in multiple repositories\" >&2; exit 1;; esac\nexec "+real+" \"$@\"\n"), 0o755)
	forgetImage(m)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	cur := m.imageTag()
	os.WriteFile(filepath.Join(dir, "images"), []byte(cur+"\nkran-test-runner:0.0.1\nkran-test-runner:0.0.2\n"), 0o600)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.setImageUse("kran-test-runner:0.0.1", day, nil)
	m.setImageUse("kran-test-runner:0.0.2", day.Add(time.Hour), nil)
	dk.api = fakeDockerAPI(t, map[string]string{cur: "sha256:cur", "kran-test-runner:0.0.1": "sha256:one", "kran-test-runner:0.0.2": "sha256:two"}, nil)
	m.img.mu.Lock()
	m.img.lastPruned = time.Time{}
	m.img.mu.Unlock()
	if err := m.pruneImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "refused")); string(b) != "sha256:one\n" {
		t.Fatalf("the id was not tried first: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "removed")); string(b) != "kran-test-runner:0.0.1\n" {
		t.Fatalf("removed %q, want the tag of the old image", b)
	}
}

// A slot with a root-owned, unreadable directory and file in a real sync
// helper: the helper's own uid cannot remove it, the root removal does, with
// no image to build and no helper binary asked for.
func TestRootRemovalInARealHelper(t *testing.T) {
	te := newContainerEnv(t, true)
	m := te.m
	ctx := context.Background()
	ref, err := m.AcquireSlot(ctx, testRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"f": "x"})
	m.ReleaseSlot(ref)
	// A neighbour slot, and a link in the slot pointing at the neighbour's file.
	const repo2 = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	other, err := m.AcquireSlot(ctx, repo2, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(other, repo2, map[string]string{"keep": "neighbour"})
	m.ReleaseSlot(other)
	dk, _ := m.docker()
	p := ctrSlots + "/" + ref.Path
	if _, err := dk.run(ctx, nil, "exec", "--user", "0", m.syncName(), "sh", "-c",
		"ln -s "+ctrSlots+"/"+other.Path+" "+p+"/lnk && mkdir -p "+p+"/rootdir && echo x > "+p+"/rootdir/f && chown 12345:12345 "+p+"/rootdir/f && chmod 0 "+p+"/rootdir/f && chown 12345:12345 "+p+"/rootdir && chmod 0 "+p+"/rootdir"); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() != 0 {
		if _, err := m.volumeApply(ctx, applyReq{Op: "remove", Slot: ref.Path}, nil); err == nil {
			t.Fatal("the helper's own uid removed a root-owned directory: the test proves nothing")
		}
	}
	var s *slot
	m.pool.mu.Lock()
	for _, c := range m.pool.repos[poolKey(testRepo, locVolume)] {
		s = c
	}
	s.removing = true
	m.pool.mu.Unlock()
	if err := m.removeSlot(ctx, s); err != nil {
		t.Fatalf("removeSlot: %v\n%s", err, te.log.String())
	}
	if _, err := dk.run(ctx, nil, "exec", m.syncName(), "test", "-e", p); err == nil {
		t.Error("the slot is still in the volume")
	}
	if out, err := dk.run(ctx, nil, "exec", m.syncName(), "cat", ctrSlots+"/"+other.Path+"/keep"); err != nil || string(out) != "neighbour" {
		t.Errorf("the neighbour slot was touched through the link: %q %v", out, err)
	}
}
