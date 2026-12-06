package execenv

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// jobArgsCase is one container job whose `docker run` (and its setup
// step's, the docker CLI's environment and the job's argv) is pinned in
// testdata/jobargs.golden.json: every branch of containerSpec a job
// without a class of its own takes (the cases of the review of da68837:
// plain, no Docker socket, stdin, its own tmpfs, a setup step with and
// without the socket, toolchains, a fresh home with and without the
// socket, a rootless Docker host, loopback-refusal with stdin), each with
// fsync on and off.
type jobArgsCase struct {
	spec     proto.JobSpec
	fresh    bool // the node gives it a home of its own (fresh_home_for)
	rootless bool // the node's Docker is rootless
}

func jobArgsCases() map[string]jobArgsCase {
	base := func(id string) proto.JobSpec {
		return proto.JobSpec{ID: id, Argv: []string{"/bin/sh", "-c", "true"},
			Workspace: proto.Workspace{RepoID: ownerRepo, Root: "/origin/" + ownerRepo},
			Cwd:       "/origin/" + ownerRepo,
			Env:       map[string]string{"FOO": "bar", "LANG": "C.UTF-8", "DOCKER_X": "y"},
			OriginEnv: &proto.OriginEnv{Home: "/home/alice", User: "alice", TZ: "Europe/Berlin"}}
	}
	out := map[string]jobArgsCase{}
	out["plain"] = jobArgsCase{spec: base("0zzplain001")}
	nd := base("0zznodock01")
	nd.Req.NoDocker = true
	out["nodock"] = jobArgsCase{spec: nd}
	st := base("0zzstdin001")
	st.Stdin = true
	out["stdin"] = jobArgsCase{spec: st}
	tf := base("0zztmpfs001")
	sz := int64(1 << 30)
	tf.Req.Tmpfs = &sz
	out["tmpfs"] = jobArgsCase{spec: tf}
	su := base("0zzsetup001")
	su.Setup = &proto.SetupSpec{Run: "echo setup", Key: []string{"f"}, Always: true}
	out["setup"] = jobArgsCase{spec: su}
	sund := base("0zzsetupnd1")
	sund.Setup = &proto.SetupSpec{Run: "echo setup", Key: []string{"f"}, Always: true}
	sund.Req.NoDocker = true
	out["setup-nodock"] = jobArgsCase{spec: sund}
	tc := base("0zztools001")
	tc.OriginEnv.Toolchains = map[string]string{"go": "1.25.3", "node": "24.8.0"}
	tc.Req.Toolchains = map[string]string{"go": "1.25.3"}
	out["tools"] = jobArgsCase{spec: tc}
	fh := base("0zzfresh001")
	fh.Labels = map[string]string{"freshlbl": "1"}
	out["fresh"] = jobArgsCase{spec: fh, fresh: true}
	fhnd := base("0zzfreshnd1")
	fhnd.Labels = map[string]string{"freshlbl": "1"}
	fhnd.Req.NoDocker = true
	out["fresh-nodock"] = jobArgsCase{spec: fhnd, fresh: true}
	out["rootless-docker"] = jobArgsCase{spec: base("0zzrless001"), rootless: true}
	lp := base("0zzloop0001")
	lp.Req.Needs = []string{proto.NeedLoopbackRefusal}
	lp.Stdin = true
	out["loop-stdin"] = jobArgsCase{spec: lp}
	return out
}

