package execenv

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The create call cannot say foreground (`compose up -d` and `docker
// create` ask to attach too, review of 15dcf46 F-1): the proxy marks
// nothing at create, and drops a job's own kran.foreground (F-5).
func TestTheProxyMarksNothingAtCreate(t *testing.T) {
	labels := func(body string) map[string]string {
		t.Helper()
		out, _, err := rewriteCreate(nil, 0, "j-fg", []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		var v struct{ Labels map[string]string }
		json.Unmarshal(out, &v)
		return v.Labels
	}
	for _, body := range []string{
		`{"Image":"x","AttachStdout":true,"AttachStderr":true}`,                                  // docker run, docker create, compose up (-d), compose create
		`{"Image":"x","AttachStdin":true}`,                                                       // docker run -i
		`{"Image":"x","Labels":{"kran.foreground":"1","kran.created_by":"another-job","a":"b"}}`, // the job's own keys
	} {
		l := labels(body)
		if _, has := l[foregroundLabel]; has || l[createdByLabel] != "j-fg" {
			t.Fatalf("%s: labels %v", body, l)
		}
	}
}

// What makes a container the job's foreground work is an attach stream its
// proxy passes on: `docker run`, `start -a`, `attach`, `compose up`
// without -d, `compose run`. `docker logs -f` and a plain start are not.
// The record holds the attach and, when the connection ends, its detach.
func TestAnAttachIsWhatMakesAContainerForeground(t *testing.T) {
	eng, api := newLeftEngine(t)
	dir := t.TempDir()
	sock := filepath.Join(dir, "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	noted := make(chan struct{}, 16)
	rec := &attachRecord{path: filepath.Join(dir, "attached"), onNote: func() { noted <- struct{}{} }}
	go serveDockerProxyRec(ln, api.sock, nil, 0, "j-fg", "", "", rec)
	call := func(method, uri string) {
		t.Helper()
		c, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: docker\r\nContent-Length: 0\r\n\r\n", method, uri)
		resp, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		c.Close()
	}
	call("POST", "/v1.47/containers/abc123def4567/attach?stderr=1&stdout=1&stream=1") // docker run, start -a, compose up
	call("POST", "/v1.47/containers/srv/attach?stdin=1&stream=1")                     // docker attach by name
	call("GET", "/v1.47/containers/logs-only/logs?follow=1&stdout=1")                 // docker logs -f
	call("POST", "/v1.47/containers/not-a-stream/attach?stdout=1&logs=1&stream=0")    // a read of the logs through attach
	// Two attaches, and their detaches once the proxy saw each connection end.
	for i := 0; i < 4; i++ {
		select {
		case <-noted:
		case <-time.After(10 * time.Second):
			b, _ := os.ReadFile(rec.path)
			t.Fatalf("the record has %d of its 4 lines after 10 s: %q", i, b)
		}
	}
	b, _ := os.ReadFile(rec.path)
	a := parseAttaches(b)
	if strings.Join(a.ever, " ") != "abc123def4567 srv" || a.openTo("abc123def4567xyz", "") || a.openTo("", "srv") {
		t.Fatalf("record %q: ever %v open %v", b, a.ever, a.open)
	}
	if !a.attached("abc123def4567xyz", "web") || !a.attached("zzz", "srv") || a.attached("logs-only", "logs-only") || a.attached("not-a-stream", "not-a-stream") {
		t.Fatalf("attached: %+v", a)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.attaches) != 3 {
		t.Fatalf("engine got %v", eng.attaches)
	}
}

// jobEndCase is a fake engine with the containers of a job that ended
// (j-end) and of others; fgAttaches is j-end's record of the ones it
// attached to.
func jobEndCase(t *testing.T) (*leftEngine, *dockerAPI) {
	t.Helper()
	eng, api := newLeftEngine(t)
	by := map[string]string{createdByLabel: "j-end"}
	lbl := func(extra map[string]string) map[string]string {
		out := map[string]string{createdByLabel: "j-end"}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	eng.add(&fakeCtr{id: "fg00000000000001", name: "measure-1", labels: lbl(nil), running: true})
	eng.add(&fakeCtr{id: "det0000000000001", name: "testpg", labels: lbl(nil), running: true})
	eng.add(&fakeCtr{id: "cmp0000000000001", name: "proj-web-1", labels: lbl(map[string]string{"com.docker.compose.project": "proj"}), running: true})
	eng.add(&fakeCtr{id: "own0000000000001", name: "says-foreground", labels: lbl(map[string]string{foregroundLabel: "1"}), running: true})
	eng.add(&fakeCtr{id: "rst0000000000001", name: "fg-restart", labels: lbl(nil), running: true, restart: "unless-stopped"})
	eng.add(&fakeCtr{id: "kep0000000000001", name: "fg-keep", labels: lbl(map[string]string{proto.KeepLabel: "the bench db"}), running: true})
	eng.add(&fakeCtr{id: "exe0000000000001", name: "fg-exec", labels: lbl(nil), running: true, execs: []string{"e1"}})
	eng.add(&fakeCtr{id: "net0000000000001", name: "fg-net", labels: lbl(nil), running: true, networks: []string{"bridge", "e2e"}})
	eng.add(&fakeCtr{id: "cli0000000000001", name: "e2e-client", running: true, networks: []string{"e2e"}})
	eng.add(&fakeCtr{id: "vol0000000000001", name: "fg-vol", labels: lbl(nil), running: true, volumes: []string{"pgdata"}})
	eng.add(&fakeCtr{id: "vcl0000000000001", name: "pg-reader", running: true, volumes: []string{"pgdata"}})
	eng.add(&fakeCtr{id: "nsx0000000000001", name: "fg-ns", labels: lbl(nil), running: true})
	eng.add(&fakeCtr{id: "nsc0000000000001", name: "ns-sidecar", running: true, netMode: "container:nsx0000000000001"})
	eng.add(&fakeCtr{id: "hld0000000000001", name: "fg-held", labels: lbl(nil), running: true})
	eng.add(&fakeCtr{id: "oth0000000000001", name: "other-job-fg", labels: map[string]string{createdByLabel: "j-other"}, running: true})
	eng.add(&fakeCtr{id: "dne0000000000001", name: "fg-done", labels: by})
	eng.add(&fakeCtr{id: "ref0000000000001", name: "fg-confined", labels: lbl(nil), running: true})
	eng.refuse["ref0000000000001"] = "cannot stop container: permission denied"
	return eng, api
}

// j-end's attach record: what it ran in the foreground (by id, short id
// and name, as clients name them), and nothing of what it ran detached.
const fgAttaches = "attach fg00000000000001\ndetach fg00000000000001\nattach rst0000000000001\nattach kep000000\nattach fg-exec\n" +
	"attach net0000000000001\nattach vol0000000000001\nattach nsx0000000000001\nattach fg-held\nattach dne0000000000001\n" +
	"attach ref0000000000001\nattach other-job-fg\n"

// At a job's end the containers it attached to that still run are stopped
// through the engine, with the job's grace; none it only created and
// started (a detached server, a compose stack up -d), none that says
// foreground of itself, none something else may still need (another job's
// open attach among them), none of another job.
func TestAJobsForegroundContainersEndWithIt(t *testing.T) {
	eng, api := jobEndCase(t)
	held := map[string]attaches{"j-two": parseAttaches([]byte("attach fg-held\n")), "j-three": parseAttaches([]byte("attach measure-1\ndetach measure-1\n"))}
	got := map[string]jobCtrEnd{}
	for _, r := range endJobContainers(context.Background(), api, "j-end", 3*time.Second, parseAttaches([]byte(fgAttaches)), held) {
		got[r.Name] = r
	}
	eng.mu.Lock()
	stops := append([]string(nil), eng.stops...)
	eng.mu.Unlock()
	sort.Strings(stops)
	if want := []string{"fg00000000000001?t=3", "ref0000000000001?t=3"}; strings.Join(stops, " ") != strings.Join(want, " ") {
		t.Fatalf("stops asked: %v, want %v", stops, want)
	}
	if !got["measure-1"].Stopped {
		t.Fatalf("measure-1: %+v", got["measure-1"])
	}
	for name, why := range map[string]string{
		"fg-restart":  "left running: kept on purpose (restart policy unless-stopped)",
		"fg-keep":     "left running: kept on purpose (kran.keep=the bench db)",
		"fg-exec":     "left running: a docker exec runs in it",
		"fg-net":      "left running: the running container e2e-client is on its network e2e",
		"fg-vol":      "left running: the running container pg-reader uses its volume pgdata",
		"fg-ns":       "left running: the running container ns-sidecar shares its network namespace",
		"fg-held":     "left running: job j-two holds a docker attach to it",
		"fg-confined": "the engine did not stop it: cannot stop container: permission denied",
	} {
		if r := got[name]; r.Stopped || r.Why != why {
			t.Errorf("%s: %+v, want %q", name, r, why)
		}
	}
	for _, name := range []string{"testpg", "proj-web-1", "says-foreground", "other-job-fg", "fg-done", "e2e-client"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s was looked at: %+v", name, got[name])
		}
	}
}

// The grace is the job's, at most ten seconds.
func TestTheEnginesGraceIsBounded(t *testing.T) {
	eng, api := jobEndCase(t)
	endJobContainers(context.Background(), api, "j-end", time.Hour, parseAttaches([]byte(fgAttaches)), nil)
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.stops) == 0 || !strings.HasSuffix(eng.stops[0], "?t=10") {
		t.Fatalf("stops %v", eng.stops)
	}
}

// The supervisor copies a container step's attach record out of its
// container before removing it; at the job's end, not a step's, it reads
// the other running jobs' records (a native job's in its job dir, a
// container job's in its container) and stops the job's foreground
// containers.
func TestTheSupervisorEndsThemWithTheJobsContainer(t *testing.T) {
	e := newLeftEnv(t)
	eng := e.eng
	for _, c := range []*fakeCtr{
		{id: "fg00000000000001", name: "measure-1", labels: map[string]string{createdByLabel: "j-end"}, running: true},
		{id: "fg00000000000002", name: "held-by-native", labels: map[string]string{createdByLabel: "j-end"}, running: true},
		{id: "fg00000000000003", name: "held-by-ctr", labels: map[string]string{createdByLabel: "j-end"}, running: true},
		{id: "det0000000000001", name: "testpg", labels: map[string]string{createdByLabel: "j-end"}, running: true},
		{id: "jobctr-two00001", name: "kran-job-two", labels: map[string]string{"kran.job": "j-ctr", "kran.ns": "kran-test"}, running: true},
	} {
		eng.add(c)
	}
	eng.mu.Lock()
	eng.archive = map[string]map[string]string{
		"kran-job-j-end":  {ctrAttachFile: "attach fg00000000000001\nattach held-by-native\nattach held-by-ctr\n"},
		"jobctr-two00001": {ctrAttachFile: "attach held-by-ctr\n"},
	}
	eng.mu.Unlock()
	e.running(t, "j-native")
	os.WriteFile(filepath.Join(e.m.l.job("j-native"), attachFile), []byte("attach held-by-native\n"), 0o600)
	dir := e.m.l.job("j-end")
	os.MkdirAll(dir, 0o700)
	var logged []string
	s := &supervisor{dir: dir, spec: superSpec{JobID: "j-end", KillGrace: 2 * time.Second, Docker: &dockerStep{CLI: "true", API: e.m.dk.api.sock}},
		logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	res := stepResult{}
	s.dockerFinish("kran-job-j-end", &res)
	// A step's end (a setup that passed among them) stops nothing: what it
	// left for the main command lives until the job ends (review F-3).
	eng.mu.Lock()
	afterStep := eng.ctrs["fg00000000000001"].running
	eng.mu.Unlock()
	if !afterStep {
		t.Fatal("the step's end stopped the job's foreground container")
	}
	s.endJobContainers()
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.ctrs["fg00000000000001"].running || !eng.ctrs["det0000000000001"].running ||
		!eng.ctrs["fg00000000000002"].running || !eng.ctrs["fg00000000000003"].running {
		t.Fatalf("running: measure-1 %v testpg %v held-by-native %v held-by-ctr %v; log %v", eng.ctrs["fg00000000000001"].running,
			eng.ctrs["det0000000000001"].running, eng.ctrs["fg00000000000002"].running, eng.ctrs["fg00000000000003"].running, logged)
	}
	b, _ := os.ReadFile(filepath.Join(dir, attachFile))
	if !strings.Contains(string(b), "attach fg00000000000001") {
		t.Fatalf("the job dir's record: %q", b)
	}
}

// A foreground container that still runs after its job ended, not kept on
// purpose, is named at once with how its job ended, in a field of its own
// (an older origin ignores it); one the job only started detached, one
// that stopped, or one kept on purpose is not.
func TestARunningContainerOfAJobThatJustEndedIsNamedAtOnce(t *testing.T) {
	e := newLeftEnv(t)
	end := e.clock.Add(-12 * time.Minute)
	for _, id := range []string{"j-cancel", "j-ok"} {
		e.ended(t, id, end)
	}
	status := filepath.Join(e.m.l.job("j-cancel"), fileStatus)
	os.WriteFile(status, []byte(`{"state":"canceled"}`), 0o600)
	os.Chtimes(status, end, end)
	os.WriteFile(filepath.Join(e.m.l.job("j-cancel"), attachFile), []byte("attach srv0000000000001\nattach measure-6\n"), 0o600)
	// testpg was j-ok's foreground work too, but it is kept on purpose.
	os.WriteFile(filepath.Join(e.m.l.job("j-ok"), attachFile), []byte("attach testpg\n"), 0o600)
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	e.eng.add(&fakeCtr{id: "srv0000000000001", name: "measure-7", labels: by("j-cancel"), running: true, created: end.Add(-time.Hour), held: 40 << 20})
	e.eng.add(&fakeCtr{id: "dn00000000000001", name: "measure-6", labels: by("j-cancel"), created: end.Add(-time.Hour)})
	e.eng.add(&fakeCtr{id: "dt00000000000001", name: "detached-server", labels: by("j-cancel"), running: true, created: end.Add(-time.Hour)})
	e.eng.add(&fakeCtr{id: "kp00000000000001", name: "testpg", labels: by("j-ok"), running: true, restart: "always", created: end.Add(-time.Hour)})
	e.m.leftScanSoon()
	e.m.readLeftContainers(context.Background())
	if l := e.m.leftStatus(); len(l) != 0 {
		t.Fatalf("left over a day ago: %+v", l)
	}
	recent := e.m.recentStatus()
	if len(recent) != 1 || recent[0].Name != "measure-7" || !recent[0].Recent || recent[0].CreatorState != "canceled" {
		t.Fatalf("named at once: %+v", recent)
	}
	words := recent[0].LeftWords(func(int64) string { return "40 MiB" })
	if want := "measure-7 (created by job j-cancel, its job ended (canceled) 12 minutes ago, holds 40 MiB): still running after its job ended"; !strings.HasPrefix(words, want) {
		t.Fatalf("words %q, want %q…", words, want)
	}
	rts := []proto.Runtime{{LeftContainers: e.m.leftStatus(), RecentContainers: recent}}
	if behind, kept := proto.LeftCounts(rts); behind != 0 || kept != 0 || proto.LeftRecent(rts) != 1 {
		t.Fatalf("counts: %d behind, %d kept", behind, kept)
	}
}

// A job's end makes the next scan due, so a survivor is named at the next
// reaper pass (30 s), not in up to ten minutes.
func TestAJobsEndMakesTheScanDue(t *testing.T) {
	e := newLeftEnv(t)
	e.m.readLeftContainers(context.Background())
	e.m.lc.mu.Lock()
	at := e.m.lc.at
	e.m.lc.mu.Unlock()
	if at.IsZero() {
		t.Fatal("the scan did not run")
	}
	js := &jobState{m: e.m, id: "j-x", done: make(chan struct{}), spec: superSpec{JobID: "j-x"}}
	js.finish(proto.Exit{State: proto.JobCanceled})
	e.m.lc.mu.Lock()
	at = e.m.lc.at
	e.m.lc.mu.Unlock()
	if !at.IsZero() {
		t.Fatal("a job's end did not make the scan due")
	}
}

// A hung engine never hangs a job's end: each docker call of a step's end
// is bounded, and the CLI is killed at the bound (review F-9).
func TestAStepsEndDoesNotHangOnAHungEngine(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\nexec sleep 300\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := dockerFinishCallMax
	dockerFinishCallMax = 100 * time.Millisecond
	defer func() { dockerFinishCallMax = old }()
	s := &supervisor{dir: t.TempDir(), spec: superSpec{JobID: "j-hung", Docker: &dockerStep{CLI: cli}}, logf: t.Logf}
	done := make(chan struct{})
	go func() { res := stepResult{}; s.dockerFinish("kran-job-j-hung", &res); close(done) }()
	<-done // without the bound this waits for the hung CLI: the test's own timeout
}

// A container job's proxy keeps its attach record where the supervisor
// copies it from (ctrAttachFile): without it no container job has
// foreground containers.
func TestTheJobContainersProxyKeepsItsAttachRecord(t *testing.T) {
	b, err := os.ReadFile("runner-init.sh")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`internal docker-proxy [^\n]*--record ` + regexp.QuoteMeta(ctrAttachFile) + `[ \n]`)
	if !re.Match(b) {
		t.Fatalf("runner-init.sh does not start the proxy with --record %s", ctrAttachFile)
	}
}
