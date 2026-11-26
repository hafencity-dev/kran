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
func volumeReclaimDocker(t *testing.T, m *manager, base int64) (*dockerEnv, string) {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "vol"), 0o755)
	script := `#!/bin/sh
d="` + dir + `"
case "$1" in
ps) exit 0 ;;
inspect) echo "sha256:abc|true|` + m.ns + `|sync|` + m.volume("slots") + `>/kran/slots;"; exit 0 ;;
image) echo "No such image" >&2; exit 1 ;;
exec)
  case "$*" in
  *"exec --user 0 sha256:abc sh -c"*)
    case "$*" in
    *"mv -T"*) shift 8; echo "$1/$2" >> "$d/rms"; rm -rf "$d/vol/$1/$2"; echo moved; exit 0 ;;
    *"echo present"*) shift 8; if [ -e "$d/vol/$1/$2" ]; then echo present; else echo absent; fi; exit 0 ;;
    *) exit 0 ;;
    esac ;;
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
	dk, dir := volumeReclaimDocker(t, m, 5*gib)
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
	if n := strings.Count(string(b), "\n"); n == 0 {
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

// ---- the second review round: trash, helper checks, mounts, back-off ----

// The helper is checked before anything is executed in it: a container of
// that name that is not this node's sync helper is not used.
func TestSlotRemovalChecksTheHelperFirst(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dk, dir := volumeReclaimDocker(t, m, 5*gib)
	b, _ := os.ReadFile(dk.cli)
	os.WriteFile(dk.cli, []byte(strings.Replace(string(b), "|sync|", "|other|", 1)), 0o755)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	s, err := m.pool.acquire(context.Background(), testRepo, "", locVolume)
	if err != nil {
		t.Fatal(err)
	}
	m.pool.release(s)
	_, err = m.removeVolumeSlot(context.Background(), s)
	if !errors.Is(err, ErrRuntimeUnavailable) || slotOwnedError(err) {
		t.Fatalf("got %v, want a runtime error naming the wrong container", err)
	}
	if _, e := os.Stat(filepath.Join(dir, "rms")); e == nil {
		t.Fatal("a step was run in a container that is not the sync helper")
	}
}

// Without a helper the removal runs in a root container of the previous
// runner image, limited to what rm needs, with the volume mounted.
func TestSlotRemovalFallbackContainerIsLimited(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dir := t.TempDir()
	script := `#!/bin/sh
