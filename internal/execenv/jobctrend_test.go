package execenv

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A foreground `docker run` asks the create call to attach its output; the
// proxy marks it. `docker run -d` does not, and is never marked.
func TestTheProxyMarksAForegroundCreate(t *testing.T) {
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
		`{"Image":"x","AttachStdout":true,"AttachStderr":true}`, // docker run
		`{"Image":"x","AttachStdin":true}`,                      // docker run -i, its output elsewhere
	} {
		if l := labels(body); l[foregroundLabel] != "1" || l[createdByLabel] != "j-fg" {
			t.Fatalf("%s: labels %v", body, l)
		}
	}
	for _, body := range []string{
		`{"Image":"x","AttachStdout":false,"AttachStderr":false,"AttachStdin":false}`, // docker run -d
		`{"Image":"x"}`, // an API client that creates detached
	} {
		if l := labels(body); l[foregroundLabel] != "" || l[createdByLabel] != "j-fg" {
			t.Fatalf("%s: labels %v", body, l)
		}
	}
}

// jobEndCase is a fake engine with the containers of a job that ended
// (j-end) and of others.
func jobEndCase(t *testing.T) (*leftEngine, *dockerAPI) {
	t.Helper()
	eng, api := newLeftEngine(t)
	fg := func(id string) map[string]string {
		return map[string]string{createdByLabel: "j-end", foregroundLabel: "1"}
	}
	eng.add(&fakeCtr{id: "fg00000000000001", name: "measure-1", labels: fg("1"), running: true})
	eng.add(&fakeCtr{id: "det0000000000001", name: "testpg", labels: map[string]string{createdByLabel: "j-end"}, running: true})
	eng.add(&fakeCtr{id: "rst0000000000001", name: "fg-restart", labels: fg("2"), running: true, restart: "unless-stopped"})
	eng.add(&fakeCtr{id: "kep0000000000001", name: "fg-keep", labels: map[string]string{createdByLabel: "j-end", foregroundLabel: "1", proto.KeepLabel: "the bench db"}, running: true})
	eng.add(&fakeCtr{id: "exe0000000000001", name: "fg-exec", labels: fg("3"), running: true, execs: []string{"e1"}})
	eng.add(&fakeCtr{id: "net0000000000001", name: "fg-net", labels: fg("4"), running: true, networks: []string{"bridge", "e2e"}})
	eng.add(&fakeCtr{id: "cli0000000000001", name: "e2e-client", running: true, networks: []string{"e2e"}})
	eng.add(&fakeCtr{id: "vol0000000000001", name: "fg-vol", labels: fg("5"), running: true, volumes: []string{"pgdata"}})
	eng.add(&fakeCtr{id: "vcl0000000000001", name: "pg-reader", running: true, volumes: []string{"pgdata"}})
	eng.add(&fakeCtr{id: "nsx0000000000001", name: "fg-ns", labels: fg("6"), running: true})
	eng.add(&fakeCtr{id: "nsc0000000000001", name: "ns-sidecar", running: true, netMode: "container:nsx0000000000001"})
	eng.add(&fakeCtr{id: "oth0000000000001", name: "other-job-fg", labels: map[string]string{createdByLabel: "j-other", foregroundLabel: "1"}, running: true})
	eng.add(&fakeCtr{id: "dne0000000000001", name: "fg-done", labels: fg("7")})
	eng.add(&fakeCtr{id: "ref0000000000001", name: "fg-confined", labels: fg("8"), running: true})
	eng.refuse["ref0000000000001"] = "cannot stop container: permission denied"
	return eng, api
}

// At a job's end its foreground containers that still run are stopped
// through the engine, with the job's grace; none that something else may
// still need, none it ran detached, none of another job.
func TestAJobsForegroundContainersEndWithIt(t *testing.T) {
	eng, api := jobEndCase(t)
	got := map[string]jobCtrEnd{}
	for _, r := range endJobContainers(context.Background(), api, "j-end", 3*time.Second) {
		got[r.Name] = r
	}
	eng.mu.Lock()
	stops := append([]string(nil), eng.stops...)
	eng.mu.Unlock()
	sort.Strings(stops)
	if want := []string{"fg00000000000001?t=3", "ref0000000000001?t=3"}; strings.Join(stops, " ") != strings.Join(want, " ") {
		t.Fatalf("stops asked: %v, want %v", stops, want)
	}
	if !got["measure-1"].Stopped || eng.has("fg00000000000001") && eng.ctrs["fg00000000000001"].running {
		t.Fatalf("measure-1: %+v", got["measure-1"])
	}
	for name, why := range map[string]string{
		"fg-restart":  "left running: kept on purpose (restart policy unless-stopped)",
		"fg-keep":     "left running: kept on purpose (kran.keep=the bench db)",
		"fg-exec":     "left running: a docker exec runs in it",
		"fg-net":      "left running: the running container e2e-client is on its network e2e",
		"fg-vol":      "left running: the running container pg-reader uses its volume pgdata",
		"fg-ns":       "left running: the running container ns-sidecar shares its network namespace",
		"fg-confined": "the engine did not stop it: cannot stop container: permission denied",
	} {
		if r := got[name]; r.Stopped || r.Why != why {
			t.Errorf("%s: %+v, want %q", name, r, why)
		}
	}
	for _, name := range []string{"testpg", "other-job-fg", "fg-done", "e2e-client"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s was looked at: %+v", name, got[name])
		}
	}
}

