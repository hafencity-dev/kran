package execenv

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Real containers (KRAN_TEST_DOCKER=1). Each test has a namespace of its own
// (its volumes, helper and image are named after it and removed by exact
// name at the end), so it never meets another run's resources.
//
// The image these tests build has no RUN step (ownerRunnerDockerfile: a
// pre-pulled base and COPY only), so building it starts no container process
// and has no CPU to bound; every container these tests start is a `docker run`
// the wrapper below bounds.
//
// KRAN_TEST_DOCKER_CPUS=N bounds every container these tests start (the sync
// helper, the repair's throwaway containers, their own helpers) to N CPUs: a
// `docker` in front of the real one in PATH adds `--cpus N` to each `docker
// run` (an explicit --cpus later in the arguments wins). Run them on a
// machine that limits container runs as
//
//	gx10-box env KRAN_TEST_DOCKER=1 KRAN_TEST_DOCKER_CPUS=4 GOROOT=$(go env GOROOT) \
//	    go test ./internal/execenv/ -run 'TestRootOwnedEntriesIn|TestUnrepairableVolumeSlot|TestHostSlotReplaced' -count=1 -v
func ownerDockerEnv(t *testing.T, volume bool) *testEnv {
	t.Helper()
	if n := os.Getenv("KRAN_TEST_DOCKER_CPUS"); n != "" {
		real, err := exec.LookPath("docker")
		if err != nil {
			t.Skip("docker not found")
		}
		dir := t.TempDir()
		wrapper := "#!/bin/sh\nif [ \"$1\" = run ]; then shift; exec " + real + " run --cpus " + n + " \"$@\"; fi\nexec " + real + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	ns := "kran-test-owner-" + randHex(3)
	te := newContainerEnv(t, volume, func(o *Options, tun *tunables) {
		o.Namespace = ns
		tun.runnerDockerfile = ownerRunnerDockerfile
	})
	t.Cleanup(func() {
		if dk, _ := te.m.docker(); dk != nil {
			dk.run(context.Background(), nil, "rmi", "--force", te.m.imageTag())
		}
	})
	return te
}

const otherOwnerRepo = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

// The fault of 2026-12-02 in a real sync helper: a slot holds a directory
// and a file of uid 0 (what a nested root container leaves) that the
// manifest no longer has. The sync, a plain uid, cannot delete them; kran
// gives them back as root inside that slot, and the same Diff goes through
// in the same slot. A neighbour slot's root-owned file is not touched.
func TestRootOwnedEntriesInAVolumeSlotAreRepairedInARealHelper(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root the sync could delete the entries itself: the test proves nothing")
	}
	te := ownerDockerEnv(t, true)
	m := te.m
	ctx := context.Background()
	files := map[string]string{"f.txt": "kept"}
	ref, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, ownerRepo, files)
	m.ReleaseSlot(ref)
	other, err := m.AcquireSlot(ctx, otherOwnerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(other, otherOwnerRepo, map[string]string{"keep": "neighbour"})
	m.ReleaseSlot(other)
	dk, _ := m.docker()
	root := func(script string) string {
		t.Helper()
		out, err := dk.run(ctx, nil, "exec", "--user", "0", m.syncName(), "sh", "-c", script)
		if err != nil {
			t.Fatalf("%s: %v %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	p := ctrSlots + "/" + ref.Path
	op := ctrSlots + "/" + other.Path
	uid, gid := strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid())
	root("mkdir -p " + p + "/.l255-proof/out && echo '{}' > " + p + "/.l255-proof/out/parser_branch.json && chown -R 0:0 " + p + "/.l255-proof/out && chown " + uid + ":" + gid + " " + p + "/.l255-proof && chmod 755 " + p + "/.l255-proof/out && echo x > " + op + "/rootfile && chown 0:0 " + op + "/rootfile && ln -s " + op + "/rootfile " + p + "/.l255-proof/out/lnk-to-neighbour") // a link to the neighbour's file in the root-owned directory the sync cannot clean: the repair gives back the link itself, never its target

	again, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil || again.Index != ref.Index {
		t.Fatalf("acquire: %v %+v %+v", err, again, ref)
	}
	plan, err := m.Diff(ctx, again, manifestOf(files))
	if err != nil {
		t.Fatalf("Diff of the poisoned slot: %v\n%s", err, te.log.String())
	}
	if plan.Slot != again || !plan.Committed {
		t.Fatalf("plan %+v: want the same slot, brought up to date", plan)
	}
	if got := root("test -e " + p + "/.l255-proof && echo there || echo gone"); got != "gone" {
		t.Errorf(".l255-proof is %s after the sync", got)
	}
	if got := root("cat " + p + "/f.txt"); got != "kept" {
		t.Errorf("f.txt: %q", got)
	}
	if got := root("stat -c %u " + op + "/rootfile"); got != "0" {
		t.Errorf("the neighbour slot's file is owned by %s: the repair left its slot", got)
	}
	log := te.log.String()
	for _, want := range []string{"permission denied", "of another user back to the sync user as root", ".l255-proof/out"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
}

// The same slot where kran gets no root: the job is not failed, it gets
// another slot; the poisoned one is out of use and the reaper removes it as
// root through the helper.
func TestUnrepairableVolumeSlotIsReplacedAndReaped(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root the sync could delete the entries itself: the test proves nothing")
	}
	te := ownerDockerEnv(t, true)
	m := te.m
	ctx := context.Background()
	files := map[string]string{"f.txt": "kept"}
	ref, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, ownerRepo, files)
	m.ReleaseSlot(ref)
	dk, _ := m.docker()
	p := ctrSlots + "/" + ref.Path
	if out, err := dk.run(ctx, nil, "exec", "--user", "0", m.syncName(), "sh", "-c",
		"mkdir -p "+p+"/.x/out && echo '{}' > "+p+"/.x/out/a.json && chown -R 0:0 "+p+"/.x && chmod 755 "+p+"/.x"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	m.tun.repairOwner = func(context.Context, *slot) (ownerRepair, error) {
		return ownerRepair{}, fmt.Errorf("no way to get root here")
	}
	again, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := m.Diff(ctx, again, manifestOf(files))
	if err != nil {
		t.Fatalf("the job was failed: %v\n%s", err, te.log.String())
	}
	if plan.Slot.Index == again.Index {
		t.Fatalf("plan %+v: the poisoned slot %d was kept", plan, again.Index)
	}
	// The reaper takes the unusable slot at once and removes it as root.
	gone := m.pool.stale(24*time.Hour, nil)
	if len(gone) != 1 || gone[0].index != again.Index {
		t.Fatalf("the reaper's slots: %d", len(gone))
	}
	if err := m.removeSlot(ctx, gone[0]); err != nil {
		t.Fatalf("removeSlot: %v\n%s", err, te.log.String())
	}
	if _, err := dk.run(ctx, nil, "exec", m.syncName(), "test", "-e", p); err == nil {
		t.Error("the poisoned slot is still in the volume")
	}
}

// A host slot (a Linux node with its own Docker, rootful): the entries of
// uid 0 are given back by a throwaway container that mounts only that slot.
func TestRootOwnedEntriesInAHostSlotAreRepairedByAThrowawayContainer(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root the sync could delete the entries itself: the test proves nothing")
	}
	te := ownerDockerEnv(t, false)
	m := te.m
	if m.useVolume() {
		t.Skip("this Docker is rootless: its slots are in the volume")
	}
	ctx := context.Background()
	if err := m.ensureContainerReady(ctx, nil); err != nil { // the runner image, as a container job builds it
		t.Fatal(err)
	}
	files := map[string]string{"f.txt": "kept"}
	ref, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, ownerRepo, files)
	m.ReleaseSlot(ref)
	dk, _ := m.docker()
	image := m.imageTag()
	rootIn := func(dir, script string) {
		t.Helper()
		out, err := dk.run(ctx, nil, "run", "--rm", "--cpus", "1", "--user", "0", "--pull=never", "--network", "none",
			"--mount", "type=bind,src="+dir+",dst=/s", "--entrypoint", "sh", image, "-c", script)
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	// A failed test must not leave entries the user cannot remove.
	t.Cleanup(func() {
		dk.run(ctx, nil, "run", "--rm", "--cpus", "1", "--user", "0", "--pull=never", "--network", "none",
			"--mount", "type=bind,src="+ref.Path+",dst=/s", "--entrypoint", "sh", image, "-c",
			"chown -R "+strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid())+" /s")
	})
	rootIn(ref.Path, "mkdir -p /s/.l255-proof/out && echo '{}' > /s/.l255-proof/out/parser_branch.json && chown -R 0:0 /s/.l255-proof/out && chmod 755 /s/.l255-proof/out")
	if err := os.RemoveAll(filepath.Join(ref.Path, ".l255-proof")); err == nil {
		t.Fatal("the node's own uid removed a root-owned directory: the test proves nothing")
	}
	again, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil || again.Index != ref.Index {
		t.Fatalf("acquire: %v %+v %+v", err, again, ref)
	}
	plan, err := m.Diff(ctx, again, manifestOf(files))
	if err != nil {
		t.Fatalf("Diff of the poisoned host slot: %v\n%s", err, te.log.String())
	}
	if plan.Slot != again || !plan.Committed {
		t.Fatalf("plan %+v", plan)
	}
	if _, err := os.Lstat(filepath.Join(ref.Path, ".l255-proof")); err == nil {
		t.Error(".l255-proof is still there")
	}
	if !strings.Contains(te.log.String(), "of another user back to the sync user as root") {
		t.Errorf("not logged:\n%s", te.log.String())
	}
}

