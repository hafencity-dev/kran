package execenv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func rootlessSpec(id string, needs ...string) proto.JobSpec {
	spec := jobArgsCases()["setup"].spec
	spec.ID = id
	spec.Req.Needs = needs
	return spec
}

func optIn(fsyncOff bool) func(o *Options) {
	return func(o *Options) { o.RootlessEngine, o.FsyncOff = true, fsyncOff }
}

func classArgs(t *testing.T, spec proto.JobSpec, opt func(o *Options)) (map[string][]string, error) {
	t.Helper()
	return jobDockerArgsWith(t, spec, jobArgsCase{spec: spec}, opt)
}

// The class's `docker run` (and its setup step's) differs from a
// --no-docker job's of the same spec in exactly these places, and nowhere
// else (SPEC §6.15): no Docker init, its seccomp profile,
// systempaths=unconfined and /dev/net/tun instead of no-new-privileges,
// the class's image and kran-init's subordinate ids. The capabilities stay
// SETUID, SETGID and KILL; nothing privileged. What kran execs into its
// container (the tmpfs watch) runs as the job's user; into any other job's
// as before.
func TestRootlessEngineJobDockerArgs(t *testing.T) {
	cls, err := classArgs(t, rootlessSpec("0argsrootl1", proto.NeedRootlessEngine), optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	nodock := rootlessSpec("0argsrootl1")
	nodock.Req.NoDocker = true
	plain, err := classArgs(t, nodock, optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"run", "setup"} {
		class := cls[part]
		if len(class) == 0 {
			t.Fatalf("no %s args", part)
		}
		joined := strings.Join(class, " ")
		for _, bad := range []string{"--init", "no-new-privileges", "--privileged", "SYS_ADMIN", "seccomp=unconfined", "apparmor=unconfined",
			"docker-host.sock", "KRAN_INIT_DOCKER_MAP", "--cap-add CHOWN", "--cap-add ALL", "--userns", "--pid host", "--ipc host"} {
			if strings.Contains(joined, bad) {
				t.Errorf("the class's %s args contain %q:\n%s", part, bad, joined)
			}
		}
		if !strings.Contains(joined, "--cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL --security-opt seccomp=<state>/rootless-seccomp-") {
			t.Errorf("capabilities or profile not in place:\n%s", joined)
		}
		// Normalize the class's args back: what is left must be the plain
		// --no-docker job's, byte for byte.
		var back []string
		for i := 0; i < len(class); i++ {
			a := class[i]
			switch {
			case a == "--network" && i > 0 && class[i-1] != "--init":
				back = append(back, "--init", a)
			case a == "--security-opt" && strings.HasPrefix(class[i+1], "seccomp=<state>/rootless-seccomp-"):
				back = append(back, "--security-opt", "no-new-privileges")
				i++
			case a == "--security-opt" && class[i+1] == "systempaths=unconfined",
				a == "--device" && class[i+1] == "/dev/net/tun",
				a == "-e" && class[i+1] == "KRAN_INIT_ROOTLESS=100000":
				i++
			case a == "kran-test-rootless:dev":
				back = append(back, "kran-test-runner:dev")
			default:
				back = append(back, a)
			}
		}
		if strings.Join(back, "\x00") != strings.Join(plain[part], "\x00") {
			t.Fatalf("the class's %s differs from a --no-docker job beyond its options\nclass: %q\nplain: %q", part, class, plain[part])
		}
	}

	sp, _, err := jobSpecWith(t, rootlessSpec("0argsrootl4", proto.NeedRootlessEngine), jobArgsCase{}, optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"exec", "--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()), "c", ctrRunnerKran, "internal", "tmpfswatch", ctrTmpfs}
	if got := tmpfsExecArgs(sp.Docker, "c"); !slices.Equal(got, want) {
		t.Errorf("the class's tmpfs watch: %q, want %q", got, want)
	}
	sp, _, err = jobSpecWith(t, nodock, jobArgsCase{}, optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	if got := tmpfsExecArgs(sp.Docker, "c"); !slices.Equal(got, []string{"exec", "c", ctrRunnerKran, "internal", "tmpfswatch", ctrTmpfs}) {
		t.Errorf("another job's tmpfs watch changed: %q", got)
	}
}

// Where fsync is off on the node the class keeps it on: its filter sets
// no_new_privs on the job's process, which would stop newuidmap. The job
// says so at its start.
func TestRootlessEngineJobKeepsFsyncOn(t *testing.T) {
	class, err := classArgs(t, rootlessSpec("0argsrootl2", proto.NeedRootlessEngine), optIn(true))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(class["run"], " ")
	if strings.Contains(joined, "KRAN_INIT_NOFSYNC=") || !strings.Contains(joined, "KRAN_INIT_NOFSYNC_OFF_REASON=a --needs rootless-engine job keeps it on") {
		t.Fatalf("fsync is not kept on for the class:\n%s", joined)
	}
}

// A node whose owner did not opt in refuses a job of the class, whatever
// its origin placed: no class image is built and nothing starts.
func TestRootlessEngineJobRefusedWithoutOptIn(t *testing.T) {
	_, err := classArgs(t, rootlessSpec("0argsrootl3", proto.NeedRootlessEngine), func(o *Options) {})
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "its owner has not opted in") {
		t.Fatalf("err %v", err)
	}
}

// The class's profile is Docker's default (pinned by sha256) with the
// namespace and mount calls allowed: every other rule is as Docker has it,
// the default action stays "deny", and nothing is unconfined.
func TestRootlessSeccompProfile(t *testing.T) {
	sum := sha256.Sum256(seccompDefault)
	if got := hex.EncodeToString(sum[:]); got != seccompDefaultSHA256 {
		t.Fatalf("embedded default profile %s, pinned %s", got, seccompDefaultSHA256)
	}
	b, err := rootlessProfile()
	if err != nil {
		t.Fatal(err)
	}
	type rule struct {
		Names    []string        `json:"names"`
		Action   string          `json:"action"`
		Args     json.RawMessage `json:"args,omitempty"`
		Includes json.RawMessage `json:"includes,omitempty"`
		Excludes json.RawMessage `json:"excludes,omitempty"`
		ErrnoRet *int            `json:"errnoRet,omitempty"`
	}
	type prof struct {
		DefaultAction string `json:"defaultAction"`
		Syscalls      []rule `json:"syscalls"`
	}
	var def, cls prof
	if err := json.Unmarshal(seccompDefault, &def); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &cls); err != nil {
		t.Fatal(err)
	}
	if cls.DefaultAction != "SCMP_ACT_ERRNO" || cls.DefaultAction != def.DefaultAction {
		t.Fatalf("default action %q", cls.DefaultAction)
	}
	last := cls.Syscalls[len(cls.Syscalls)-1]
	if last.Action != "SCMP_ACT_ALLOW" || len(last.Args) != 0 || len(last.Includes) != 0 || !slices.Equal(last.Names, rootlessSyscalls) {
		t.Fatalf("the class's rule: %+v", last)
	}
	// Every other rule is Docker's, less the class's calls.
	var want []rule
	for _, r := range def.Syscalls {
		r.Names = slices.DeleteFunc(slices.Clone(r.Names), func(n string) bool { return slices.Contains(rootlessSyscalls, n) })
		if len(r.Names) > 0 {
			want = append(want, r)
		}
	}
	// Compared as values: the derived profile's objects have their keys
	// in another order.
	var gotRules, wantRules any
	g, _ := json.Marshal(cls.Syscalls[:len(cls.Syscalls)-1])
	w, _ := json.Marshal(want)
	json.Unmarshal(g, &gotRules)
	json.Unmarshal(w, &wantRules)
	if !reflect.DeepEqual(gotRules, wantRules) {
		t.Fatalf("rules beside the class's changed:\n got %s\nwant %s", g, w)
	}
	// What stays barred: none of these is allowed without a capability the
	// container lacks.
	for _, barred := range []string{"keyctl", "add_key", "request_key", "bpf", "perf_event_open", "kexec_load", "init_module", "ptrace", "reboot", "open_by_handle_at"} {
		for _, r := range cls.Syscalls {
			if slices.Contains(r.Names, barred) && r.Action == "SCMP_ACT_ALLOW" && len(r.Includes) == 0 {
				t.Errorf("%s is allowed without a capability", barred)
			}
		}
	}
	if strings.Contains(string(b), "unconfined") {
		t.Error("the profile names unconfined")
	}
}

// The probe's output reads "ok" only when every check passed, "blocked"
// with the first that failed, "unknown" when a check is missing.
func TestParseRootlessProbe(t *testing.T) {
	at := time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)
	all := func(fail string) string {
		var b strings.Builder
		for _, c := range rootlessChecks {
			if c == fail {
				b.WriteString("kran-rootless " + c + " fail unshare: unshare failed: Operation not permitted\n")
				continue
			}
			b.WriteString("kran-rootless " + c + " ok\n")
		}
		return b.String()
	}
	cases := []struct {
		name, out string
		err       error
		state     string
		why       string
	}{
		{"all ok", "kran: some notice\n" + all(""), nil, proto.RootlessOK, ""},
		{"userns blocked", all("userns"), errors.New("exit status 1"), proto.RootlessBlocked, "userns: unshare: unshare failed: Operation not permitted"},
		{"procfs blocked", all("procfs"), nil, proto.RootlessBlocked, "procfs: unshare: unshare failed: Operation not permitted"},
		{"cut short", "kran-rootless userns ok\nkran-rootless newuidmap ok\n", nil, proto.RootlessUnknown, "the probe said nothing of mapwrite"},
		{"no container", "", errors.New(`docker run: exit status 125: error gathering device information while adding custom device "/dev/net/tun": no such file or directory`),
			proto.RootlessBlocked, `the probe container did not start: docker run: exit status 125: error gathering device information while adding custom device "/dev/net/tun": no such file or directory`},
	}
	for _, c := range cases {
		r := parseRootlessProbe(c.out, c.err, at)
		if r.State != c.state || r.Why != c.why || !r.At.Equal(at) {
			t.Errorf("%s: %+v, want %s %q", c.name, r, c.state, c.why)
		}
	}
}

