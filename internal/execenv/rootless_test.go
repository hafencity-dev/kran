package execenv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A rootless Docker daemon on Linux maps the job's uid to another uid on
// the host, so a host directory of the node's account is not the job's to
// write: container slots go to the volume there, as on macOS.
func TestRootlessDockerKeepsContainerSlotsInTheVolume(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the host layout exists on Linux only")
	}
	te := newTestEnv(t)
	if got := te.m.slotLocFor(proto.RuntimeContainer); got != locHost {
		t.Fatalf("rootful Linux: container slots %s, want %s", got, locHost)
	}
	te.m.rootless.Store(true)
	if got := te.m.slotLocFor(proto.RuntimeContainer); got != locVolume {
		t.Fatalf("rootless Linux: container slots %s, want %s", got, locVolume)
	}
	if got := te.m.slotLocFor(proto.RuntimeNative); got != locHost {
		t.Fatalf("rootless Linux: native slots %s, want %s", got, locHost)
	}
	if te.m.vmLayout() {
		t.Fatal("a rootless daemon on Linux is not a VM: its kernel is the host's")
	}
}

// The job's Docker socket is the one of the daemon that runs it: a rootless
// daemon's own socket, never the /var/run/docker.sock of the host's rootful
// daemon.
func TestHostSocketOfARootlessDaemon(t *testing.T) {
	rootless := &dockerEnv{sock: "/run/user/1003/docker.sock", info: dockerInfo{SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"}}}
	rootful := &dockerEnv{sock: "/var/run/docker.sock", info: dockerInfo{SecurityOptions: []string{"name=seccomp,profile=builtin"}}}
	vm := &dockerEnv{sock: "/Users/u/.colima/default/docker.sock"}
	want := "/var/run/docker.sock"
	if runtime.GOOS == "linux" {
		if got := rootless.hostSocket(); got != rootless.sock {
			t.Errorf("rootless: %s, want %s", got, rootless.sock)
		}
	}
	if got := rootful.hostSocket(); got != want {
		t.Errorf("rootful: %s, want %s", got, want)
	}
	if got := vm.hostSocket(); got != want {
		t.Errorf("a VM's daemon: %s, want %s (the socket inside the VM)", got, want)
	}
}

// The access check finds a workspace the job's user cannot write before a
// job does: the start fails as "runtime unavailable" with the reason, the
// runtime shows it, and it heals once the host is fixed.
func TestAccessCheckNamesAWorkspaceTheJobCannotWrite(t *testing.T) {
	te := newContainerEnv(t, false)
	if te.m.useVolume() {
		t.Skip("slots live in the volume here; this check breaks a host slots directory")
	}
	if os.Getuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	ctx := context.Background()
	probe := filepath.Join(te.m.l.slotsDir(), ".kran-access")
	if err := os.MkdirAll(probe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(probe, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(probe, 0o755) })
	if dk, _ := te.m.docker(); dk != nil {
		// A check that passed (at construction, when an earlier test had
		// built the image) holds until the image or the layout change:
		// stand in for such a change.
		dk.mu.Lock()
		dk.accessKey = ""
		dk.mu.Unlock()
	}
	err := te.m.ensureContainerReady(ctx, nil)
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "cannot write their workspace") {
		t.Fatalf("a start on a node whose jobs cannot write: %v", err)
	}
	te.m.Refresh(ctx)
	rts := te.m.Runtimes(ctx)
	if len(rts) < 2 || rts[1].Available || !strings.Contains(rts[1].Reason, "cannot write their workspace") {
		t.Fatalf("the runtime after the failed check: %+v", rts)
	}
	os.Chmod(probe, 0o755)
	dk, _ := te.m.docker()
	dk.mu.Lock()
	dk.accessAt = time.Time{} // the recheck is due
	dk.mu.Unlock()
	te.m.Refresh(ctx)
	if rts := te.m.Runtimes(ctx); len(rts) < 2 || !rts[1].Available {
		t.Fatalf("the runtime after the fix: %+v", rts)
	}
}

// A rootless daemon's job containers get no kill score from kran, and the
// runtime says so (proto.Runtime.NoKillScore), so no idle job lends its
// memory there (SPEC §6.3); a rootful one's do.
func TestNoKillScoreOnRootlessDocker(t *testing.T) {
	rootless := dockerInfo{SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"}}
	rootful := dockerInfo{SecurityOptions: []string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"}}
	if !noKillScore(rootless) {
		t.Error("rootless Docker: borrowers get a kill score, want none")
	}
	if noKillScore(rootful) {
		t.Error("rootful Docker: borrowers get no kill score, want 1000")
	}
}