// A host slot replaced by a symlink to elsewhere (what a job's `ln -s /etc 3`
// does): the daemon refuses it before any container starts; and if the swap
// comes after that check, the container the engine started on the link's
// target finds another directory than the one checked and changes nothing.
// Run through gx10-box: see the note at the top of the real-Docker tests.
func TestHostSlotReplacedByASymlinkIsNeverRepaired(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("as root the test proves nothing")
	}
	te := ownerDockerEnv(t, false)
	m := te.m
	if m.useVolume() {
		t.Skip("this Docker is rootless: its slots are in the volume")
	}
	ctx := context.Background()
	if err := m.ensureContainerReady(ctx, nil); err != nil {
		t.Fatal(err)
	}
	ref, err := m.AcquireSlot(ctx, ownerRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, ownerRepo, map[string]string{"f.txt": "kept"})
	m.ReleaseSlot(ref)
	dk, _ := m.docker()
	image := m.imageTag()
	outside := filepath.Join(te.dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	rootRun := func(dir, script string) {
		t.Helper()
		out, err := dk.run(ctx, nil, "run", "--rm", "--cpus", "1", "--user", "0", "--pull=never", "--network", "none",
			"--mount", "type=bind,src="+dir+",dst=/s", "--entrypoint", "sh", image, "-c", script)
		if err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	rootRun(outside, "echo x > /s/rootfile && chown 0:0 /s/rootfile")
	t.Cleanup(func() { rootRun(outside, "chown -R "+strconv.Itoa(os.Getuid())+":"+strconv.Itoa(os.Getgid())+" /s") })
	owner := func() string {
		out, err := dk.run(ctx, nil, "run", "--rm", "--cpus", "1", "--user", "0", "--pull=never", "--network", "none",
			"--mount", "type=bind,src="+outside+",dst=/s", "--entrypoint", "stat", image, "-c", "%u", "/s/rootfile")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	// The slot's directory, kept aside, and a link to elsewhere in its place.
	real := ref.Path + ".real"
	if err := os.Rename(ref.Path, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, ref.Path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(ref.Path); os.Rename(real, ref.Path) })
	var s *slot
	m.pool.mu.Lock()
	s = m.pool.repos[poolKey(ownerRepo, locHost)][0]
	m.pool.mu.Unlock()
	if _, err := m.repairHostSlot(ctx, dk, s, applyReq{Op: "repair", Slot: ownerRepo + "/0", Uid: os.Getuid(), Gid: os.Getgid()}); err == nil {
		t.Fatal("the symlinked slot was repaired")
	}
	if got := owner(); got != "0" {
		t.Fatalf("the target of the slot's symlink is owned by %s: it was changed", got)
	}
	// A swap after the daemon's check: the identity it passed is the real
	// slot's, the engine mounts the link's target.
	id, err := slotIdentity(m.l.slotsDir(), ownerRepo, 1) // any other directory
	if err != nil {
		os.MkdirAll(filepath.Join(m.l.slotsDir(), ownerRepo, "1"), 0o755)
		id, err = slotIdentity(m.l.slotsDir(), ownerRepo, 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := applyReq{Op: "repair", Slot: ownerRepo + "/0", Uid: os.Getuid(), Gid: os.Getgid(), Dev: id.Dev, Ino: id.Ino}
	if _, err := m.runHostRepair(ctx, dk, image, ref.Path, ownerRepo+"/0", req); err == nil || !strings.Contains(err.Error(), "not the directory the node checked") {
		t.Fatalf("the container on the swapped slot: %v", err)
	}
	if got := owner(); got != "0" {
		t.Fatalf("the target of the slot's symlink is owned by %s after the container run", got)
	}
}

// ownerRunnerDockerfile is testRunnerDockerfile without its `RUN apk add`
// step: these tests start no job (no setpriv, no flock), only the sync helper
// and root containers that run busybox tools.
const ownerRunnerDockerfile = "FROM alpine:3.20\nCOPY kran-init /usr/local/lib/kran/init\nCOPY kran /usr/local/lib/kran/kran\nLABEL kran.runner=\"test\"\n"