// The class's image is built from this version's runner image and only
// where the owner opted in; its tag is a repository of its own, which the
// runner image's pruning leaves alone and the class's own pruning cleans.
func TestRootlessImageTagAndPrune(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	if m.rootlessTag() != "kran-test-rootless:dev" {
		t.Fatalf("tag %s", m.rootlessTag())
	}
	list := "kran-test-runner:dev\nkran-test-runner:0.1.11\nkran-test-rootless:dev\nkran-test-rootless:0.1.11\n"
	if got := staleRunnerImages(list, m.ns+"-runner", m.imageTag()); !slices.Equal(got, []string{"kran-test-runner:0.1.11"}) {
		t.Fatalf("runner prune %v", got)
	}
	if got := staleRunnerImages(list, m.ns+"-rootless", m.rootlessTag()); !slices.Equal(got, []string{"kran-test-rootless:0.1.11"}) {
		t.Fatalf("class prune %v", got)
	}
	if err := m.ensureRootlessImage(t.Context(), &dockerEnv{cli: "/nonexistent"}); err == nil || !strings.Contains(err.Error(), "its owner has not opted in") {
		t.Fatalf("built without the opt-in: %v", err)
	}
	if !strings.Contains(rootlessDockerfile, "FROM ${BASE}") || !strings.Contains(rootlessDockerfile, "setcap cap_setuid=ep /usr/bin/newuidmap") {
		t.Fatal("the class's Dockerfile lost its base or its file capabilities")
	}
	// The pruning removes this version's class image too where the owner
	// turned the class off, and only the class's images.
	for _, c := range []struct {
		optIn bool
		want  string
	}{{true, "kran-test-rootless:0.1.11\n"}, {false, "kran-test-rootless:dev\nkran-test-rootless:0.1.11\n"}} {
		dir := t.TempDir()
		cli := filepath.Join(dir, "docker")
		os.WriteFile(cli, []byte("#!/bin/sh\n[ \"$1 $2\" = \"image rm\" ] && echo \"$3\" >> "+dir+"/removed\nexit 0\n"), 0o755)
		m.opts.RootlessEngine = c.optIn
		m.pruneRootlessImages(t.Context(), &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}, list)
		if b, _ := os.ReadFile(filepath.Join(dir, "removed")); string(b) != c.want {
			t.Errorf("opted in %t: removed %q, want %q", c.optIn, b, c.want)
		}
	}
	for _, pin := range []string{"podman=5.4.2+ds1-2+b2", "crun=1.21-1", "passt=0.0~git20250503.587980c-2+deb13u1", "uidmap=1:4.17.4-2+deb13u1", "tini=0.19.0-3+b8"} {
		if !strings.Contains(rootlessDockerfile, pin) {
			t.Errorf("the class's Dockerfile does not pin %s", pin)
		}
	}
}