// The grace is the job's, at most ten seconds.
func TestTheEnginesGraceIsBounded(t *testing.T) {
	eng, api := jobEndCase(t)
	endJobContainers(context.Background(), api, "j-end", time.Hour)
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.stops) == 0 || !strings.HasSuffix(eng.stops[0], "?t=10") {
		t.Fatalf("stops %v", eng.stops)
	}
}

// The supervisor stops them when the job's container step is over, before
// the job's end is written (a rerun never meets them).
func TestTheSupervisorEndsThemWithTheJobsContainer(t *testing.T) {
	eng, api := jobEndCase(t)
	var logged []string
	s := &supervisor{spec: superSpec{JobID: "j-end", KillGrace: 2 * time.Second, Docker: &dockerStep{CLI: "true", API: api.sock}},
		logf: func(f string, a ...any) { logged = append(logged, f) }}
	res := stepResult{}
	s.dockerFinish("kran-job-j-end", &res)
	if eng.ctrs["fg00000000000001"].running {
		t.Fatalf("the foreground container still runs; log %v", logged)
	}
	if eng.ctrs["det0000000000001"].running == false {
		t.Fatal("the detached container was stopped")
	}
}

// A container that still runs after its job ended, not kept on purpose, is
// named at once with how its job ended, not after a day; one that stopped,
// or one kept on purpose, is not.
func TestARunningContainerOfAJobThatJustEndedIsNamedAtOnce(t *testing.T) {
	e := newLeftEnv(t)
	end := e.clock.Add(-12 * time.Minute)
	for _, id := range []string{"j-cancel", "j-ok"} {
		e.ended(t, id, end)
	}
	status := filepath.Join(e.m.l.job("j-cancel"), fileStatus)
	os.WriteFile(status, []byte(`{"state":"canceled"}`), 0o600)
	os.Chtimes(status, end, end)
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	e.eng.add(&fakeCtr{id: "srv0000000000001", name: "measure-7", labels: by("j-cancel"), running: true, created: end.Add(-time.Hour), held: 40 << 20})
	e.eng.add(&fakeCtr{id: "dn00000000000001", name: "measure-6", labels: by("j-cancel"), created: end.Add(-time.Hour)})
	e.eng.add(&fakeCtr{id: "kp00000000000001", name: "testpg", labels: by("j-ok"), running: true, restart: "always", created: end.Add(-time.Hour)})
	e.m.leftScanSoon()
	e.m.readLeftContainers(context.Background())
	// A gap in the node's hearing is not what keeps this one: it runs.
	e.m.lc.mu.Lock()
	e.m.lc.listening = false
	e.m.lc.mu.Unlock()
	var names []string
	var words string
	for _, l := range e.m.leftStatus() {
		names = append(names, l.Name)
		if l.Name == "measure-7" {
			if !l.Recent || l.CreatorState != "canceled" || l.Unheard != "" {
				t.Fatalf("%+v", l)
			}
			words = l.LeftWords(func(int64) string { return "40 MiB" })
		}
	}
	if strings.Join(names, " ") != "measure-7" {
		t.Fatalf("named %v, want measure-7 only", names)
	}
	if want := "measure-7 (created by job j-cancel, its job ended (canceled) 12 minutes ago, holds 40 MiB): still running after its job ended"; !strings.HasPrefix(words, want) {
		t.Fatalf("words %q, want %q…", words, want)
	}
	behind, kept := proto.LeftCounts([]proto.Runtime{{LeftContainers: e.m.leftStatus()}})
	if behind != 0 || kept != 0 || proto.LeftRecent([]proto.Runtime{{LeftContainers: e.m.leftStatus()}}) != 1 {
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
