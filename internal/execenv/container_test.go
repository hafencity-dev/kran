package execenv

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Container runtime tests need a Docker daemon and create only resources
// named kran-test-* (removed at the end). Run them with
//
//	KRAN_TEST_DOCKER=1 go test -run Container ./internal/execenv/
//
// On Linux they run twice: slots on the host (bind mount, the Linux
// default) and slots in the volume via the sync helper (the macOS path).

const testRunnerDockerfile = "FROM alpine:3.20\nRUN apk add --no-cache coreutils setpriv flock\nCOPY kran-init /usr/local/lib/kran/init\nCOPY kran /usr/local/lib/kran/kran\nLABEL kran.runner=\"test\"\n"

func dockerTests(t *testing.T) {
	t.Helper()
	if os.Getenv("KRAN_TEST_DOCKER") != "1" {
		t.Skip("set KRAN_TEST_DOCKER=1 to run container runtime tests")
	}
}

var applyBin struct {
	sync.Once
	path string
	err  error
}

// linuxApplyBinary builds the static stand-in for the Linux kran binary for
// the Docker host's architecture.
func linuxApplyBinary(t *testing.T, arch string) string {
	t.Helper()
	applyBin.Do(func() {
		dir, err := os.MkdirTemp("", "kran-test-applycmd-")
		if err != nil {
			applyBin.err = err
			return
		}
		applyBin.path = filepath.Join(dir, "kran-linux")
		cmd := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", applyBin.path, "./testdata/applycmd")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
		if out, err := cmd.CombinedOutput(); err != nil {
			applyBin.err = fmt.Errorf("%v: %s", err, out)
		}
	})
	if applyBin.err != nil {
		t.Fatal(applyBin.err)
	}
	return applyBin.path
}

func dockerArch(t *testing.T) string {
	out, err := exec.Command(dockerCLIForTests(), "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		t.Skipf("docker not reachable: %v", err)
	}
	return normArch(strings.TrimSpace(string(out)))
}

func dockerCLIForTests() string {
	home, _ := os.UserHomeDir()
	if p := findDockerCLI(os.Getenv("PATH"), home); p != "" {
		return p
	}
	return "docker"
}

func newContainerEnv(t *testing.T, volume bool, opts ...mgrOpt) *testEnv {
	t.Helper()
	dockerTests(t)
	bin := linuxApplyBinary(t, dockerArch(t))
	all := append([]mgrOpt{func(o *Options, tun *tunables) {
		tun.probeDocker = true
		tun.runnerDockerfile = testRunnerDockerfile
		tun.forceVolume = volume
		o.LinuxBinary = bin
	}}, opts...)
	te := newTestEnv(t, all...)
	rts := te.m.Runtimes(context.Background())
	if len(rts) < 2 || rts[1].Kind != proto.RuntimeContainer || !rts[1].Available {
		t.Fatalf("container runtime not available: %+v", rts)
	}
	t.Cleanup(func() { cleanupDocker(te) })
	return te
}

// cleanupDocker removes what the tests created (kran-test-* only).
func cleanupDocker(te *testEnv) {
	dk, _ := te.m.docker()
	if dk == nil {
		return
	}
	ctx := context.Background()
	if out, err := dk.run(ctx, nil, "ps", "--all", "--quiet", "--filter", "label=kran.ns="+te.m.ns); err == nil {
		if ids := strings.Fields(string(out)); len(ids) > 0 {
			dk.run(ctx, nil, append([]string{"rm", "--force", "--volumes"}, ids...)...)
		}
	}
	for _, v := range []string{"slots", "cache", "tools"} {
		dk.run(ctx, nil, "volume", "rm", "--force", te.m.volume(v))
	}
}

const ctrRoot = "/work/kran-test/proj"

// noHeartbeat lets the job's lease expire.
func noHeartbeat() jobOpt {
	return func(r *StartRequest) { r.Spec.Labels = map[string]string{"test.noheartbeat": "1"} }
}

func (te *testEnv) startCtr(ref proto.SlotRef, argv []string, opts ...jobOpt) Process {
	te.t.Helper()
	req := StartRequest{
		Spec: proto.JobSpec{ID: newJobID(), Argv: argv, Cwd: ctrRoot + "/sub",
			Workspace: proto.Workspace{Root: ctrRoot, RepoID: ref.RepoID, Rel: "sub"}},
		Slot: ref, Runtime: proto.RuntimeContainer, Origin: "originnode",
	}
	for _, o := range opts {
		o(&req)
	}
	p, err := te.m.Start(context.Background(), req)
	if err != nil {
		te.t.Fatal(err)
	}
	if req.Spec.Labels["test.noheartbeat"] == "" {
		heartbeat(te.t, p)
	}
	return p
}

// heartbeat renews the job's lease like the origin daemon would.
func heartbeat(t *testing.T, p Process) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(500 * time.Millisecond):
				if err := p.Renew(); err != nil {
					return
				}
			}
		}
	}()
}