// A probe container nothing waits for any more (its probe timed out and
// its removal failed, or the daemon ended during it) is removed by the
// reaper, by its label and name; the probe running now and other
// namespaces' are left alone.
func TestReaperRemovesLeftRootlessProbes(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dir := t.TempDir()
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	asked := ""
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Query().Get("filters")
		json.NewEncoder(w).Encode([]containerSummary{
			{Names: []string{"/kran-test-rootless-probe-1"}, Labels: map[string]string{"kran.ns": "kran-test", rootlessProbeLabel: "1"}},
			{Names: []string{"/kran-test-rootless-probe-2"}, Labels: map[string]string{"kran.ns": "kran-test", rootlessProbeLabel: "1"}},
			{Names: []string{"/kran-rootless-probe-3"}, Labels: map[string]string{"kran.ns": "kran", rootlessProbeLabel: "1"}},
		})
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	cli := filepath.Join(dir, "docker")
	os.WriteFile(cli, []byte("#!/bin/sh\necho \"$*\" >> "+dir+"/ran\nexit 0\n"), 0o755)
	rootlessProbing.Store("kran-test-rootless-probe-2")
	defer rootlessProbing.Store("")
	m.rootlessReap(t.Context(), &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, api: newDockerAPI(sock)})
	if b, _ := os.ReadFile(filepath.Join(dir, "ran")); string(b) != "rm --force --volumes kran-test-rootless-probe-1\n" {
		t.Fatalf("ran %q", b)
	}
	if !strings.Contains(asked, rootlessProbeLabel) {
		t.Fatalf("listed by %q", asked)
	}
	if !strings.Contains(strings.Join(m.rootlessProbeArgs("/p", time.Unix(0, 5)), " "), "--name kran-test-rootless-probe-5 --label kran.ns=kran-test --label "+rootlessProbeLabel+"=1") {
		t.Fatal("the probe's container is not labelled and named for the reaper")
	}
}

