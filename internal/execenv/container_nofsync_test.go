package execenv

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestContainerFsyncOff runs the real runner-init.sh in a container: with
// runtime.container.fsync = "off" the job's fsync of its own files answers
// 0 without reaching the kernel (a /proc file is the probe: EINVAL when the
// call reaches the kernel), what outlives the job still syncs for real
// (/kran/cache, shown by the supervisor's trace), a pipe keeps its error,
// the job's log says once that fsync is off, and with the setting "on"
// nothing changes.
//
//	KRAN_TEST_DOCKER=1 go test -run ContainerFsyncOff ./internal/execenv/
func TestContainerFsyncOff(t *testing.T) {
	const probe = "/proc/sys/kernel/hostname"
	run := func(t *testing.T, off bool) (out, errOut string) {
		t.Helper()
		te := newContainerEnv(t, false, func(o *Options, tun *tunables) { o.FsyncOff = off; tun.nofsyncTrace = "/tmp/nofsync-trace" })
		if got := te.m.Runtimes(context.Background())[1].FsyncOff; got != off {
			t.Errorf("node info says fsync_off = %v, want %v", got, off)
		}
		ref, err := te.m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"sub/f": "x"})
		p := te.startCtr(ref, sh(`set -e
k=/usr/local/lib/kran/kran
echo "hostname-file=$($k fsyncprobe `+probe+`)"
echo "pipe=$($k fsyncprobe pipe)"
echo x >/kran/cache/probe; echo x >/tmp/probe
echo "cache=$($k fsyncprobe /kran/cache/probe)"
echo "tmp=$($k fsyncprobe /tmp/probe)"
echo "workspace=$($k fsyncprobe f)"
cat /tmp/nofsync-trace 2>/dev/null || true`))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut = output(t, p)
		if exit.Code != 0 {
			t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
		}
		return out, errOut
	}
	t.Run("off", func(t *testing.T) {
		out, errOut := run(t, true)
		// What unit tests on a bare host cannot show: the placed job itself
		// got the filter. A layer above the container (WSL2's init holds the
		// tree's one seccomp listener, measured 2026-11-24) makes every job
		// say "fsync stays on" while the supervisor's own tests pass.
		if strings.Contains(errOut, "fsync stays on in this job") || strings.Contains(errOut, "kran adds no fsync filter of its own") {
			t.Fatalf("the container job did not get fsync off, it ran with it on:\n%s\n%s", out, errOut)
		}
		for _, want := range []string{"hostname-file=0\n", "pipe=invalid argument\n", "tmp=0\n", "workspace=0\n",
			"skip fsync /tmp/probe\n", "skip fsync " + ctrRoot + "/sub/f\n", "pass fsync /kran/cache/probe\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s\n%s", want, out, errOut)
			}
		}
		if n := strings.Count(errOut, "fsync is off on this node"); n != 1 {
			t.Errorf("the notice appears %d times, want once in:\n%s", n, errOut)
		}
	})
	t.Run("mark-unwritable", func(t *testing.T) {
		te := newContainerEnv(t, false, func(o *Options, tun *tunables) { o.FsyncOff = true })
		ref, err := te.m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"sub/f": "x"})
		dir := te.m.pool.l.repoSlots(testRepo)
		os.Chmod(dir, 0o500)
		defer os.Chmod(dir, 0o700)
		p := te.startCtr(ref, sh(`/usr/local/lib/kran/kran fsyncprobe `+probe))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 || !strings.Contains(out, "invalid argument") || !strings.Contains(errOut, "fsync stays on in this job") {
			t.Errorf("a job whose slot mark cannot be written must keep fsync on and say so: exit %d\n%s\n%s", exit.Code, out, errOut)
		}
	})
	t.Run("on", func(t *testing.T) {
		out, errOut := run(t, false)
		if !strings.Contains(out, "hostname-file=invalid argument\n") || strings.Contains(out, "skip ") {
			t.Errorf("with fsync on, calls must reach the kernel:\n%s\n%s", out, errOut)
		}
		if strings.Contains(errOut, "fsync is off") {
			t.Errorf("the notice appears with fsync on:\n%s", errOut)
		}
	})
}
