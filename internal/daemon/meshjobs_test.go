package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Every machine shows the running and waiting jobs of the machines it
// links directly, each as its origin shows it, read only (SPEC §6.10).

// originWithJobs starts c with one running job ("sleep 30", placed here)
// and one that waits ("sleep 31": the scheduler keeps it with a reason).
// It returns c's IDs of both.
func originWithJobs(t *testing.T, ctx context.Context, cn *testNode) (running, waiting string) {
	t.Helper()
	cn.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		if strings.Contains(strings.Join(job.Spec.Argv, " "), "sleep 31") {
			return scheduler.Placement{}, "waiting: no room for this test", false
		}
		return alwaysLocal(job, nodes, rejected)
	}
	cn.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	go runCLI(ctx, cn.sock(), shSpec(ws, "sleep 30"), cliOpts{})
	go runCLI(ctx, cn.sock(), shSpec(ws, "sleep 31"), cliOpts{})
	waitFor(t, 10*time.Second, "c's two jobs", func() bool {
		running, waiting = "", ""
		for _, j := range cn.daemon().State().Jobs {
			switch {
			case j.State == proto.JobRunning:
				running = j.Spec.ID
			case j.State == proto.JobQueued:
				waiting = j.Spec.ID
			}
		}
		return running != "" && waiting != ""
	})
	return running, waiting
}

func meshJobOf(n *testNode, id string) (proto.MeshJob, bool) {
	for _, j := range n.daemon().State().MeshJobs {
		if j.Spec.ID == id {
			return j, true
		}
	}
	return proto.MeshJob{}, false
}

// TestMeshJobsShowEachOriginsJobs: a shows c's running and waiting jobs
// with c as their origin, where they run, why one waits and its place in
// c's queue, the command as c shows it and no environment; a's own jobs
// and its scheduler never contain them, and a cannot cancel one.
func TestMeshJobsShowEachOriginsJobs(t *testing.T) {
	c := newCluster(t, "a", "c")
	a, cn := c.nodes["a"], c.nodes["c"]
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	a.start()
	run, wait := originWithJobs(t, ctx, cn)
	waitLinked(c, "a", "c")

	var r, w proto.MeshJob
	waitFor(t, 10*time.Second, "a shows c's jobs", func() bool {
		var ok1, ok2 bool
		r, ok1 = meshJobOf(a, run)
		w, ok2 = meshJobOf(a, wait)
		return ok1 && ok2 && r.State == proto.JobRunning && w.State == proto.JobQueued
	})
	if r.Origin != "c" || r.Node == "" || r.Stale || r.SeenAt.IsZero() || r.Spec.Argv[2] != "sleep 30" || r.Spec.Env != nil {
		t.Fatalf("c's running job at a: %+v", r)
	}
	if w.Origin != "c" || w.Reason != "waiting: no room for this test" || w.QueuePos != 1 || w.Stale {
		t.Fatalf("c's waiting job at a: origin %q reason %q pos %d stale %v", w.Origin, w.Reason, w.QueuePos, w.Stale)
	}
	// Shown only: not among a's own jobs, unknown to a's scheduler.
	for _, j := range a.daemon().State().Jobs {
		if j.Spec.ID == run || j.Spec.ID == wait {
			t.Fatalf("c's job %s is among a's own jobs", j.Spec.ID)
		}
	}
	snap := a.sched.Snapshot()
	for _, id := range snap.Queue {
		if id == run || id == wait {
			t.Fatalf("a's scheduler queues c's job %s", id)
		}
	}
	if _, ok := snap.Placements[run]; ok {
		t.Fatalf("a's scheduler holds c's running job")
	}
	// a's own view never lists c's jobs twice, nor a's own among them.
	if n := len(a.daemon().State().MeshJobs); n != 2 {
		t.Fatalf("a shows %d jobs of other origins, want 2", n)
	}
	if n := len(cn.daemon().State().MeshJobs); n != 0 {
		t.Fatalf("c shows %d jobs of other origins; a has none", n)
	}
	// No action from a on c's job.
	cl, err := client.DialSocket(ctx, a.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if err := cl.Cancel(ctx, run); err == nil {
		t.Fatal("a canceled c's job")
	}
	if j, _ := cn.daemon().jobs.find(run); j.State != proto.JobRunning {
		t.Fatalf("c's job after a's cancel: %s", j.State)
	}
}

// TestMeshJobsOlderPeerAddsNone: a peer that does not know mesh.jobs
// (an older kran) adds no job; its machines still show.
func TestMeshJobsOlderPeerAddsNone(t *testing.T) {
	c := newCluster(t, "a", "c")
	a, cn := c.nodes["a"], c.nodes["c"]
	cn.methodsOff = map[string]bool{proto.PeerMeshJobs: true}
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	a.start()
	originWithJobs(t, ctx, cn)
	waitLinked(c, "a", "c")
	// Enough rounds to have asked c several times.
	time.Sleep(5 * a.timing.MeshEvery)
	if js := a.daemon().State().MeshJobs; len(js) != 0 {
		t.Fatalf("a shows %d jobs of an older c: %+v", len(js), js)
	}
	if v := viewOf(a, "c"); v.Status != proto.NodeOnline {
		t.Fatalf("c at a: %+v", v)
	}
}

// TestMeshJobsOfAStoppedOriginGoStaleThenAway: once c stops answering, a
// shows its jobs stale, with the time of c's last answer; after
// proto.MeshJobsKeep (an injected clock: the mesh view's skew) they are
// left out.
func TestMeshJobsOfAStoppedOriginGoStaleThenAway(t *testing.T) {
	c := newCluster(t, "a", "c")
	a, cn := c.nodes["a"], c.nodes["c"]
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	a.start()
	run, _ := originWithJobs(t, ctx, cn)
	waitLinked(c, "a", "c")
	waitFor(t, 10*time.Second, "a shows c's running job live", func() bool {
		j, ok := meshJobOf(a, run)
		return ok && !j.Stale
	})
	cn.stop()
	var j proto.MeshJob
	waitFor(t, 10*time.Second, "a shows c's job stale", func() bool {
		var ok bool
		j, ok = meshJobOf(a, run)
		return ok && j.Stale
	})
	if j.SeenAt.IsZero() || j.Origin != "c" || j.State != proto.JobRunning {
		t.Fatalf("stale job: %+v", j)
	}
	// Still within MeshJobsKeep: shown.
	if _, ok := meshJobOf(a, run); !ok {
		t.Fatal("dropped before MeshJobsKeep")
	}
	a.daemon().mesh.skew.Store(int64(proto.MeshJobsKeep + time.Second))
	waitFor(t, 10*time.Second, "a leaves c's jobs out", func() bool {
		return len(a.daemon().State().MeshJobs) == 0
	})
}