// The probe's container is the class's: the same capabilities, profile,
// devices and image as a job of the class, kran-init with the class's
// subordinate ids, and nothing a job of the class does not get.
func TestRootlessProbeUsesTheClassOptions(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.RootlessEngine = true })
	all := te.m.rootlessProbeArgs("/state/p.json", time.Unix(1, 0))
	if all[len(all)-1] != rootlessProbeScript {
		t.Fatal("the probe's script is not its last argument")
	}
	args := strings.Join(all[:len(all)-1], " ") // the options, without the script's text
	for _, want := range []string{
		"--cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL --security-opt seccomp=/state/p.json --security-opt systempaths=unconfined --device /dev/net/tun",
		"--entrypoint /usr/local/lib/kran/init", "-e KRAN_INIT_ROOTLESS=100000", "--memory 512m --cpus 1", "kran-test-rootless:dev /bin/sh -c",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("probe args lack %q:\n%s", want, args)
		}
	}
	for _, bad := range []string{"--init", "no-new-privileges", "--privileged", "SYS_ADMIN", "seccomp=unconfined", "apparmor=", "docker.sock"} {
		if strings.Contains(args, bad) {
			t.Errorf("probe args contain %q", bad)
		}
	}
	if rootlessSubIDs(1000) != 100000 || rootlessSubIDs(100500) != 200000 {
		t.Fatal("the subordinate ids overlap the user's own")
	}
}

// A probe whose container does not end in time leaves nothing running: its
// container is removed by its exact name, and the reading is "unknown".
func TestRootlessProbeTimeoutRemovesItsContainer(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.RootlessEngine = true })
	m := te.m
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	os.WriteFile(cli, []byte("#!/bin/sh\necho \"$*\" | cut -c1-80 >> "+dir+"/ran\ncase \"$1\" in run) exec sleep 30 ;; esac\nexit 0\n"), 0o755)
	m.rtMu.Lock()
	m.dk = &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, ready: true}
	m.rtMu.Unlock()
	m.img.mu.Lock()
	m.img.ready = true
	m.img.mu.Unlock()
	old := rootlessProbeTimeout
	rootlessProbeTimeout = 300 * time.Millisecond
	defer func() { rootlessProbeTimeout = old }()
	r := m.ProbeRootlessEngine(t.Context())
	if r.State != proto.RootlessUnknown || !strings.Contains(r.Why, "did not end within") {
		t.Fatalf("reading %+v", r)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "ran"))
	var name string
	for _, l := range strings.Split(string(b), "\n") {
		if f := strings.Fields(l); len(f) > 3 && f[0] == "run" && f[2] == "--name" {
			name = f[3]
		}
	}
	if name == "" || !strings.Contains(string(b), "rm --force --volumes "+name+"\n") {
		t.Fatalf("the probe container %q was not removed:\n%s", name, b)
	}
}

