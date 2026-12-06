package execenv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func rootlessSpec(id string, needs ...string) proto.JobSpec {
	spec := jobArgsCases()["plain"]
	spec.ID = id
	spec.Req.Needs = needs
	return spec
}

func optIn(fsyncOff bool) func(o *Options) {
	return func(o *Options) { o.RootlessEngine, o.FsyncOff = true, fsyncOff }
}

// The class's `docker run` differs from a --no-docker job's of the same
// spec in exactly these places, and nowhere else (SPEC §6.15): its seccomp
// profile, systempaths=unconfined and /dev/net/tun instead of
// no-new-privileges, the class's image and kran-init's subordinate ids.
// The capabilities stay SETUID, SETGID and KILL; nothing privileged.
func TestRootlessEngineJobDockerArgs(t *testing.T) {
	class, err := jobDockerArgsWith(t, rootlessSpec("0argsrootl1", proto.NeedRootlessEngine), optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	nodock := rootlessSpec("0argsrootl1")
	nodock.Req.NoDocker = true
	plain, err := jobDockerArgsWith(t, nodock, optIn(false))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(class, " ")
	for _, bad := range []string{"no-new-privileges", "--privileged", "SYS_ADMIN", "seccomp=unconfined", "apparmor=unconfined",
		"docker-host.sock", "KRAN_INIT_DOCKER_MAP", "--cap-add CHOWN", "--cap-add ALL", "--userns", "--pid host", "--ipc host"} {
		if strings.Contains(joined, bad) {
			t.Errorf("the class's args contain %q:\n%s", bad, joined)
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
	if strings.Join(back, "\x00") != strings.Join(plain, "\x00") {
		t.Fatalf("the class differs from a --no-docker job beyond its options\nclass: %q\nplain: %q", class, plain)
	}
}

// Where fsync is off on the node the class keeps it on: its filter sets
// no_new_privs on the job's process, which would stop newuidmap. The job
// says so at its start.
func TestRootlessEngineJobKeepsFsyncOn(t *testing.T) {
	class, err := jobDockerArgsWith(t, rootlessSpec("0argsrootl2", proto.NeedRootlessEngine), optIn(true))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(class, " ")
	if strings.Contains(joined, "KRAN_INIT_NOFSYNC=") || !strings.Contains(joined, "KRAN_INIT_NOFSYNC_OFF_REASON=a --needs rootless-engine job keeps it on") {
		t.Fatalf("fsync is not kept on for the class:\n%s", joined)
	}
}

// A node whose owner did not opt in refuses a job of the class, whatever
// its origin placed: no class image is built and nothing starts.
func TestRootlessEngineJobRefusedWithoutOptIn(t *testing.T) {
	_, err := jobDockerArgsWith(t, rootlessSpec("0argsrootl3", proto.NeedRootlessEngine), func(o *Options) {})
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "accept.rootless_engine is off") {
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
	if err := m.ensureRootlessImage(t.Context(), &dockerEnv{cli: "/nonexistent"}); err == nil || !strings.Contains(err.Error(), "accept.rootless_engine is off") {
		t.Fatalf("built without the opt-in: %v", err)
	}
	if !strings.Contains(rootlessDockerfile, "FROM ${BASE}") || !strings.Contains(rootlessDockerfile, "setcap cap_setuid=ep /usr/bin/newuidmap") {
		t.Fatal("the class's Dockerfile lost its base or its file capabilities")
	}
	if _, err := os.Stat(m.l.state); err != nil {
		t.Fatal(err)
	}
}

// The probe's container is the class's: the same capabilities, profile,
// devices and image as a job of the class, kran-init with the class's
// subordinate ids, and nothing a job of the class does not get.
func TestRootlessProbeUsesTheClassOptions(t *testing.T) {
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.RootlessEngine = true })
	args := strings.Join(te.m.rootlessProbeArgs("/state/p.json", time.Unix(1, 0)), " ")
	for _, want := range []string{
		"--cap-drop ALL --cap-add SETUID --cap-add SETGID --cap-add KILL --security-opt seccomp=/state/p.json --security-opt systempaths=unconfined --device /dev/net/tun",
		"--entrypoint /usr/local/lib/kran/init", "-e KRAN_INIT_ROOTLESS=100000", "--memory 512m --cpus 1", "kran-test-rootless:dev /bin/sh -c",
	} {
		if !strings.Contains(args, want) {
			t.Errorf("probe args lack %q:\n%s", want, args)
		}
	}
	for _, bad := range []string{"no-new-privileges", "--privileged", "SYS_ADMIN", "seccomp=unconfined", "apparmor=", "docker.sock"} {
		if strings.Contains(args, bad) {
			t.Errorf("probe args contain %q", bad)
		}
	}
	if rootlessSubIDs(1000) != 100000 || rootlessSubIDs(100500) != 200000 {
		t.Fatal("the subordinate ids overlap the user's own")
	}
}
