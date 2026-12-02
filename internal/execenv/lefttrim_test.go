package execenv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// leftCase is the node of 2026-12-02 in small: containers jobs left, some
// kept on purpose, some in use by a job that runs, one the engine cannot
// stop (its init confined by a host AppArmor profile).
func leftCase(t *testing.T) *leftEnv {
	t.Helper()
	e := newLeftEnv(t)
	now := e.clock
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	old := now.Add(-4 * day)
	for _, j := range []string{"j-left", "j-pg", "j-keep", "j-restarted", "j-exec", "j-net", "j-vol", "j-ns", "j-apparmor", "j-stopped"} {
		e.ended(t, j, old)
	}
	e.ended(t, "j-fresh", now.Add(-2*time.Hour))
	e.running(t, "j-live")
	created := now.Add(-5 * day)
	add := func(c *fakeCtr) {
		if c.created.IsZero() {
			c.created = created
		}
		if c.running && c.started.IsZero() {
			c.started = created
		}
		e.eng.add(c)
	}
	add(&fakeCtr{id: "left000000000001", name: "ooha-api-test-db-test-1", labels: by("j-left"), running: true, held: 80 << 20, pid: 4100})
	add(&fakeCtr{id: "stop000000000001", name: "ooha-gate-createbuckets-1", labels: by("j-stopped")})
	add(&fakeCtr{id: "pg00000000000001", name: "testpg-dev", labels: by("j-pg"), running: true, restart: "unless-stopped"})
	add(&fakeCtr{id: "keep000000000001", name: "shared", labels: map[string]string{createdByLabel: "j-keep", proto.KeepLabel: "e2e db"}, running: true})
	add(&fakeCtr{id: "rest000000000001", name: "restarted", labels: by("j-restarted"), running: true, started: old.Add(time.Hour)})
	add(&fakeCtr{id: "exec000000000001", name: "exec-into", labels: by("j-exec"), running: true, execs: []string{"e1"}})
	add(&fakeCtr{id: "net0000000000001", name: "on-live-net", labels: by("j-net"), running: true, networks: []string{"bridge", "ooha_e2e"}})
	add(&fakeCtr{id: "vol0000000000001", name: "on-live-vol", labels: by("j-vol"), volumes: []string{"pgdata"}})
	add(&fakeCtr{id: "ns00000000000001", name: "in-live-ns", labels: by("j-ns"), running: true, netMode: "container:livejob00000001"})
	add(&fakeCtr{id: "aa00000000000001", name: "ooha-gate-run-build-0hxfnb0x7x-net", labels: by("j-apparmor"), running: true, pid: 61965})
	add(&fakeCtr{id: "unkn000000000001", name: "loving_mcclintock", labels: by("0hxy7bbxe0"), running: true})
	add(&fakeCtr{id: "frsh000000000001", name: "fresh", labels: by("j-fresh"), running: true})
	// The running job's own container and one it created.
	add(&fakeCtr{id: "livejob00000001", name: "kran-job-live", labels: map[string]string{"kran.job": "j-live", "kran.ns": "kran-test"}, running: true, volumes: []string{"pgdata"}})
	add(&fakeCtr{id: "liveside0000001", name: "live-db", labels: by("j-live"), running: true, networks: []string{"bridge", "ooha_e2e"}})
	e.eng.refuse["aa00000000000001"] = "cannot stop container: aa00000000000001: permission denied"
	return e
}

func byName(r proto.TrimLeftResult) map[string]proto.TrimLeftCtr {
	m := map[string]proto.TrimLeftCtr{}
	for _, c := range r.Containers {
		m[c.Name] = c
	}
	return m
}

