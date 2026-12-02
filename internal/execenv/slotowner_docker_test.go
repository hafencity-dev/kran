package execenv

import (
	"context"
	"fmt"
	"os"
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
func ownerDockerEnv(t *testing.T, volume bool) *testEnv {
	t.Helper()
	ns := "kran-test-owner-" + randHex(3)
	te := newContainerEnv(t, volume, func(o *Options, tun *tunables) { o.Namespace = ns })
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
	root("mkdir -p " + p + "/.l255-proof/out && echo '{}' > " + p + "/.l255-proof/out/parser_branch.json && chown -R 0:0 " + p + "/.l255-proof/out && chown " + uid + ":" + gid + " " + p + "/.l255-proof && chmod 755 " + p + "/.l255-proof/out && echo x > " + op + "/rootfile && chown 0:0 " + op + "/rootfile")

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
