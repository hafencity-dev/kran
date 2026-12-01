package execenv

import (
	"context"
	"errors"
	"os"
	"os/exec"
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

// kran gives a borrower's container its kill score on rootless Docker too
// (a raise needs no privilege; measured 2026-12-01: 1000 read back over an
// inherited 200), so the runtime says no_kill_score=false there as on
// rootful Docker, and an idle job's room is lent there (SPEC §6.3).
func TestBorrowerKillScoreOnRootlessDocker(t *testing.T) {
	rootless := dockerInfo{SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless", "name=cgroupns"}}
	rootful := dockerInfo{SecurityOptions: []string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"}}
	if noKillScore(rootless) || noKillScore(rootful) {
		t.Errorf("no_kill_score rootless %v, rootful %v; want false for both", noKillScore(rootless), noKillScore(rootful))
	}
	if score, ok := ctrOOMScore(&superSpec{Borrower: true}, true); !ok || score != 1000 {
		t.Errorf("a borrower on rootless Docker gets %d %v, want 1000", score, ok)
	}
	for _, spec := range []superSpec{{LendsMem: true}, {Kept: true, NodeLendsMem: true}, {MemMax: gib}, {}} {
		if score, ok := ctrOOMScore(&spec, true); ok && score >= ctrOOMScoreBorrower {
			t.Errorf("%+v on rootless Docker gets %d, not below a borrower's 1000", spec, score)
		}
	}
}

// TestBorrowerKillScoreInRealRootlessContainer (KRAN_TEST_DOCKER=1, a
// rootless daemon): the borrower's score reaches the container's
// processes, as the kernel reads it.
func TestBorrowerKillScoreInRealRootlessContainer(t *testing.T) {
	dockerTests(t)
	cli := dockerCLIForTests()
	out, err := exec.Command(cli, "info", "--format", "{{json .SecurityOptions}}").Output()
	if err != nil || !strings.Contains(string(out), "name=rootless") {
		t.Skip("needs a rootless Docker daemon; this one is not (or not reachable)")
	}
	const image = "alpine:3.24.3"
	if exec.Command(cli, "image", "inspect", image).Run() != nil {
		t.Skipf("image %s not present (no pull in tests)", image)
	}
	args := append([]string{"run", "--rm", "--pull", "never", "--label", "kran.ns=kran-test"}, ctrLimitArgs(&superSpec{MemMax: 256 << 20, CPUs: 1, CPUAskCap: true, Borrower: true}, true)...)
	args = append(args, image, "cat", "/proc/self/oom_score_adj")
	got, err := exec.Command(cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %q: %v: %s", args, err, got)
	}
	if s := strings.TrimSpace(string(got)); s != "1000" {
		t.Errorf("oom_score_adj of a borrower on rootless Docker %q, want 1000", s)
	}
}