// kran trim --left-containers removes only what jobs left behind (SPEC
// §6.8): a container a job created whose creator ended longer ago than the
// bound, not kept on purpose, not started or exec'd into since, nothing of
// a running job attached; through the engine's stop and remove, never its
// volumes. The dry run sends only reads.
func TestTrimLeftRemovesOnlyWhatJobsLeftBehind(t *testing.T) {
	e := leftCase(t)
	dry := e.m.TrimLeft(context.Background(), 0, true)
	for _, c := range e.eng.seen() {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("the dry run changed something: %s", c)
		}
	}
	got := byName(dry)
	want := map[string]string{
		"ooha-api-test-db-test-1":            "",
		"ooha-gate-createbuckets-1":          "",
		"ooha-gate-run-build-0hxfnb0x7x-net": "",
		"testpg-dev":                         "kept on purpose (restart policy unless-stopped)",
		"shared":                             "kept on purpose (kran.keep=e2e db)",
		"restarted":                          "started again 1h0m0s after its creator ended: something uses it",
		"exec-into":                          "a docker exec runs in it now: something uses it",
		"on-live-net":                        "a container of a job that runs here is on its network ooha_e2e",
		"on-live-vol":                        "a container of a job that runs here uses its volume pgdata",
		"in-live-ns":                         "it shares the network namespace of a container of a job that runs here",
		"loving_mcclintock":                  "when its creator ended is not known here (its job dir is gone): remove it by hand if it is not used: docker rm -f loving_mcclintock",
	}
	if len(got) != len(want) {
		t.Fatalf("dry run: %+v", dry.Containers)
	}
	for name, why := range want {
		c, ok := got[name]
		if !ok || c.Why != why || c.Removed != (why == "") {
			t.Errorf("dry run %s: %+v, want why %q", name, c, why)
		}
	}
	if len(dry.Notes) != 0 {
		t.Errorf("notes: %v", dry.Notes)
	}

	res := e.m.TrimLeft(context.Background(), 0, false)
	got = byName(res)
	for _, gone := range []string{"left000000000001", "stop000000000001"} {
		if e.eng.has(gone) {
			t.Errorf("%s is still there", gone)
		}
	}
	for _, stays := range []string{"pg00000000000001", "keep000000000001", "rest000000000001", "exec000000000001", "net0000000000001", "vol0000000000001", "ns00000000000001", "unkn000000000001", "frsh000000000001", "livejob00000001", "liveside0000001", "aa00000000000001"} {
		if !e.eng.has(stays) {
			t.Errorf("%s was removed", stays)
		}
	}
	if c := got["ooha-api-test-db-test-1"]; !c.Removed || c.Refused {
		t.Errorf("left: %+v", c)
	}
	// Exactly: one stop of the running one, then the removes; none for what stays.
	var writes []string
	for _, c := range e.eng.seen() {
		if !strings.HasPrefix(c, "GET ") {
			writes = append(writes, c)
		}
	}
	wantWrites := []string{"POST /containers/aa00000000000001/stop", "DELETE /containers/stop000000000001", "POST /containers/left000000000001/stop", "DELETE /containers/left000000000001"}
	if strings.Join(sorted(writes), "\n") != strings.Join(sorted(wantWrites), "\n") {
		t.Errorf("engine writes:\n%s\nwant:\n%s", strings.Join(writes, "\n"), strings.Join(wantWrites, "\n"))
	}
}