// jobSpecWith builds the container job's superSpec with a docker CLI
// stand-in that answers every question the build asks and starts nothing,
// on a node whose options opt sets; also containerSpec's error. norm
// replaces the test's own paths and ids in an argument by stand-ins.
func jobSpecWith(t *testing.T, spec proto.JobSpec, c jobArgsCase, opt func(o *Options)) (sp superSpec, norm func([]string) []string, err error) {
	t.Helper()
	te := newTestEnv(t, func(o *Options, tun *tunables) {
		if c.fresh {
			o.FreshHomeFor = []string{"freshlbl"}
		}
		opt(o)
	})
	m := te.m
	ref := te.slot(ownerRepo, map[string]string{"f": "x"}, proto.RuntimeContainer)
	s, err := m.pool.lookup(ref)
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "docker")
	script := "#!/bin/sh\ncase \"$*\" in\n*inspect*) echo /var/lib/docker/volumes/x/_data ;;\nesac\nexit 0\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, ready: true, sockGID: 998,
		syncBin: "/kran", syncAt: time.Now(),
		volDirs: map[string]string{m.volume("cache"): "/var/lib/docker/volumes/c/_data", m.volume("tools"): "/var/lib/docker/volumes/t/_data", m.volume("slots"): "/var/lib/docker/volumes/s/_data"},
		ver:     dockerVersion{APIVersion: "1.47"}}
	if c.rootless {
		dk.info.SecurityOptions = []string{"name=rootless"}
	}
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	dk.accessKey, dk.accessAt = m.accessKeyFor(dk), m.now()
	m.img.mu.Lock()
	m.img.ready = true
	m.img.mu.Unlock()
	sp = superSpec{JobID: spec.ID, Runtime: proto.RuntimeContainer, MemMax: 8 << 30, CPUs: 2}
	req := &StartRequest{Spec: spec, Slot: ref, Runtime: proto.RuntimeContainer, Origin: "origin"}
	err = m.containerSpec(context.Background(), &sp, req, s)
	norm = func(in []string) []string {
		out := append([]string(nil), in...)
		for i, a := range out {
			a = strings.ReplaceAll(a, m.pool.hostPath(s), "<slot>")
			a = strings.ReplaceAll(a, te.dir, "<state>")
			a = strings.ReplaceAll(a, "KRAN_INIT_UID="+strconv.Itoa(os.Getuid()), "KRAN_INIT_UID=<uid>")
			a = strings.ReplaceAll(a, "KRAN_INIT_GID="+strconv.Itoa(os.Getgid()), "KRAN_INIT_GID=<gid>")
			a = strings.ReplaceAll(a, "KRAN_INIT_GROUP="+nodeGroupName(), "KRAN_INIT_GROUP=<group>")
			out[i] = a
		}
		return out
	}
	return sp, norm, err
}

// jobDockerArgsWith is the normalized `docker run` of the job, its setup
// step's, the docker CLI's environment and the job's argv.
func jobDockerArgsWith(t *testing.T, spec proto.JobSpec, c jobArgsCase, opt func(o *Options)) (map[string][]string, error) {
	t.Helper()
	sp, norm, err := jobSpecWith(t, spec, c, opt)
	if err != nil {
		return nil, err
	}
	return map[string][]string{"run": norm(sp.Docker.RunArgs), "setup": norm(sp.Docker.SetupArgs),
		"cliEnv": norm(sp.Docker.Env), "argv": norm(sp.Argv)}, nil
}

// TestNormalJobDockerArgsGolden: every container job that does not ask for
// a class of its own gets the same `docker run`, setup step, docker CLI
// environment and argv as the build before the rootless-engine class
// (2cc2de8), byte for byte. The golden file was written by this test in
// that build (KRAN_WRITE_JOBARGS_GOLDEN).
func TestNormalJobDockerArgsGolden(t *testing.T) {
	got := map[string]map[string][]string{}
	for name, c := range jobArgsCases() {
		for _, fsyncOff := range []bool{false, true} {
			k := name
			if fsyncOff {
				k += "+fsync-off"
			}
			a, err := jobDockerArgsWith(t, c.spec, c, func(o *Options) { o.FsyncOff = fsyncOff })
			if err != nil {
				t.Fatalf("%s: %v", k, err)
			}
			got[k] = a
		}
	}
	if p := os.Getenv("KRAN_WRITE_JOBARGS_GOLDEN"); p != "" {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", " ")
		if err := enc.Encode(got); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	b, err := os.ReadFile(filepath.Join("testdata", "jobargs.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]map[string][]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for part, w := range want[name] {
			if g := got[name][part]; strings.Join(g, "\x00") != strings.Join(w, "\x00") {
				t.Errorf("%s %s changed\n got: %q\nwant: %q", name, part, g, w)
			}
		}
		if len(got[name]) != len(want[name]) {
			t.Errorf("%s: %d parts, golden has %d", name, len(got[name]), len(want[name]))
		}
	}
	if len(got) != len(want) || len(want) != 22 {
		t.Errorf("%d cases, golden has %d, want 22", len(got), len(want))
	}
}
