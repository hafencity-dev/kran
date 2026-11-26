package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status lists the jobs of directly linked machines after this
// machine's own, each marked "of <origin>", a stale one with the time its
// origin last answered (SPEC §6.10).
func TestStatusMarksJobsOfOtherOrigins(t *testing.T) {
	now := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
	job := func(id, origin string, s proto.JobState) proto.Job {
		return proto.Job{Spec: proto.JobSpec{ID: id, Argv: []string{"go", "test", "./..."}}, State: s, Origin: origin, Node: "box", QueuedAt: now.Add(-time.Minute)}
	}
	own := job("own1", "here", proto.JobRunning)
	far := job("far1", "there", proto.JobQueued)
	far.Reason = "waiting: no room"
	old := job("old1", "there", proto.JobRunning)
	st := &proto.State{Self: "here",
		Nodes:        []proto.NodeState{{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline}},
		Jobs:         []proto.Job{own},
		MeshJobs:     []proto.MeshJob{{Job: far, SeenAt: now}, {Job: old, Stale: true, SeenAt: now.Add(-20 * time.Second)}},
		MeshJobsMore: map[string]int{"there": 3},
	}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, now)
	got := out.String()
	for _, want := range []string{"own1 ", "far1 of there", "waiting: no room", "old1 of there", "as there showed it at 09:59:40Z (no answer since)", "and 3 more jobs of there not shown"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "own1 of") {
		t.Fatalf("this machine's own job is marked as another's:\n%s", got)
	}
	if strings.Index(got, "own1") > strings.Index(got, "far1") {
		t.Fatalf("this machine's jobs come first:\n%s", got)
	}
}

// On a machine that sent none of them (a laptop linked only with the
// machine that submits), kran status lists every job it sees: with its
// origin, the peer it came through when it is not linked with the origin,
// and "(here)" where it runs on this machine.
func TestStatusOnAMachineThatSentNoJob(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	job := func(id, origin, node string) proto.Job {
		return proto.Job{Spec: proto.JobSpec{ID: id, Argv: []string{"go", "test", "./..."}}, State: proto.JobRunning, Origin: origin, Node: node, QueuedAt: now.Add(-time.Minute)}
	}
	st := &proto.State{Self: "laptop",
		Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "laptop"}, Self: true, Status: proto.NodeOnline}},
		MeshJobs: []proto.MeshJob{
			{Job: job("onme", "gx10", "laptop"), SeenAt: now},
			{Job: job("onpc", "gx10", "pc"), SeenAt: now},
			{Job: job("far1", "devmac", "pc"), SeenAt: now, Via: "gx10"},
		},
	}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, now)
	got := out.String()
	for _, want := range []string{"onme of gx10", "laptop (here)", "onpc of gx10", "far1 of devmac (through gx10)"} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "pc (here)") {
		t.Fatalf("a job elsewhere is marked here:\n%s", got)
	}
}