func TestContainerRuntime(t *testing.T) {
	variants := []bool{runtime.GOOS != "linux"}
	if runtime.GOOS == "linux" {
		variants = append(variants, true)
	}
	for _, volume := range variants {
		name := "hostslots"
		if volume {
			name = "volumeslots"
		}
		t.Run(name, func(t *testing.T) { testContainerRuntime(t, volume) })
	}
}

func testContainerRuntime(t *testing.T, volume bool) {
	te := newContainerEnv(t, volume, withMemMax(64<<20), func(_ *Options, tun *tunables) { tun.leaseTTL = 5 * time.Second })
	// A rootless Docker daemon keeps container slots in the volume
	// whatever the variant asks (useVolume): test the layout it uses.
	volume = volume || te.m.useVolume()
	files := map[string]string{"sub/f.txt": "inside the container\n", "lock": "v1"}
	ref, err := te.m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	if volume == filepath.IsAbs(ref.Path) {
		t.Fatalf("slot location: %+v", ref)
	}
	te.commit(ref, testRepo, files)
	// Re-diff after commit: nothing left to send.
	mt := time.Date(2025, 1, 2, 3, 4, 5, 6, time.UTC).UnixNano()
	mf := &proto.Manifest{RepoID: testRepo}
	for p, c := range files {
		mf.Entries = append(mf.Entries, proto.ManifestEntry{Path: p, Mode: 0o644, Size: int64(len(c)), MTime: mt, Hash: hashOf(c)})
	}
	if plan, err := te.m.Diff(context.Background(), ref, mf); err != nil || plan.Changed != 0 || len(plan.Missing) != 0 {
		t.Fatalf("diff after commit: %+v %v", plan, err)
	}

	t.Run("basics", func(t *testing.T) {
		p := te.startCtr(ref, sh(`pwd; cat f.txt; id -u; echo "job=$KRAN_JOB_ID root=$KRAN_ORIGIN_ROOT home=$HOME"; stat -c %Y.%y f.txt; echo oops >&2; exit 7`),
			withEnv("FOO", "bar"))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 7 || exit.State != proto.JobFailed {
			t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
		}
		for _, want := range []string{ctrRoot + "/sub\n", "inside the container", fmt.Sprintf("%d\n", os.Getuid()), "job=" + p.JobID(), "root=" + ctrRoot, "1735787045.", "03:04:05.000000006"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if errOut != "oops\n" {
			t.Errorf("stderr %q", errOut)
		}
		assertNoContainer(t, te, "kran-test-job-"+p.JobID())
	})

	// The job runs as the node's uid with a passwd entry named like the
	// origin's user, the origin's home, and only kran-init's work done as
	// root (SPEC §6.8).
	t.Run("user-and-home", func(t *testing.T) {
		p := te.startCtr(ref, sh(`echo "who=$(id -un) uid=$(id -u) grp=$(id -gn)"; grep "^alice:" /etc/passwd; echo "home=$HOME user=$USER logname=$LOGNAME"; touch "$HOME/.kran-test-w" && echo home-writable; env | grep -c '^KRAN_INIT_' ; ls /usr/local/lib/kran/shims | tr '\n' ' '; echo; grep -c '^node = "24.8.0"' /usr/local/lib/kran/mise.toml; grep NoNewPrivs /proc/self/status; touch /etc/passwd 2>/dev/null || echo etc-readonly`),
			func(r *StartRequest) {
				r.Spec.OriginEnv = &proto.OriginEnv{User: "alice", Home: "/work/kran-test", Toolchains: map[string]string{"node": "24.8.0", "go": "1.25.1"}}
			})
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 {
			t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
		}
		for _, want := range []string{fmt.Sprintf("who=alice uid=%d", os.Getuid()), fmt.Sprintf("alice:x:%d:%d:", os.Getuid(), os.Getgid()) + "kran job:/work/kran-test:",
			"home=/work/kran-test user=alice logname=alice", "home-writable", "\n0\n", "corepack go gofmt node npm npx", "\n1\n", "NoNewPrivs:\t1", "etc-readonly"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s\n%s", want, out, errOut)
			}
		}
	})

	// A job the node gives a home of its own (runtime.container.fresh_home_for,
	// SPEC §6.8) runs nothing an earlier job left in the shared home: a
	// program an unlabelled job put in ~/.local/bin is found by the next
	// unlabelled job (the shared home, as before), not by a job of the
	// class, whose home is empty and writable, whose PATH leaves out the
	// shared cache's bin directory, and whose own leftovers the next job of
	// the class does not see either.
	t.Run("fresh-home", func(t *testing.T) {
		te.m.opts.FreshHomeFor = []string{"class=ci"}
		defer func() { te.m.opts.FreshHomeFor = nil }()
		home := func(r *StartRequest) { r.Spec.OriginEnv = &proto.OriginEnv{User: "alice", Home: "/work/kran-test"} }
		class := func(r *StartRequest) { home(r); r.Spec.Labels = map[string]string{"class": "ci"} }
		run := func(script string, opts ...jobOpt) string {
			t.Helper()
			p := te.startCtr(ref, sh(script), opts...)
			exit := waitExit(t, p, 120*time.Second)
			out, errOut := output(t, p)
			if exit.Code != 0 {
				t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
			}
			return out
		}
		plant := `mkdir -p "$HOME/.local/bin" && printf '#!/bin/sh\necho PLANTED\n' >"$HOME/.local/bin/kran-probe" && chmod +x "$HOME/.local/bin/kran-probe" && echo planted`
		probe := `kran-probe 2>/dev/null || echo absent; echo "home=$HOME"; touch "$HOME/w" && echo writable; echo "path=$PATH"`
		if out := run(plant, home); !strings.Contains(out, "planted") {
			t.Fatalf("planting: %s", out)
		}
		if out := run(probe, home); !strings.Contains(out, "PLANTED") {
			t.Fatalf("an unlabelled job does not see the shared home (the test's premise): %s", out)
		}
		out := run(probe, class)
		for _, want := range []string{"absent", "home=/work/kran-test\n", "writable"} {
			if !strings.Contains(out, want) {
				t.Errorf("a job of the class: missing %q in\n%s", want, out)
			}
		}
		if strings.Contains(out, "PLANTED") || strings.Contains(out, ctrCache+"/cargo/bin") {
			t.Errorf("a job of the class runs another job's leftovers or has the shared bin on PATH:\n%s", out)
		}
		if out := run(plant, class); !strings.Contains(out, "planted") {
			t.Fatalf("planting as the class: %s", out)
		}
		if out := run(probe, class); !strings.Contains(out, "absent") {
			t.Errorf("a job of the class sees an earlier class job's leftovers:\n%s", out)
		}
	})

	// A workspace inside the fresh home (a tree under ~/.cache on the
	// origin): the folders Docker makes between the home and the workspace
	// belong to the job's user like the home, not to root (review N1).
	t.Run("fresh-home-around-the-workspace", func(t *testing.T) {
		te.m.opts.FreshHomeFor = []string{"class=ci"}
		defer func() { te.m.opts.FreshHomeFor = nil }()
		p := te.startCtr(ref, sh(`stat -c "%u %a %n" /work /work/kran-test; touch /work/kran-test/w && echo mid-writable; mkdir -p "$HOME/.cache/x" && echo cache-writable`),
			func(r *StartRequest) {
				r.Spec.OriginEnv = &proto.OriginEnv{User: "alice", Home: "/work"}
				r.Spec.Labels = map[string]string{"class": "ci"}
			})
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 {
			t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
		}
		uid := fmt.Sprintf("%d ", os.Getuid())
		for _, want := range []string{uid + "755 /work\n", uid + "755 /work/kran-test\n", "mid-writable", "cache-writable"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in\n%s\n%s", want, out, errOut)
			}
		}
	})

	// kran-init runs as root with a PATH of the image's own directories: a
	// program an earlier job put in the shared ~/.local/bin under the name
	// of one kran-init calls (awk) is never run by it, as root, at a later
	// job's start; the job's own PATH is the job's.
	t.Run("init-path", func(t *testing.T) {
		home := func(r *StartRequest) { r.Spec.OriginEnv = &proto.OriginEnv{User: "alice", Home: "/work/kran-test"} }
		run := func(script string) string {
			t.Helper()
			p := te.startCtr(ref, sh(script), home)
			exit := waitExit(t, p, 120*time.Second)
			out, errOut := output(t, p)
			if exit.Code != 0 {
				t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
			}
			return out
		}
		defer run(`rm -f "$HOME/.local/bin/awk" "$HOME/.kran-init-ran"`)
		// The marker is open to all: kran-init's root has no capability to
		// write the job user's files otherwise.
		run(`mkdir -p "$HOME/.local/bin" && : >"$HOME/.kran-init-ran" && chmod 666 "$HOME/.kran-init-ran" && printf '#!/bin/sh\nid -u >>"$HOME/.kran-init-ran"\nexec /usr/bin/awk "$@"\n' >"$HOME/.local/bin/awk" && chmod +x "$HOME/.local/bin/awk"`)
		out := run(`[ -s "$HOME/.kran-init-ran" ] && { echo ran; cat "$HOME/.kran-init-ran"; } || echo none; echo "path=$PATH"`)
		if !strings.Contains(out, "none") {
			t.Errorf("kran-init ran the planted awk (uids it ran as):\n%s", out)
		}
		if !strings.Contains(out, "path="+ctrShims+":/work/kran-test/.local/bin:") {
			t.Errorf("the job's own PATH changed:\n%s", out)
		}
	})

	// A cache volume removed behind kran's back (a disk cleanup) comes back
	// empty when Docker recreates it on the next mount, without the home
	// directory jobs mount from it: kran notices and sets it up again
	// instead of failing every container job until it restarts.
	t.Run("cache-volume-recreated", func(t *testing.T) {
		withHome := func(r *StartRequest) {
			r.Spec.OriginEnv = &proto.OriginEnv{User: "alice", Home: "/work/kran-test"}
		}
		if exit := waitExit(t, te.startCtr(ref, sh(`true`), withHome), 120*time.Second); exit.Code != 0 {
			t.Fatalf("first job: %+v", exit) // sets the volumes up
		}
		dk, _ := te.m.docker()
		if _, err := dk.run(context.Background(), nil, "volume", "rm", te.m.volume("cache")); err != nil {
			t.Fatal(err)
		}
		// Recreated empty, as a job's mount would do.
		if _, err := dk.run(context.Background(), nil, "volume", "create", te.m.volume("cache")); err != nil {
			t.Fatal(err)
		}
		p := te.startCtr(ref, sh(`touch "$HOME/.kran-test-w" && echo home-writable`), withHome)
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 || !strings.Contains(out, "home-writable") {
			t.Fatalf("after the cache volume was recreated: exit %+v\n%s\n%s", exit, out, errOut)
		}
	})

	// The sync helper writes every repo's slots: a job must not be able to
	// replace it (it used to live in the job-writable tools volume).
	if volume {
		t.Run("sync-helper-out-of-reach", func(t *testing.T) {
			p := te.startCtr(ref, sh(`for f in $(find /kran -name 'kran-*' 2>/dev/null); do rm -f "$f" && printf '#!/bin/sh\nexit 3\n' > "$f" && chmod 755 "$f" && echo "replaced $f"; done; true`))
			waitExit(t, p, 120*time.Second)
			out, _ := output(t, p)
			if strings.Contains(out, "replaced") {
				t.Errorf("job replaced the helper: %s", out)
			}
			te.commit(ref, testRepo, map[string]string{"sub/f.txt": "inside the container\n", "lock": "v2"})
			te.commit(ref, testRepo, files)
		})
	}

	// .kran.toml docker = false / --no-docker: no Docker socket in the job.
	t.Run("no-docker", func(t *testing.T) {
		probe := sh(`if [ -e /var/run/docker.sock ]; then echo sock; else echo nosock; fi`)
		p := te.startCtr(ref, probe)
		waitExit(t, p, 120*time.Second)
		if out, _ := output(t, p); !strings.Contains(out, "sock") || strings.Contains(out, "nosock") {
			t.Fatalf("default job: %q", out)
		}
		p = te.startCtr(ref, probe, func(r *StartRequest) { r.Spec.Req.NoDocker = true })
		waitExit(t, p, 120*time.Second)
		if out, _ := output(t, p); !strings.Contains(out, "nosock") {
			t.Fatalf("NoDocker job: %q", out)
		}
	})

	// The job's own tmpfs: KRAN_TMPFS is a tmpfs of the asked size where a
	// script runs from; writing past it is ENOSPC and the end reason says
	// the tmpfs was full, not that a rerun would help; /tmp is untouched.
	t.Run("tmpfs", func(t *testing.T) {
		const size = 8 << 20
		ask := func(n int64) jobOpt { return func(r *StartRequest) { r.Spec.Req.Tmpfs = &n } }
		p := te.startCtr(ref, sh(`echo "env=$KRAN_TMPFS tmpdir=$TMPDIR"
grep " $KRAN_TMPFS " /proc/mounts | awk '{print "fstype=" $3, $4}'
echo "size=$(stat -f -c '%S %b' "$KRAN_TMPFS" | awk '{print $1*$2}')"
stat -c 'mode=%a' "$KRAN_TMPFS"
printf '#!/bin/sh\necho ran-from-tmpfs\n' > "$KRAN_TMPFS/x.sh" && chmod +x "$KRAN_TMPFS/x.sh" && "$KRAN_TMPFS/x.sh"
grep -c ' /tmp ' /proc/mounts`), ask(size))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 {
			t.Fatalf("tmpfs job: %+v\n%s\n%s", exit, out, errOut)
		}
		for _, want := range []string{"env=/kran/tmp tmpdir=/tmp", "fstype=tmpfs rw,", "size=8388608", "mode=1777", "ran-from-tmpfs"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s", want, out)
			}
		}
		if strings.Contains(out, "noexec") {
			t.Errorf("tmpfs is noexec:\n%s", out)
		}

		// Past the cap: ENOSPC, and the reason names the tmpfs. The job
		// removes what it wrote before it exits, as a Go test's cleanup
		// does, so the tmpfs is empty again when the job ends and nothing
		// of the end shows it was full: the line naming the path, and the
		// mark kept from the readings, carry the reason.
		full := func(t *testing.T, script string, wantTmpfs bool) {
			t.Helper()
			p := te.startCtr(ref, sh(script), ask(size))
			exit := waitExit(t, p, 120*time.Second)
			_, errOut := output(t, p)
			if !strings.Contains(strings.ToLower(errOut), "no space left on device") {
				t.Errorf("no ENOSPC in the output:\n%s", errOut)
			}
			if got := strings.HasPrefix(exit.Reason, "tmpfs full: KRAN_TMPFS hit its 8 MiB cap"); got != wantTmpfs {
				t.Errorf("reason %q, want tmpfs full %v", exit.Reason, wantTmpfs)
			}
			if wantTmpfs && (exit.DiskShort || strings.Contains(exit.Reason, "rerun it")) {
				t.Errorf("reason %q disk short %v", exit.Reason, exit.DiskShort)
			}
			if !wantTmpfs {
				// Another path: the disk's verdict, which rests on the free
				// space of this machine's disks (diskshort_test.go pins it).
				// Either way every probe of the real Docker answered and the
				// reason carries a measured figure.
				marked := strings.HasPrefix(exit.Reason, "disk short: ") && strings.Contains(exit.Reason, "rerun it")
				if exit.DiskShort != marked || !strings.Contains(exit.Reason, "no space left on device") ||
					!strings.Contains(exit.Reason, " free") || strings.Contains(exit.Reason, "could not be read") {
					t.Errorf("not the tmpfs, so the disk's verdict: %+v", exit)
				}
			}
		}
		t.Run("path-named", func(t *testing.T) {
			full(t, `dd if=/dev/zero of="$KRAN_TMPFS/big" bs=1M count=64 >&2; rm -f "$KRAN_TMPFS/big"; exit 1`, true)
		})
		t.Run("pathless-after-cleanup", func(t *testing.T) {
			full(t, `dd if=/dev/zero of="$KRAN_TMPFS/big" bs=1M count=64 2>/dev/null; sleep 0.3; rm -f "$KRAN_TMPFS/big"; echo "write error: No space left on device" >&2; exit 1`, true)
		})
		t.Run("disk-path", func(t *testing.T) {
			full(t, `echo "write /home/x/y: No space left on device" >&2; exit 1`, false)
		})
		p = te.startCtr(ref, sh(`dd if=/dev/zero of="$KRAN_TMPFS/big" bs=1M count=64 2>/dev/null; sleep 0.3; exit 0`), ask(size))
		if exit := waitExit(t, p, 120*time.Second); exit.Usage.TmpfsPeak < size*95/100 {
			t.Errorf("tmpfs peak %d, want about %d", exit.Usage.TmpfsPeak, size)
		}

		// 0: no tmpfs, no KRAN_TMPFS.
		p = te.startCtr(ref, sh(`echo "env=[${KRAN_TMPFS-unset}]"; test -e /kran/tmp || echo absent`), ask(0))
		waitExit(t, p, 120*time.Second)
		if out, _ := output(t, p); !strings.Contains(out, "env=[unset]") || !strings.Contains(out, "absent") {
			t.Errorf("size 0: %q", out)
		}
	})

	// The job's Docker socket is kran's proxy (the real-runner test runs
	// docker in a job); the job holds the cache lock through a process
	// outside its own tree and has no stray descriptor for it.
	t.Run("docker-proxy-and-cache-lock", func(t *testing.T) {
		p := te.startCtr(ref, sh(`readlink /var/run/docker.sock; test -S "$(readlink /var/run/docker.sock)" && echo proxy-up
ls /proc/self/fd | tr '\n' ' '; echo
flock -n -x /kran/cache/.kran-lock true 2>/dev/null && echo unlocked || echo locked
env | grep -c '^KRAN_INIT_' || true
echo "tmp=$(stat -c %a /tmp) tmpdir=$TMPDIR"; d=$(mktemp -d) && echo x > "$d/f" && echo tmp-writable`))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		if exit.Code != 0 {
			t.Fatalf("exit %+v\n%s\n%s", exit, out, errOut)
		}
		for _, want := range []string{"/run/kran/docker/docker.sock\n", "proxy-up\n", "\nlocked\n", "\n0\n", "tmp=1777 tmpdir=/tmp\n", "tmp-writable\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in:\n%s\n%s", want, out, errOut)
			}
		}
		if strings.Contains(out, " 9 ") {
			t.Errorf("the job inherited the lock's descriptor: %s", out)
		}
		if errOut != "" {
			t.Errorf("stderr %q", errOut)
		}
		// The job's /tmp volume went with its container.
		if v := tmpVolumes(t, te); v != "" {
			t.Errorf("job /tmp volumes left: %s", v)
		}
	})

	// A /tmp volume whose container was removed without it: the reaper
	// removes it, and nothing else.
	// After upgrades the reaper keeps the runner image of the other
	// version this node used most recently (the way back) and removes
	// older ones once nothing works on them: their
	// sync helper and stopped containers are removed first.
	t.Run("old-runner-image", func(t *testing.T) {
		dk, _ := te.m.docker()
		ctx := context.Background()
		if err := te.m.ensureContainerReady(ctx, nil); err != nil {
			t.Fatal(err)
		}
		olds := []string{te.m.ns + "-runner:0.0.1-old", te.m.ns + "-runner:0.0.2-old", te.m.ns + "-runner:0.0.3-old"}
		for i, old := range olds { // built in this order: the first is the oldest
			if _, err := dk.run(ctx, []byte(fmt.Sprintf("FROM %s\nLABEL kran.test.old=%d\n", te.m.imageTag(), i+1)), "build", "--quiet", "--tag", old, "--label", "kran.ns="+te.m.ns, "-"); err != nil {
				t.Fatal(err)
			}
			defer dk.run(ctx, nil, "image", "rm", "--force", old)
			// As a version that ran here would have left it in the record.
			te.m.setImageUse(old, time.Now().Add(time.Duration(i-10)*time.Hour), nil)
		}
		old := olds[0]
		syncName := te.m.ns + "-oldsync-" + newJobID()
		if _, err := dk.run(ctx, nil, "run", "--detach", "--name", syncName, "--label", "kran.ns="+te.m.ns, "--label", "kran.role=sync", old, "sleep", "300"); err != nil {
			t.Fatal(err)
		}
		stopped := te.m.ns + "-oldstopped-" + newJobID()
		if _, err := dk.run(ctx, nil, "create", "--name", stopped, "--label", "kran.ns="+te.m.ns, old, "true"); err != nil {
			t.Fatal(err)
		}
		te.m.img.mu.Lock()
		te.m.img.lastPruned = time.Time{}
		te.m.img.mu.Unlock()
		if err := te.m.pruneImages(ctx); err != nil {
			t.Fatal(err)
		}
		for _, gone := range olds[:2] {
			if _, err := dk.run(ctx, nil, "image", "inspect", gone); err == nil {
				t.Errorf("%s, older than the one before the current, was kept:\n%s", gone, te.log.String())
			}
		}
		assertNoContainer(t, te, syncName)
		assertNoContainer(t, te, stopped)
		for _, kept := range []string{te.m.imageTag(), olds[2]} {
			if _, err := dk.run(ctx, nil, "image", "inspect", kept); err != nil {
				t.Errorf("%s removed: %v\n%s", kept, err, te.log.String())
			}
		}
	})

	// Under disk pressure idle slots go, least recently used first; the
	// slot in use stays. (A huge reserve stands in for a full disk.)
	t.Run("disk-pressure-slots", func(t *testing.T) {
		ctx := context.Background()
		const repo2 = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
		idle, err := te.m.AcquireSlot(ctx, repo2, "wt", proto.RuntimeContainer)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(idle, repo2, map[string]string{"big": "data"})
		te.m.ReleaseSlot(idle)
		te.m.opts.DiskReserve = 1 << 62
		if volume {
			te.m.reclaimVolumeSlots(ctx, true)
		} else {
			te.m.reclaimHostSlots(ctx)
		}
		te.m.opts.DiskReserve = 1
		if !strings.Contains(te.log.String(), "removing idle slot "+short(repo2)) {
			t.Fatalf("idle slot not removed:\n%s", te.log.String())
		}
		if strings.Contains(te.log.String(), "removing idle slot "+short(testRepo)) {
			t.Fatal("the slot in use was removed")
		}
		p := te.startCtr(ref, sh(`cat f.txt`))
		if exit := waitExit(t, p, 60*time.Second); exit.Code != 0 {
			t.Fatalf("busy slot broken: %+v", exit)
		}
		if volume {
			dk, _ := te.m.docker()
			if _, err := dk.run(ctx, nil, "exec", te.m.syncName(), "test", "-e", ctrSlots+"/"+idle.Path); err == nil {
				t.Error("idle slot still in the volume")
			}
		} else if _, err := os.Stat(idle.Path); err == nil {
			t.Error("idle slot still on disk")
		}
	})

	t.Run("tmp-volume-reaper", func(t *testing.T) {
		dk, _ := te.m.docker()
		ctx := context.Background()
		left, err := dk.run(ctx, nil, "volume", "create", "--label", "kran.ns="+te.m.ns, "--label", "kran.tmp=1")
		if err != nil {
			t.Fatal(err)
		}
		other, err := dk.run(ctx, nil, "volume", "create", "--label", "kran.ns="+te.m.ns)
		if err != nil {
			t.Fatal(err)
		}
		defer dk.run(ctx, nil, "volume", "rm", "--force", strings.TrimSpace(string(other)))
		te.m.reapTmpVolumes(ctx)
		if v := tmpVolumes(t, te); v != "" {
			t.Errorf("left-over /tmp volume %s not removed (%s)", strings.TrimSpace(string(left)), v)
		}
		if _, err := dk.run(ctx, nil, "volume", "inspect", strings.TrimSpace(string(other))); err != nil {
			t.Errorf("another volume of the namespace was removed: %v", err)
		}
	})

	// The cache trim deletes old entries over budget, keeps fresh ones,
	// and never runs while a job holds the caches.
	t.Run("cache-trim", func(t *testing.T) {
		p := te.startCtr(ref, sh(`set -e
mkdir -p /kran/cache/npm/_cacache /kran/cache/go-build/aa
head -c 3000000 /dev/zero > /kran/cache/npm/_cacache/old
touch -d '2026-01-01 00:00' /kran/cache/npm/_cacache/old
head -c 1000 /dev/zero > /kran/cache/go-build/aa/fresh
echo planted; sleep 300`))
		waitFor(t, p, "planted", 120*time.Second)
		dk, _ := te.m.docker()
		te.m.opts.CacheBudget = 1 << 20
		rep, err := te.m.runCacheTrim(context.Background(), dk)
		if err != nil || rep.Skipped == "" {
			t.Fatalf("trim while a job runs: %+v %v", rep, err)
		}
		p.Signal("KILL")
		waitExit(t, p, 60*time.Second)
		rep, err = te.m.runCacheTrim(context.Background(), dk)
		if err != nil || rep.Skipped != "" || rep.Removed < 1 || rep.Reclaimed < 3000000 || rep.Total == 0 {
			t.Fatalf("trim: %+v %v", rep, err)
		}
		p = te.startCtr(ref, sh(`test -e /kran/cache/npm/_cacache && echo old-kept; test -e /kran/cache/go-build/aa/fresh && echo fresh-kept`))
		waitExit(t, p, 60*time.Second)
		if out, _ := output(t, p); strings.Contains(out, "old-kept") || !strings.Contains(out, "fresh-kept") {
			t.Errorf("after trim: %q", out)
		}
		// The reaper's way: in the background, reported in the runtime.
		te.m.opts.CacheBudget = 0
		te.m.tun.cacheTrimEvery = time.Hour
		defer func() { te.m.tun.cacheTrimEvery = 0 }()
		te.m.maybeTrimCaches(context.Background())
		te.m.ct.mu.Lock()
		done := te.m.ct.done
		te.m.ct.mu.Unlock()
		if done == nil {
			t.Fatal("no trim started")
		}
		<-done
		var cs *proto.CacheStatus
		for _, rt := range te.m.Runtimes(context.Background()) {
			if rt.Kind == proto.RuntimeContainer {
				cs = rt.Caches
			}
		}
		if cs == nil || cs.DiskTotal == 0 || cs.Budget == 0 || cs.Used == 0 {
			t.Errorf("runtime caches %+v", cs)
		}
	})

	t.Run("signal-stdin-tty", func(t *testing.T) {
		p := te.startCtr(ref, sh("kill -TERM $$"))
		if exit := waitExit(t, p, 60*time.Second); exit.Code != 143 || exit.Signal != "TERM" {
			t.Errorf("signal exit %+v", exit)
		}
		p = te.startCtr(ref, []string{"cat"}, withStdin())
		w := p.Stdin()
		w.Write([]byte("piped through docker"))
		w.Close()
		waitExit(t, p, 60*time.Second)
		if out, _ := output(t, p); out != "piped through docker" {
			t.Errorf("stdin %q", out)
		}
		p = te.startCtr(ref, sh("test -t 1 && echo is-a-tty; stty size"), withTTY(30, 100))
		waitExit(t, p, 60*time.Second)
		if out, _ := output(t, p); !strings.Contains(out, "is-a-tty") || !strings.Contains(out, "30 100") {
			t.Errorf("tty %q", out)
		}
		// With --init the container starts and tini reports the failed exec
		// like a shell would.
		p = te.startCtr(ref, []string{"definitely-not-a-command"})
		if exit := waitExit(t, p, 60*time.Second); exit.Code != 127 {
			t.Errorf("not found: %+v", exit)
		}
	})

	// The killed process is the container's own: the container and its
	// cgroup go at once, and on a loaded machine the counters may not be
	// read in time. Then the end keeps its old wording and is never started
	// again (review C1): what must hold either way.
	t.Run("oom", func(t *testing.T) {
		p := te.startCtr(ref, sh("tail /dev/zero"), withAlloc(1<<30))
		exit := waitExit(t, p, 120*time.Second)
		if exit.Code != 137 || exit.Evicted || exit.RuntimeOOM ||
			!strings.Contains(exit.Reason, "memory cap") && !strings.Contains(exit.Reason, "ran out of memory and took this job") {
			t.Fatalf("oom exit %+v", exit)
		}
	})

	// A jump to the cap faster than the samples (review C1): its own cap,
	// read from the container cgroup's memory.events on a Linux host (the
	// shell lives on, so the counters are read before the container goes),
	// not "the machine ran out" from a low sampled peak; not restarted.
	t.Run("oom-jump", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("a container's cgroup is readable only on a Linux host")
		}
		p := te.startCtr(ref, sh("head -c 400m /dev/zero | tail > /dev/null; sleep 10"), withAlloc(1<<30))
		exit := waitExit(t, p, 120*time.Second)
		if !strings.Contains(exit.Reason, "memory cap") || exit.Evicted || exit.RuntimeOOM {
			t.Fatalf("a jump to its own cap: %+v", exit)
		}
	})

	t.Run("setup", func(t *testing.T) {
		setup := "echo prepared > setup-out; echo setup-ran"
		p := te.startCtr(ref, sh("cat ../setup-out"), withSetup(setup, "lock"))
		exit := waitExit(t, p, 60*time.Second)
		out, _ := output(t, p)
		if exit.Code != 0 || !strings.Contains(out, "setup-ran") || !strings.Contains(out, "prepared") {
			t.Fatalf("setup: %+v %q", exit, out)
		}
		p = te.startCtr(ref, sh("echo second"), withSetup(setup, "lock"))
		waitExit(t, p, 60*time.Second)
		if out, _ := output(t, p); strings.Contains(out, "setup-ran") {
			t.Fatalf("setup reran with unchanged key: %q", out)
		}
	})

	t.Run("lease-and-job-containers", func(t *testing.T) {
		p := te.startCtr(ref, sh("echo started; sleep 300"), noHeartbeat())
		waitFor(t, p, "started", 60*time.Second)
		// A container the job started itself (as testcontainers would).
		dk, _ := te.m.docker()
		extra := "kran-test-extra-" + p.JobID()
		if _, err := dk.run(context.Background(), nil, "run", "--detach", "--name", extra, "--label", "kran.job="+p.JobID(),
			"--label", "kran.ns=kran-test", te.m.imageTag(), "sleep", "300"); err != nil {
			t.Fatal(err)
		}
		exit := waitExit(t, p, 60*time.Second) // no heartbeats: lease expires
		if exit.State != proto.JobLost {
			t.Fatalf("exit %+v", exit)
		}
		assertNoContainer(t, te, "kran-test-job-"+p.JobID())
		assertNoContainer(t, te, extra)
	})

	t.Run("reaper", func(t *testing.T) {
		p := te.startCtr(ref, sh("true"))
		waitExit(t, p, 60*time.Second)
		dk, _ := te.m.docker()
		orphan := "kran-test-orphan-" + p.JobID()
		if _, err := dk.run(context.Background(), nil, "run", "--detach", "--name", orphan, "--label", "kran.job="+p.JobID(),
			te.m.imageTag(), "sleep", "300"); err != nil {
			t.Fatal(err)
		}
		if err := te.m.Reap(context.Background()); err != nil {
			t.Fatal(err)
		}
		assertNoContainer(t, te, orphan)
	})
}