d="` + dir + `"
case "$1" in
ps) exit 0 ;;
inspect) echo "Error: No such object" >&2; exit 1 ;;
image) case "$*" in *kran.ns*) echo "` + m.ns + `"; exit 0 ;; *) echo "x"; exit 0 ;; esac ;;
run) echo "$*" >> "$d/runs"; exit 0 ;;
esac
echo "unexpected: $*" >&2; exit 1
`
	cli := filepath.Join(dir, "docker")
	os.WriteFile(cli, []byte(script), 0o755)
	dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}
	forgetImage(m)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	prev := m.ns + "-runner:0.0.9"
	m.setImageUse(prev, time.Now(), nil)
	s, err := m.pool.acquire(context.Background(), testRepo, "", locVolume)
	if err != nil {
		t.Fatal(err)
	}
	m.pool.release(s)
	if _, err := m.removeVolumeSlot(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "runs"))
	for _, want := range []string{"--pull=never", "--user 0", "--cap-drop ALL", "--cap-add DAC_OVERRIDE", "--cap-add FOWNER", "--security-opt no-new-privileges", "--read-only", "--cpus 1", "--memory 512m", "--network none", prev} {
		if !strings.Contains(string(b), want) {
			t.Errorf("the fallback container lacks %q:\n%s", want, b)
		}
	}
	if !strings.Contains(te.log.String(), "as uid 0 via fallback container of "+prev) {
		t.Errorf("the route is not logged:\n%s", te.log.String())
	}
}

// A stale slot that cannot be deleted is skipped with its back-off, not
// tried and logged every pass; a cut-short removal is never handed back and
// any failed removal drops the setup key.
func TestStaleSlotBackoffAndCutShortRemoval(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
	ref, err := m.AcquireSlot(ctx, testRepo, "wta", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"f": "x"})
	m.ReleaseSlot(ref)
	clock = clock.Add(4 * 24 * time.Hour) // older than the TTL
	calls := 0
	m.tun.removeSlotErr = func(*slot) error { calls++; return errors.New("rm: Permission denied") }
	for i := 0; i < 3; i++ {
		m.gcSlots(ctx)
	}
	if calls != 1 {
		t.Fatalf("the stuck stale slot was tried %d times in three passes, want 1", calls)
	}
	if n := strings.Count(te.log.String(), "removing slot "+short(testRepo)+"/0 unused"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, te.log.String())
	}

	// Cut short in the rename step: parked, not handed back; the setup key
	// is gone.
	m.tun.removeSlotErr = func(*slot) error { return &cutShortError{context.DeadlineExceeded} }
	clock = clock.Add(5 * time.Hour)
	s := m.pool.evictLRU(locHost, time.Time{})
	if s == nil {
		t.Fatal("no slot")
	}
	os.WriteFile(m.pool.setupKeyPath(s), []byte("k"), 0o600)
	err = m.removeSlot(ctx, s)
	if err == nil {
		t.Fatal("no error")
	}
	m.giveBackSlot(ctx, s, err)
	if _, e := os.Stat(m.pool.setupKeyPath(s)); e == nil {
		t.Error("the setup key stayed after a failed removal")
	}
	if m.pool.evictLRU(locHost, time.Time{}) != nil {
		t.Error("a slot whose removal was cut short was handed back")
	}
	if len(m.parked) != 1 {
		t.Errorf("parked %d slots, want 1", len(m.parked))
	}
}

// Permission denied from the Docker socket is the runtime's, not a slot's.
func TestDockerSocketPermissionIsNotSlotOwned(t *testing.T) {
	sock := errors.New("docker exec: exit status 1: permission denied while trying to connect to the docker daemon socket at unix:///var/run/docker.sock")
	if slotOwnedError(sock) {
		t.Error("a socket error counted as slot-owned")
	}
	if !slotOwnedError(errors.New("rm: cannot remove '/kran/slots/x/0/d': Permission denied")) {
		t.Error("rm's permission error did not count")
	}
	if !slotOwnedError(fmt.Errorf("%w: c1", errSlotInUse)) {
		t.Error("a slot in use did not count")
	}
}

// What a real helper does with the hostile cases: a symlinked repo
// directory, a bind mount in the slot on the same device, the slot itself
// a mount point, a container that mounts the slot; and the trash.
func TestSlotRemovalSafetyInARealHelper(t *testing.T) {
	te := newContainerEnv(t, true)
	m := te.m
	ctx := context.Background()
	dk, _ := m.docker()
	if err := m.ensureContainerReady(ctx, nil); err != nil {
		t.Fatal(err)
	}
	mk := func(n int, files map[string]string) (*slot, string) {
		repo := fmt.Sprintf("%064x", n)
		ref, err := m.AcquireSlot(ctx, repo, "wt", proto.RuntimeContainer)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, repo, files)
		m.ReleaseSlot(ref)
		m.pool.mu.Lock()
		defer m.pool.mu.Unlock()
		s := m.pool.repos[poolKey(repo, locVolume)][0]
		s.removing = true
		return s, ctrSlots + "/" + ref.Path
	}
	root := func(args ...string) error {
		_, err := dk.run(ctx, nil, append([]string{"exec", "--privileged", "--user", "0", m.syncName()}, args...)...)
		return err
	}
	exists := func(p string) bool {
		_, err := dk.run(ctx, nil, "exec", m.syncName(), "test", "-e", p)
		return err == nil
	}
	neighbour, np := mk(900, map[string]string{"keep": "neighbour"})
	_ = neighbour

	t.Run("symlinked-repo-dir", func(t *testing.T) {
		s, p := mk(901, map[string]string{"f": "x"})
		repoDir := filepath.Dir(p)
		if err := root("sh", "-c", "mv "+repoDir+" "+repoDir+".real && ln -s "+filepath.Dir(np)+" "+repoDir); err != nil {
			t.Fatal(err)
		}
		defer root("sh", "-c", "rm -f "+repoDir+" && mv "+repoDir+".real "+repoDir)
		if _, err := m.removeVolumeSlot(ctx, s); err == nil || !slotOwnedError(err) {
			t.Fatalf("got %v, want a refusal that is the slot's", err)
		}
		if !exists(np + "/keep") {
			t.Fatal("the neighbour was emptied through the symlinked repo directory")
		}
	})
	// The mounts are made in a throwaway privileged container (the helper
	// itself may not mount), which then runs the very script the removal
	// runs; it prints the script's exit code and what it said.
	inPrivileged := func(setup, repo, idx string) string {
		out, err := dk.run(ctx, nil, "run", "--rm", "--privileged", "--pull=never", "--user", "0", "-e", "S="+trashSlotShell,
			"--mount", "type=volume,src="+m.volume("slots")+",dst="+ctrSlots, "--entrypoint", "sh", m.imageTag(), "-c",
			setup+`; sh -c "$S" sh `+repo+" "+idx+` nonce 2>&1; echo rc=$?`)
		if err != nil {
			t.Skipf("cannot mount in a privileged container: %v", err)
		}
		return string(out)
	}
	t.Run("bind-mount-in-the-slot", func(t *testing.T) {
		_, p := mk(902, map[string]string{"f": "x"})
		repo, idx, _ := strings.Cut(strings.TrimPrefix(p, ctrSlots+"/"), "/")
		out := inPrivileged("mkdir "+p+"/mnt && mount --bind "+np+" "+p+"/mnt", repo, idx)
		if !strings.Contains(out, "mount point") || !strings.Contains(out, "rc=5") {
			t.Fatalf("a bind mount on the same device was not refused:\n%s", out)
		}
		if !exists(np+"/keep") || !exists(p+"/f") {
			t.Fatal("the source of the bind mount was emptied, or the slot was half removed")
		}
	})
	t.Run("the-slot-is-a-mount-point", func(t *testing.T) {
		_, p := mk(903, map[string]string{"f": "x"})
		repo, idx, _ := strings.Cut(strings.TrimPrefix(p, ctrSlots+"/"), "/")
		out := inPrivileged("mount --bind "+p+" "+p, repo, idx)
		if !strings.Contains(out, "mount point") || !strings.Contains(out, "rc=5") {
			t.Fatalf("the slot as a mount point was not refused:\n%s", out)
		}
		if !exists(p + "/f") {
			t.Fatal("the mount point's content was removed")
		}
	})
	t.Run("a-container-mounts-the-slot", func(t *testing.T) {
		s, p := mk(904, map[string]string{"f": "x"})
		name := m.ns + "-user-" + newJobID()
		sub := strings.TrimPrefix(p, ctrSlots+"/")
		if _, err := dk.run(ctx, nil, "run", "--detach", "--name", name, "--pull=never", "--label", "kran.ns=other",
			"--mount", "type=volume,src="+m.volume("slots")+",dst=/w,volume-subpath="+sub, "--entrypoint", "sleep", m.imageTag(), "300"); err != nil {
			t.Skipf("no volume-subpath: %v", err)
		}
		defer dk.run(ctx, nil, "rm", "--force", name)
		_, err := m.removeVolumeSlot(ctx, s)
		if !errors.Is(err, errSlotInUse) || !strings.Contains(err.Error(), name) {
			t.Fatalf("got %v, want the slot in use by %s", err, name)
		}
		if !exists(p + "/f") {
			t.Fatal("a slot a container mounts was removed")
		}
	})
	t.Run("planted-trash-symlink", func(t *testing.T) {
		s, p := mk(906, map[string]string{"f": "x"})
		if err := root("sh", "-c", "rm -rf /kran/slots/.trash && ln -s "+filepath.Dir(np)+" /kran/slots/.trash"); err != nil {
			t.Fatal(err)
		}
		defer root("rm", "-f", "/kran/slots/.trash")
		if _, err := m.removeVolumeSlot(ctx, s); err == nil || slotOwnedError(err) {
			t.Fatalf("got %v, want a refusal that is not the slot's (.trash is the trouble)", err)
		}
		if !exists(p+"/f") || !exists(np+"/keep") {
			t.Fatal("a slot was moved through the planted .trash, or the neighbour lost a file")
		}
		if m.deleteTrash(ctx, "test") {
			t.Fatal("the sweep ran through the planted .trash")
		}
		if !exists(np + "/keep") {
			t.Fatal("the sweep deleted the neighbour through the planted .trash")
		}
	})
	t.Run("trash-is-swept", func(t *testing.T) {
		s, p := mk(905, map[string]string{"f": "x"})
		if err := m.removeSlot(ctx, s); err != nil {
			t.Fatalf("%v\n%s", err, te.log.String())
		}
		if exists(p) {
			t.Fatal("slot still there")
		}
		out, err := dk.run(ctx, nil, "exec", m.syncName(), "sh", "-c", "ls -A /kran/slots/.trash | wc -l")
		if err != nil || strings.TrimSpace(string(out)) != "0" {
			t.Fatalf("trash not empty after a removal: %q %v", out, err)
		}
		// A leftover of a daemon killed mid-delete is swept at start.
		if err := root("sh", "-c", "mkdir -p /kran/slots/.trash/x-0-aa/d && echo y > /kran/slots/.trash/x-0-aa/d/f && chmod 0 /kran/slots/.trash/x-0-aa/d"); err != nil {
			t.Fatal(err)
		}
		if !m.sweepTrash(ctx) {
			t.Fatal("sweep did not run")
		}
		if exists("/kran/slots/.trash/x-0-aa") {
			t.Fatal("the leftover trash was not swept")
		}
	})
}

// The setup key is deleted before the removal starts, so a crash between
// the rename and the forget cannot leave a key for a slot that is gone.
func TestSetupKeyGoesBeforeTheRemoval(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	ref, err := m.AcquireSlot(ctx, testRepo, "wta", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"f": "x"})
	m.ReleaseSlot(ref)
	s := m.pool.evictLRU(locHost, time.Time{})
	os.WriteFile(m.pool.setupKeyPath(s), []byte("k"), 0o600)
	seen := true
	m.tun.removeSlotErr = func(s *slot) error { _, e := os.Stat(m.pool.setupKeyPath(s)); seen = e == nil; return nil }
	if err := m.removeSlot(ctx, s); err != nil {
		t.Fatal(err)
	}
	if seen {
		t.Error("the setup key still existed when the removal began")
	}
}

// A slot holding a file named docker.sock is the slot's own trouble, an
// engine refusal is not; and what cannot be inspected is not "nobody uses it".
func TestDockerSockInASlotIsStillSlotOwned(t *testing.T) {
	rm := errors.New("docker exec: exit status 1: rm: cannot remove '/kran/slots/r/0/run/docker.sock': Permission denied")
	if !slotOwnedError(rm) {
		t.Error("a docker.sock inside the slot made its permission error the runtime's")
	}
	eng := errors.New("docker exec: exit status 1: permission denied while trying to connect to the Docker daemon socket at unix:///var/run/docker.sock")
	if slotOwnedError(eng) {
		t.Error("the engine's refusal counted as the slot's")
	}
}

func TestSlotUsersFailsClosed(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dir := t.TempDir()
	run := func(body string) *dockerEnv {
		cli := filepath.Join(dir, "docker")
		os.WriteFile(cli, []byte("#!/bin/sh\n"+body), 0o755)
		return &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}
	}
	ctx := context.Background()
	if _, err := m.slotUsers(ctx, run(`echo "daemon down" >&2; exit 1`), "r/0"); err == nil {
		t.Error("a failed ps was taken for no users")
	}
	if _, err := m.slotUsers(ctx, run(`case "$1" in ps) echo abc; exit 0;; inspect) echo "not json"; exit 0;; esac`), "r/0"); err == nil {
		t.Error("unreadable inspect output was taken for no users")
	}
	if _, err := m.slotUsers(ctx, run(`case "$1" in ps) echo abc; exit 0;; inspect) echo "boom" >&2; exit 1;; esac`), "r/0"); err == nil {
		t.Error("a failed inspect was taken for no users")
	}
	// A vanished container is skipped.
	us, err := m.slotUsers(ctx, run(`case "$1" in ps) echo abc; exit 0;; inspect) echo "Error: No such object: abc" >&2; exit 1;; esac`), "r/0")
	if err != nil || len(us) != 0 {
		t.Errorf("vanished container: %v %v", us, err)
	}
	// A bind mount whose place on the host is unknown cannot be compared.
	bind := `case "$1" in ps) echo abc; exit 0;; inspect) echo '[{"Id":"abc","Name":"/c","State":{"Running":true},"Config":{"Labels":{}},"HostConfig":{"RestartPolicy":{"Name":""},"Mounts":[]},"Mounts":[{"Type":"bind","Source":"/x"}]}]'; exit 0;; esac`
	if _, err := m.slotUsers(ctx, run(bind), "r/0"); err == nil {
		t.Error("a bind mount with an unknown volume place was taken for no users")
	}
	// -v kran-slots:/x counts; a stopped job container with a restart policy counts; a stopped one without does not.
	vol := m.volume("slots")
	js := func(name string, running bool, restart, label string) string {
		return fmt.Sprintf(`{"Id":"%s","Name":"/%s","State":{"Running":%v},"Config":{"Labels":{%s}},"HostConfig":{"RestartPolicy":{"Name":"%s"},"Mounts":[]},"Mounts":[{"Type":"volume","Name":"%s"}]}`, name, name, running, label, restart, vol)
	}
	all := "[" + js("run1", true, "", "") + "," + js("stopped-restart", false, "always", `"kran.job":"j"`) + "," + js("stopped", false, "", `"kran.job":"j"`) + "]"
	us, err = m.slotUsers(ctx, run(`case "$1" in ps) echo abc; exit 0;; inspect) echo '`+all+`'; exit 0;; esac`), "r/0")
	if err != nil || strings.Join(us, ",") != "run1,stopped-restart" {
		t.Errorf("users %v, %v", us, err)
	}
}

// The helper's mounts are compared entry by entry, not as a substring.
func TestHelperMountIsComparedExactly(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dk, _ := volumeReclaimDocker(t, m, 5*gib)
	b, _ := os.ReadFile(dk.cli)
	os.WriteFile(dk.cli, []byte(strings.Replace(string(b), m.volume("slots")+">/kran/slots;", m.volume("slots")+">/kran/slots/sub;", 1)), 0o755)
	if _, err := m.slotsRoute(context.Background(), dk); err == nil {
		t.Error("a volume mounted at a path that only starts with /kran/slots was accepted")
	}
}

// A slot that is not there is "already gone", with no trash entry to delete.
func TestAlreadyGoneIsSaidAndSweepIsOnlySetOnSuccess(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dk, dir := volumeReclaimDocker(t, m, 5*gib)
	b, _ := os.ReadFile(dk.cli)
	// the step answers "gone"
	os.WriteFile(dk.cli, []byte(strings.Replace(string(b), `echo moved; exit 0`, `echo gone; exit 0`, 1)), 0o755)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	s, err := m.pool.acquire(context.Background(), testRepo, "", locVolume)
	if err != nil {
		t.Fatal(err)
	}
	m.pool.release(s)
	trash, err := m.removeVolumeSlot(context.Background(), s)
	if err != nil || trash != "" {
		t.Fatalf("got %q %v", trash, err)
	}
	if !strings.Contains(te.log.String(), "was already gone") || strings.Contains(te.log.String(), "moved to") {
		t.Errorf("log:\n%s", te.log.String())
	}
	_ = dir
	// A sweep that fails is not a done sweep.
	os.WriteFile(dk.cli, []byte(strings.Replace(string(b), `*) exit 0 ;;
    esac ;;`, `*) echo "sweep failed" >&2; exit 1 ;;
    esac ;;`, 1)), 0o755)
	if m.sweepTrash(context.Background()) {
		t.Error("a failed sweep reported success")
	}
}

// A slot parked after a cut-short rename is looked at again: gone it is
// forgotten, still there it is handed back.
func TestParkedSlotsAreRetried(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { tun.forceVolume = true })
	m := te.m
	dk, dir := volumeReclaimDocker(t, m, 5*gib)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	ctx := context.Background()
	a, _ := m.pool.acquire(ctx, testRepo, "", locVolume)
	m.pool.release(a)
	b, _ := m.pool.acquire(ctx, fmt.Sprintf("%064x", 7), "", locVolume)
	m.pool.release(b)
	for _, s := range []*slot{a, b} {
		m.pool.mu.Lock()
		s.removing = true
		m.pool.mu.Unlock()
		m.giveBackSlot(ctx, s, &cutShortError{context.DeadlineExceeded})
	}
	os.MkdirAll(filepath.Join(dir, "vol", a.repo, "0"), 0o755) // a is still there; b is not
	m.retryParked(ctx)
	if len(m.parked) != 0 {
		t.Fatalf("still parked: %d", len(m.parked))
	}
	m.pool.mu.Lock()
	aRemoving := a.removing
	var kept int
	for _, s := range m.pool.repos[poolKey(b.repo, locVolume)] {
		kept++
		_ = s
	}
	m.pool.mu.Unlock()
	if aRemoving {
		t.Error("the slot that is still there was not handed back")
	}
	if kept != 0 {
		t.Error("the slot that is gone was not forgotten")
	}
}
