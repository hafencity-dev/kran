package execenv

import (
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"context"
	"fmt"
)

// fakeCtrJob runs a whole supervisor of a container job against a fake
// docker CLI and the fake engine: `run` blocks until a `docker kill`,
// `setup` exits 3. Its job, j, created and attached to measure-1 and only
// started testpg. The supervisor's own dir is named by the job, as
// jobs/<id> is, outside the manager's jobs dir: the in-process run holds
// the job's lock until the test binary exits.
func fakeCtrJob(t *testing.T, j string, spec func(*superSpec)) (*leftEnv, *supervisor, []string) {
	t.Helper()
	e := newLeftEnv(t)
	by := map[string]string{createdByLabel: j}
	e.eng.add(&fakeCtr{id: "fg00000000000001", name: "measure-1", labels: by, running: true})
	e.eng.add(&fakeCtr{id: "det0000000000001", name: "testpg", labels: by, running: true})
	e.eng.mu.Lock()
	e.eng.archive = map[string]map[string]string{"kran-job-" + j: {ctrAttachFile: "attach measure-1\n"}, "kran-setup-" + j: {ctrAttachFile: "attach measure-1\n"}}
	e.eng.mu.Unlock()

	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	cli := filepath.Join(bin, "docker")
	script := `#!/bin/sh
case "$1" in
run) echo $$ > "` + pidFile + `"; exec sleep 300 ;;
setup) exit 3 ;;
kill) [ -f "` + pidFile + `" ] && kill -9 "$(cat "` + pidFile + `")" 2>/dev/null ;;
inspect) echo '{"ExitCode":137,"OOMKilled":false,"Running":false,"Status":"exited"}' ;;
esac
exit 0
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // the fake job by its exact pid, should the test fail
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	t.Cleanup(func() { signal.Reset(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP) }) // run() takes them for its process

	dir := filepath.Join(t.TempDir(), j)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var logged []string
	s := &supervisor{dir: dir, logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }, spec: superSpec{
		JobID: j, Node: "box", LeaseTTL: 500 * time.Millisecond, KillGrace: 200 * time.Millisecond,
		NoHandover: true, SampleEvery: time.Hour,
		Docker: &dockerStep{CLI: cli, Name: "kran-job-" + j, RunArgs: []string{"run"}, API: e.m.dk.api.sock},
	}}
	if spec != nil {
		spec(&s.spec)
	}
	done := make(chan int, 1)
	go func() { done <- s.run() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the supervisor did not end")
	}
	return e, s, logged
}

// endedRight: measure-1 stopped, testpg running, the job's end written.
func endedRight(t *testing.T, e *leftEnv, s *supervisor, logged []string) {
	t.Helper()
	e.eng.mu.Lock()
	defer e.eng.mu.Unlock()
	if e.eng.ctrs["fg00000000000001"].running || !e.eng.ctrs["det0000000000001"].running {
		t.Fatalf("measure-1 running %v, testpg running %v; stops %v; log %q",
			e.eng.ctrs["fg00000000000001"].running, e.eng.ctrs["det0000000000001"].running, e.eng.stops, logged)
	}
	if _, err := os.Stat(filepath.Join(s.dir, fileStatus)); err != nil {
		t.Fatalf("no end written: %v", err)
	}
}

// A job that loses its lease (no heartbeat from its origin) ends through
// the same last step as any other: the supervisor stops its foreground
// containers before it writes the job's end (review F-4, mutation c).
// Nothing renews the lease.
func TestALostLeaseEndsTheJobsForegroundContainers(t *testing.T) {
	e, s, logged := fakeCtrJob(t, "j-lost", nil)
	if s.reason() != killLost {
		t.Fatalf("ended by %q, not a lost lease", s.reason())
	}
	endedRight(t, e, s, logged)
}

// A setup that fails ends the job: its foreground containers end then,
// though the main command never ran (review F-3: the stop runs once, at
// the job's end, which a failed setup is).
func TestAFailedSetupEndsTheJobsForegroundContainers(t *testing.T) {
	e, s, logged := fakeCtrJob(t, "j-setup", func(sp *superSpec) {
		sp.LeaseTTL = time.Hour
		sp.Setup = &setupStep{Run: "make deps"}
		sp.Docker.SetupName, sp.Docker.SetupArgs = "kran-setup-j-setup", []string{"setup"}
	})
	if s.reason() != "" {
		t.Fatalf("ended by %q, not by its setup", s.reason())
	}
	endedRight(t, e, s, logged)
}

// However the engine hangs, the end stays within its budget (review F-4,
// mutation f): two foreground containers whose inspect never answers, a
// budget of a quarter second, and the step returns long before the
// per-read bound (leftReadMax) would have let it, naming both as not read.
func TestTheEndOfAJobStaysWithinItsBudget(t *testing.T) {
	eng, api := newLeftEngine(t)
	by := map[string]string{createdByLabel: "j-hung"}
	eng.add(&fakeCtr{id: "hung000000000001", name: "measure-1", labels: by, running: true})
	eng.add(&fakeCtr{id: "hung000000000002", name: "measure-2", labels: by, running: true})
	gate := make(chan struct{})
	eng.mu.Lock()
	eng.gate = map[string]chan struct{}{"hung000000000001": gate, "hung000000000002": gate}
	eng.mu.Unlock()
	t.Cleanup(func() { close(gate) }) // before the fake engine closes (cleanups run last-in first)
	old := jobCtrEndBudget
	jobCtrEndBudget = 250 * time.Millisecond
	defer func() { jobCtrEndBudget = old }()
	t0 := time.Now()
	got := endJobContainers(context.Background(), api, "j-hung", time.Second, parseAttaches([]byte("attach measure-1\nattach measure-2\n")), nil)
	if el := time.Since(t0); el > leftReadMax {
		t.Fatalf("the end took %s with a budget of %s", el, jobCtrEndBudget)
	}
	if len(got) != 2 {
		t.Fatalf("named %+v", got)
	}
	for _, r := range got {
		if r.Stopped || !strings.HasPrefix(r.Why, "left running: it could not be read") {
			t.Errorf("%+v", r)
		}
	}
}

// A record longer than its bound keeps its newest lines: a loop of 8,000
// foreground runs (each an attach and a detach, 144 bytes) writes more than
// 1 MiB, and the container still running at the job's end is the last
// attach. The copy out of the job's container keeps the last MiB from a
// whole line, so that container is stopped (review of 1c278f1, R2-1: the
// first MiB was kept, and it ran on unnamed).
func TestALongRecordKeepsItsNewestAttaches(t *testing.T) {
	e := newLeftEnv(t)
	e.eng.add(&fakeCtr{id: "fg90000000000001", name: "measure-8001", labels: map[string]string{createdByLabel: "j-long"}, running: true})
	var rec strings.Builder
	for i := 0; i < 8000; i++ {
		id := fmt.Sprintf("%064x", i)
		rec.WriteString("attach " + id + "\ndetach " + id + "\n")
	}
	rec.WriteString("attach fg90000000000001\n")
	if rec.Len() <= attachRecordMax {
		t.Fatalf("the record is %d bytes, not over the bound", rec.Len())
	}
	e.eng.mu.Lock()
	e.eng.archive = map[string]map[string]string{"kran-job-j-long": {ctrAttachFile: rec.String()}}
	e.eng.mu.Unlock()
	dir := e.m.l.job("j-long")
	os.MkdirAll(dir, 0o700)
	var logged []string
	s := &supervisor{dir: dir, spec: superSpec{JobID: "j-long", KillGrace: time.Second, Docker: &dockerStep{CLI: "true", API: e.m.dk.api.sock}},
		logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	s.keepAttachRecord("kran-job-j-long")
	b, _ := os.ReadFile(filepath.Join(dir, attachFile))
	if len(b) > attachRecordMax || !strings.HasPrefix(string(b), "attach ") && !strings.HasPrefix(string(b), "detach ") {
		t.Fatalf("the copy: %d bytes, starting %q", len(b), b[:min(len(b), 20)])
	}
	s.endJobContainers()
	e.eng.mu.Lock()
	defer e.eng.mu.Unlock()
	if e.eng.ctrs["fg90000000000001"].running {
		t.Fatalf("the newest attach's container still runs; stops %v; log %q", e.eng.stops, logged)
	}
}
