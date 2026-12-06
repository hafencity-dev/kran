package execenv

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// jobArgsCases are the container jobs whose `docker run` arguments are
// pinned in testdata/jobargs.golden.json: every flag combination that
// changes common()'s output without a class of its own.
func jobArgsCases() map[string]proto.JobSpec {
	base := func(id string) proto.JobSpec {
		return proto.JobSpec{ID: id, Argv: []string{"/bin/sh", "-c", "true"},
			Workspace: proto.Workspace{RepoID: ownerRepo, Root: "/origin/" + ownerRepo},
			Cwd:       "/origin/" + ownerRepo,
			Env:       map[string]string{"FOO": "bar", "LANG": "C.UTF-8"},
			OriginEnv: &proto.OriginEnv{Home: "/home/alice", User: "alice", TZ: "Europe/Berlin"}}
	}
	plain := base("0argsplain1")
	nodock := base("0argsnodock")
	nodock.Req.NoDocker = true
	mem := base("0argsmem001")
	mem.Req.Mem, mem.Req.CPUs = 4<<30, 2
	loop := base("0argsloop01")
	loop.Req.Needs = []string{proto.NeedLoopbackRefusal}
	tty := base("0argstty001")
	tty.TTY = &proto.TTY{Rows: 24, Cols: 80}
	return map[string]proto.JobSpec{"plain": plain, "no-docker": nodock, "mem": mem, "loopback-refusal": loop, "tty": tty}
}

// jobDockerArgs builds the job's `docker run` arguments with a docker CLI
// stand-in that answers every question the build asks and starts nothing.
func jobDockerArgs(t *testing.T, spec proto.JobSpec, fsyncOff bool) []string {
	t.Helper()
	out, err := jobDockerArgsWith(t, spec, func(o *Options) { o.FsyncOff = fsyncOff })
	if err != nil {
		t.Fatalf("containerSpec: %v", err)
	}
	return out
}

// jobDockerArgsWith is jobDockerArgs with the node's options set by opt,
// and containerSpec's error returned.
func jobDockerArgsWith(t *testing.T, spec proto.JobSpec, opt func(o *Options)) ([]string, error) {
	t.Helper()
	te := newTestEnv(t, func(o *Options, tun *tunables) { opt(o) })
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
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	dk.accessKey, dk.accessAt = m.accessKeyFor(dk), m.now()
	m.img.mu.Lock()
	m.img.ready = true
	m.img.mu.Unlock()
	sp := superSpec{JobID: spec.ID, Runtime: proto.RuntimeContainer, MemMax: 8 << 30, CPUs: 2}
	req := &StartRequest{Spec: spec, Slot: ref, Runtime: proto.RuntimeContainer, Origin: "origin"}
	if err := m.containerSpec(context.Background(), &sp, req, s); err != nil {
		return nil, err
	}
	out := append([]string(nil), sp.Docker.RunArgs...)
	// The test's own paths and ids differ between runs: stand-ins.
	for i, a := range out {
		a = strings.ReplaceAll(a, m.pool.hostPath(s), "<slot>")
		a = strings.ReplaceAll(a, te.dir, "<state>")
		switch {
		case a == "KRAN_INIT_UID="+strconv.Itoa(os.Getuid()):
			a = "KRAN_INIT_UID=<uid>"
		case a == "KRAN_INIT_GID="+strconv.Itoa(os.Getgid()):
			a = "KRAN_INIT_GID=<gid>"
		case a == "KRAN_INIT_GROUP="+nodeGroupName():
			a = "KRAN_INIT_GROUP=<group>"
		}
		out[i] = a
	}
	return out, nil
}

// TestNormalJobDockerArgsGolden: every container job that does not ask for
// a class of its own gets the same `docker run` as the build before the
// rootless-engine class (2cc2de8), byte for byte.
func TestNormalJobDockerArgsGolden(t *testing.T) {
	got := map[string][]string{}
	for name, spec := range jobArgsCases() {
		got[name] = jobDockerArgs(t, spec, false)
		got[name+"+fsync-off"] = jobDockerArgs(t, spec, true)
	}
	golden := filepath.Join("testdata", "jobargs.golden.json")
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
	b, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	var want map[string][]string
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	for name, w := range want {
		g := got[name]
		if strings.Join(g, "\x00") != strings.Join(w, "\x00") {
			t.Errorf("%s: docker run args changed\n got: %q\nwant: %q", name, g, w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d cases, golden has %d", len(got), len(want))
	}
}