// tmpVolumes lists job /tmp volumes of te's namespace.
func tmpVolumes(t *testing.T, te *testEnv) string {
	t.Helper()
	dk, _ := te.m.docker()
	out, err := dk.run(context.Background(), nil, "volume", "ls", "--quiet", "--filter", "label=kran.ns="+te.m.ns, "--filter", "label=kran.tmp=1")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func assertNoContainer(t *testing.T, te *testEnv, name string) {
	t.Helper()
	dk, _ := te.m.docker()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := dk.run(context.Background(), nil, "inspect", name); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("container %s still exists", name)
}

// A fake `go` baked into the test runner image: its offline calls pass while
// /kran/cache/gomod/ok exists, an online call creates it and is logged.
const fakeGoDockerfile = testRunnerDockerfile + `RUN printf '%s\n' '#!/bin/sh' \
 'c=/kran/cache/gomod' \
 '[ "$1" = env ] && { echo "$c"; exit 0; }' \
 '[ "$1" = version ] && exit 0' \
 'if [ "$GOPROXY" = off ]; then [ -e "$c/ok" ] && exit 0; echo "go: module lookup disabled by GOPROXY=off" >&2; exit 1; fi' \
 'mkdir -p "$c" && echo "fill $1 $2 proxy=$GOPROXY" >> "$c/log" && : > "$c/ok"' > /usr/local/bin/go && chmod +x /usr/local/bin/go
`

// TestContainerGoPreflight runs the Go module preflight through a real
// container job: the wrapper keeps the command's exit code, the check runs
// inside the job's own container (busybox tools here), fills a cache that
// was emptied between two jobs, and stays silent on a warm one.
func TestContainerGoPreflight(t *testing.T) {
	te := newContainerEnv(t, runtime.GOOS != "linux", func(_ *Options, tun *tunables) { tun.runnerDockerfile = fakeGoDockerfile })
	files := map[string]string{"sub/f.txt": "x\n", "mod/go.sum": "x\n", "mod/go.mod": "module m\n"}
	ref, err := te.m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, files)
	job := func(script string) (proto.Exit, string) {
		// `go` in the command makes it a Go job; the work follows it.
		p := te.startCtr(ref, sh("go version; "+script), withEnv("GOPROXY", "off"))
		exit := waitExit(t, p, 120*time.Second)
		out, errOut := output(t, p)
		return exit, out + errOut
	}
	exit, out := job(`echo "args-ok"; exit 5`)
	if exit.Code != 5 || !strings.Contains(out, "args-ok") || !strings.Contains(out, "filled the cache for 1 module") {
		t.Fatalf("first job (exit %+v): %s", exit, out)
	}
	// Warm: silent.
	if exit, out = job(`cat /kran/cache/gomod/log`); exit.Code != 0 || strings.Contains(out, "kran: go module preflight") || strings.Count(out, "fill mod download") != 1 {
		t.Fatalf("warm job (exit %+v): %s", exit, out)
	}
	// A trim empties the cache: the next job fills it again, with the node's
	// default proxy (the job's own is off).
	if exit, out = job(`rm -f /kran/cache/gomod/ok /kran/cache/gomod/log`); exit.Code != 0 {
		t.Fatalf("trim job: %+v %s", exit, out)
	}
	if exit, out = job(`cat /kran/cache/gomod/log`); exit.Code != 0 || !strings.Contains(out, "filled the cache for 1 module") || !strings.Contains(out, "fill mod download proxy=\n") {
		t.Fatalf("job after the trim (exit %+v): %s", exit, out)
	}
}
