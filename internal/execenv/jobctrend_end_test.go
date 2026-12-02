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

// A job that loses its lease (no heartbeat from its origin) ends through
// the same last step as any other: the supervisor stops its foreground
// containers before it writes the job's end (review F-4, mutation c). The
// whole supervisor runs here, a container job against a fake docker CLI and
// the fake engine; nothing renews the lease.
func TestALostLeaseEndsTheJobsForegroundContainers(t *testing.T) {
	e := newLeftEnv(t)
	by := map[string]string{createdByLabel: "j-lost"}
	e.eng.add(&fakeCtr{id: "fg00000000000001", name: "measure-1", labels: by, running: true})
	e.eng.add(&fakeCtr{id: "det0000000000001", name: "testpg", labels: by, running: true})
	e.eng.mu.Lock()
	e.eng.archive = map[string]map[string]string{"kran-job-j-lost": {ctrAttachFile: "attach measure-1\n"}}
	e.eng.mu.Unlock()

	bin := t.TempDir()
	pidFile := filepath.Join(bin, "pid")
	cli := filepath.Join(bin, "docker")
	script := `#!/bin/sh
case "$1" in
run) echo $$ > "` + pidFile + `"; exec sleep 300 ;;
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
	defer signal.Reset(syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP) // run() takes them for its process

	// Its own dir: the in-process run holds the job's lock until the test
	// binary exits, which the manager's jobs dir would read as a live job.
	// Named by the job, as jobs/<id> is: the supervisor knows its own
	// record from the other jobs' by that name.
	dir := filepath.Join(t.TempDir(), "j-lost")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var logged []string
	s := &supervisor{dir: dir, logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }, spec: superSpec{
		JobID: "j-lost", Node: "box", LeaseTTL: 500 * time.Millisecond, KillGrace: 200 * time.Millisecond,
		NoHandover: true, SampleEvery: time.Hour,
		Docker: &dockerStep{CLI: cli, Name: "kran-job-j-lost", RunArgs: []string{"run"}, API: e.m.dk.api.sock},
	}}
	done := make(chan int, 1)
	go func() { done <- s.run() }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the supervisor did not end after its lease was lost")
	}
	if s.reason() != killLost {
		t.Fatalf("ended by %q, not a lost lease", s.reason())
	}
	e.eng.mu.Lock()
	defer e.eng.mu.Unlock()
	if e.eng.ctrs["fg00000000000001"].running || !e.eng.ctrs["det0000000000001"].running {
		t.Fatalf("after a lost lease: measure-1 running %v, testpg running %v; stops %v; log %q",
			e.eng.ctrs["fg00000000000001"].running, e.eng.ctrs["det0000000000001"].running, e.eng.stops, logged)
	}
	if _, err := os.Stat(filepath.Join(dir, fileStatus)); err != nil {
		t.Fatalf("no end written: %v", err)
	}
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