func sorted(s []string) []string {
	out := append([]string(nil), s...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Where the engine cannot stop a container (2026-12-02: its init confined
// by the host's AppArmor profile tcpdump, which takes signals only from
// unconfined processes), kran sends no signal of its own: it says so with
// the reason and the way by hand, and the node's status carries it for
// kran doctor while the container exists.
func TestTrimLeftSaysWhereTheEngineCannotStopOne(t *testing.T) {
	e := leftCase(t)
	old := procLabel
	procLabel = func(pid int) string {
		if pid == 61965 {
			return "tcpdump (enforce)"
		}
		return ""
	}
	t.Cleanup(func() { procLabel = old })
	e.m.rtMu.Lock()
	e.m.dk.info.SecurityOptions = []string{"name=seccomp,profile=builtin", "name=rootless"} // lk-land-01's engine
	e.m.rtMu.Unlock()
	e.m.readLeftContainers(context.Background())
	res := e.m.TrimLeft(context.Background(), 0, false)
	c := byName(res)["ooha-gate-run-build-0hxfnb0x7x-net"]
	if !c.Refused || c.Removed ||
		c.Why != "the engine could not stop it: cannot stop container: aa00000000000001: permission denied; its process runs under the AppArmor label tcpdump (enforce)" ||
		c.Manual != "as the account that runs the engine (not root): read its pid again first (docker inspect --format '{{.State.Pid}}' ooha-gate-run-build-0hxfnb0x7x-net; it was 61965 at this trim, 2026-12-02 07:00Z), kill -KILL that pid, then docker rm ooha-gate-run-build-0hxfnb0x7x-net" {
		t.Fatalf("%+v", c)
	}
	if !e.eng.has("aa00000000000001") {
		t.Fatal("removed")
	}
	stuck := ""
	for _, l := range e.m.leftStatus() {
		if l.Name == c.Name {
			stuck = l.Stuck
		}
		if l.Name == "ooha-api-test-db-test-1" {
			t.Errorf("a removed container is still in the status")
		}
	}
	if !strings.HasPrefix(stuck, "the engine could not stop it: ") || !strings.Contains(stuck, "by hand: as the account that runs the engine (not root): read its pid again first") ||
		!strings.Contains(stuck, "it was 61965 at this trim, 2026-12-02 07:00Z") {
		t.Fatalf("status: %q", stuck)
	}
	// The next read keeps it while the container exists.
	e.clock = e.clock.Add(leftReadEvery)
	e.m.readLeftContainers(context.Background())
	for _, l := range e.m.leftStatus() {
		if l.Name == c.Name && l.Stuck != stuck {
			t.Fatalf("after a read: %q", l.Stuck)
		}
	}
}

// The bound: --older-than 4.5 days leaves the 4-day-old ones; a creator that
// ended 2 hours ago is never taken by the day's default.
func TestTrimLeftKeepsToTheBound(t *testing.T) {
	e := leftCase(t)
	res := e.m.TrimLeft(context.Background(), 4*day+12*time.Hour, true)
	if len(res.Containers) != 1 || res.Containers[0].Name != "loving_mcclintock" || res.OlderThanS != int64((4*day+12*time.Hour)/time.Second) {
		t.Fatalf("%+v", res)
	}
	res = e.m.TrimLeft(context.Background(), time.Hour, true)
	if c, ok := byName(res)["fresh"]; !ok || !c.Removed {
		t.Fatalf("an hour: %+v", res.Containers)
	}
}

// Where the node cannot read what a running job's containers use (the read
// fails under load), it removes nothing, says what it would have removed
// and why it did not, and the result says it is incomplete (review F1).
func TestTrimLeftRemovesNothingWhenItCannotReadWhatRunningJobsUse(t *testing.T) {
	e := leftCase(t)
	e.eng.slow = map[string]bool{"liveside0000001": true}
	res := e.m.TrimLeft(context.Background(), 0, false)
	for _, c := range e.eng.seen() {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("it changed something: %s", c)
		}
	}
	if !res.Incomplete || len(res.Notes) != 1 || !strings.HasPrefix(res.Notes[0], "nothing was removed: what the running jobs' containers use could not be read") {
		t.Fatalf("%+v", res)
	}
	if c := byName(res)["ooha-api-test-db-test-1"]; c.Removed || c.Why != "would be removed, but what the running jobs' containers use could not be read" {
		t.Fatalf("%+v", c)
	}
}

func engineEvent(typ, action, id string, at time.Time, attrs map[string]string) dockerEvent {
	var ev dockerEvent
	ev.Type, ev.Action, ev.TimeNano = typ, action, at.UnixNano()
	ev.Actor.ID, ev.Actor.Attributes = id, attrs
	return ev
}

// A container used after its creator ended stays (review F3): the node
// follows the engine's events and keeps when something last started,
// exec'd into, attached to or connected a network to a container a job
// created; an exec an hour ago leaves no trace in the container itself. The
// engine's own health-check execs are not a use, and what came before the
// creator ended does not count. The record survives a restart.
func TestTrimLeftKeepsAContainerUsedAfterItsCreatorEnded(t *testing.T) {
	e := leftCase(t)
	end := e.clock.Add(-4 * day)
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	e.eng.mu.Lock()
	e.eng.ctrs["stop000000000001"].health = []string{"CMD-SHELL", "pg_isready -U postgres"}
	e.eng.events = []dockerEvent{
		engineEvent("container", "exec_create: psql -c select 1", "left000000000001", end.Add(time.Hour), by("j-left")),
		engineEvent("container", "exec_create: /bin/sh -c pg_isready -U postgres", "stop000000000001", end.Add(2*time.Hour), by("j-stopped")),
		engineEvent("container", "start", "stop000000000001", end.Add(-time.Hour), by("j-stopped")),
		engineEvent("network", "connect", "net-ooha", end.Add(3*time.Hour), map[string]string{"container": "aa00000000000001", "name": "ooha"}),
		engineEvent("container", "start", "zz-not-a-job-one", end.Add(time.Hour), map[string]string{"name": "x"}),
	}
	e.eng.mu.Unlock()
	dk, _ := e.m.docker()
	// The node reads them as they happen: a use is stamped no earlier than
	// it is read (review F2), so the clock stands at the first event.
	now := e.clock
	e.clock = end.Add(-time.Hour)
	if err := e.m.followEvents(context.Background(), dk.api); err != nil {
		t.Fatal(err)
	}
	e.clock = now
	// The execs' commands, learned beside the reader (leftlearn.go).
	for _, id := range []string{"left000000000001", "stop000000000001"} {
		e.m.learnHealth(context.Background(), dk.api, id)
	}
	// The fake's stream ends after its events, a cut; here the node follows
	// on without one (the gaps have their own tests, leftheard_test.go).
	e.listening()
	check := func(when string) {
		t.Helper()
		got := byName(e.m.TrimLeft(context.Background(), 0, true))
		if c := got["ooha-api-test-db-test-1"]; c.Removed || c.Why != "used 1h0m0s after its creator ended (a start, exec, attach or network connect the node saw 95h0m0s ago)" {
			t.Errorf("%s: exec an hour after: %+v", when, c)
		}
		if c := got["ooha-gate-run-build-0hxfnb0x7x-net"]; c.Removed || !strings.HasPrefix(c.Why, "used 3h0m0s after its creator ended") {
			t.Errorf("%s: network connect: %+v", when, c)
		}
		if c := got["ooha-gate-createbuckets-1"]; !c.Removed {
			t.Errorf("%s: health check and a start before the end: %+v", when, c)
		}
	}
	check("followed")
	if !e.m.touchedAt("zz-not-a-job-one").IsZero() {
		t.Error("a container no job created was recorded")
	}
	e.m.saveTouches(true)
	e.m.lc.mu.Lock()
	e.m.lc.touched, e.m.lc.touchLoaded, e.m.lc.eventsAt = nil, false, time.Time{}
	e.m.lc.mu.Unlock()
	e.m.loadTouches()
	e.listening()
	check("after a restart")
}

// On an engine that runs as root the way by hand does not say "(not root)"
// (review F7).
func TestTheWayByHandOnARootfulEngine(t *testing.T) {
	e := leftCase(t)
	c := byName(e.m.TrimLeft(context.Background(), 0, false))["ooha-gate-run-build-0hxfnb0x7x-net"]
	if !c.Refused || strings.Contains(c.Manual, "not root") || !strings.HasPrefix(c.Manual, "as the account that runs the engine: read its pid again first") {
		t.Fatalf("%+v", c)
	}
}