// A failing build of the class's image (a pin the mirror no longer has) is
// not tried again at every probe: it waits 2 minutes after the first
// failure, doubling up to an hour; a success, or another image to build,
// starts over.
func TestRootlessImageBuildBacksOff(t *testing.T) {
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	for i, w := range want {
		if got := rootlessBackoff(i + 1); got != w {
			t.Fatalf("after %d failures %s, want %s", i+1, got, w)
		}
	}
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.RootlessEngine = true })
	m := te.m
	clock := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }
	t.Cleanup(func() {
		rootlessImg.Lock()
		rootlessImg.label, rootlessImg.failures, rootlessImg.until, rootlessImg.last = "", 0, time.Time{}, nil
		rootlessImg.Unlock()
	})
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	os.WriteFile(cli, []byte("#!/bin/sh\ncase \"$1\" in\nbuild) echo b >> "+dir+"/builds; [ -e "+dir+"/ok ] && exit 0; echo \"E: Version '1:4.17.4-2+deb13u1' for 'uidmap' was not found\"; exit 100 ;;\nimage) exit 1 ;;\nesac\nexit 0\n"), 0o755)
	dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, ready: true}
	builds := func() int { b, _ := os.ReadFile(filepath.Join(dir, "builds")); return strings.Count(string(b), "b") }
	try := func(at time.Duration) error {
		clock = time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC).Add(at)
		return m.ensureRootlessImage(t.Context(), dk)
	}
	if err := try(0); err == nil || !strings.Contains(err.Error(), "uidmap") || builds() != 1 {
		t.Fatalf("first: %v, %d builds", err, builds())
	}
	if err := try(time.Minute); err == nil || !strings.Contains(err.Error(), "built again at 08:02:00Z") || !errors.Is(err, ErrRuntimeUnavailable) || builds() != 1 {
		t.Fatalf("within the backoff: %v, %d builds", err, builds())
	}
	if err := try(2 * time.Minute); err == nil || builds() != 2 {
		t.Fatalf("after 2 minutes: %v, %d builds", err, builds())
	}
	if err := try(5 * time.Minute); err == nil || builds() != 2 || !strings.Contains(err.Error(), "08:06:00Z") {
		t.Fatalf("within the second backoff (4 minutes): %v, %d builds", err, builds())
	}
	// Another image to build (a new kran version, a new Dockerfile) is
	// built at once.
	rootlessImg.Lock()
	rootlessImg.label = "an older image's"
	rootlessImg.Unlock()
	if err := try(5 * time.Minute); err == nil || builds() != 3 {
		t.Fatalf("another image: %v, %d builds", err, builds())
	}
	// A success starts over: the next failure waits 2 minutes again.
	os.WriteFile(filepath.Join(dir, "ok"), nil, 0o644)
	if err := try(10 * time.Minute); err != nil || builds() != 4 {
		t.Fatalf("success: %v, %d builds", err, builds())
	}
	os.Remove(filepath.Join(dir, "ok"))
	try(11 * time.Minute)
	if err := try(12 * time.Minute); err == nil || !strings.Contains(err.Error(), "1 in a row; built again at 08:13:00Z") {
		t.Fatalf("after a success: %v", err)
	}
}

// What glibc reads at a program's start, or loads files by, never reaches
// a container job (kran-init's shell starts as root with the container's
// environment); every other variable does. The 22 pinned cases carry none
// of them, so their arguments and environment stay as they were.
func TestContainerJobDropsGlibcStartupVariables(t *testing.T) {
	spec := rootlessSpec("0argsglibc1")
	spec.Env = map[string]string{"FOO": "bar", "GLIBC_TUNABLES": "glibc.malloc.check=3", "LOCPATH": "/tmp/l", "GCONV_PATH": "/tmp/g",
		"NLSPATH": "/tmp/n", "MALLOC_ARENA_MAX": "2", "MALLOC_CHECK_": "3", "LANGUAGE": "de"}
	got, err := classArgs(t, spec, func(o *Options) {})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got["run"], "\n") + "\n" + strings.Join(got["cliEnv"], "\n")
	for _, k := range []string{"GLIBC_TUNABLES", "LOCPATH", "GCONV_PATH", "NLSPATH", "MALLOC_ARENA_MAX", "MALLOC_CHECK_"} {
		if strings.Contains(all, k) {
			t.Errorf("%s reaches the container job", k)
		}
	}
	for _, k := range []string{"-e\nFOO", "-e\nLANGUAGE", "FOO=bar", "LANGUAGE=de"} {
		if !strings.Contains(all, k) {
			t.Errorf("%q is lost", k)
		}
	}
}
