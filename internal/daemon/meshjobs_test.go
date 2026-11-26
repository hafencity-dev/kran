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

// originWithJobsOn is originWithJobs with the running job placed on the
// linked machine target instead of the origin itself.
func originWithJobsOn(t *testing.T, ctx context.Context, cn *testNode, target string) (running, waiting string) {
	t.Helper()
	remote := preferRemote(target)
	cn.place = func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		if strings.Contains(strings.Join(job.Spec.Argv, " "), "sleep 31") {
			return scheduler.Placement{}, "waiting: no room for this test", false
		}
		if n, ok := nodes[target]; !ok || n.Status != proto.NodeOnline {
			return scheduler.Placement{}, "waiting: " + target + " is not online", false
		}
		return remote(job, nodes, rejected)
	}
	cn.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	go runCLI(ctx, cn.sock(), shSpec(ws, "sleep 30"), cliOpts{})
	go runCLI(ctx, cn.sock(), shSpec(ws, "sleep 31"), cliOpts{})
	waitFor(t, 10*time.Second, cn.name+"'s two jobs, one running on "+target, func() bool {
		running, waiting = "", ""
		for _, j := range cn.daemon().State().Jobs {
			switch {
			case j.State == proto.JobRunning && j.Node == target:
				running = j.Spec.ID
			case j.State == proto.JobQueued:
				waiting = j.Spec.ID
			}
		}
		return running != "" && waiting != ""
	})
	return running, waiting
}

func meshJobsWithID(n *testNode, id string) []proto.MeshJob {
	var out []proto.MeshJob
	for _, j := range n.daemon().State().MeshJobs {
		if j.Spec.ID == id {
			out = append(out, j)
		}
	}
	return out
}

// TestMeshJobsAJobPlacedElsewhereShowsOnEveryMachine: a job submitted on a
// and running on b shows on c (a third machine, linked with both) with a
// as its origin and b as where it runs, once, from a's own answer; b, the
// machine it runs on, shows it the same way.
func TestMeshJobsAJobPlacedElsewhereShowsOnEveryMachine(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	an, bn, cn := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	startAll(c, "b", "c")
	run, wait := originWithJobsOn(t, ctx, an, "b")
	waitLinked(c, "a", "b", "c")
	for _, viewer := range []*testNode{cn, bn} {
		var r, w []proto.MeshJob
		// Until a has answered c itself, c may show them through b.
		waitFor(t, 10*time.Second, viewer.name+" shows a's jobs from a", func() bool {
			r, w = meshJobsWithID(viewer, run), meshJobsWithID(viewer, wait)
			return len(r) > 0 && len(w) > 0 && r[0].State == proto.JobRunning && r[0].Via == "" && w[0].Via == ""
		})
		if len(r) != 1 || len(w) != 1 {
			t.Fatalf("%s shows a's running job %d times and the waiting one %d times", viewer.name, len(r), len(w))
		}
		if r[0].Origin != "a" || r[0].Node != "b" || r[0].Via != "" || r[0].Stale || r[0].Spec.Argv[2] != "sleep 30" {
			t.Fatalf("a's running job at %s: origin %q node %q via %q stale %v", viewer.name, r[0].Origin, r[0].Node, r[0].Via, r[0].Stale)
		}
		if w[0].Origin != "a" || w[0].Reason != "waiting: no room for this test" || w[0].Via != "" {
			t.Fatalf("a's waiting job at %s: %+v", viewer.name, w[0])
		}
	}
	// b passes a's jobs on to c, never back to a (a has them).
	waitFor(t, 10*time.Second, "b passes a's jobs on to c", func() bool {
		cn.daemon().mesh.mu.Lock()
		defer cn.daemon().mesh.mu.Unlock()
		e := cn.daemon().mesh.seen["b"]
		return e != nil && len(e.linked) == 2
	})
	time.Sleep(3 * an.timing.MeshEvery) // a has asked b since
	an.daemon().mesh.mu.Lock()
	for _, j := range an.daemon().mesh.seen["b"].linked {
		if j.Origin == "a" {
			an.daemon().mesh.mu.Unlock()
			t.Fatalf("b passed a's own job %s back to a", j.Spec.ID)
		}
	}
	an.daemon().mesh.mu.Unlock()
}

// TestMeshJobsSeenThroughAPeer: c links b only, b links a: a job submitted
// on a and running on b shows on c with a as its origin, b as where it
// runs and b as the machine it was seen through, as with machines (SPEC
// §6.10); d, linked only with c, sees none of a's jobs (one hop, never
// further). When a stops answering, c shows them stale, then leaves them
// out.
func TestMeshJobsSeenThroughAPeer(t *testing.T) {
	c := newCluster(t, "a", "b", "c", "d")
	linkOnly(c, [2]string{"a", "b"}, [2]string{"b", "c"}, [2]string{"c", "d"})
	an, cn, dn := c.nodes["a"], c.nodes["c"], c.nodes["d"]
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	for _, n := range []string{"b", "c", "d"} {
		c.nodes[n].start()
	}
	waitLinked(c, "b", "c")
	waitLinked(c, "c", "d")
	run, wait := originWithJobsOn(t, ctx, an, "b")
	waitLinked(c, "a", "b")
	var r, w []proto.MeshJob
	waitFor(t, 10*time.Second, "c shows a's jobs through b", func() bool {
		r, w = meshJobsWithID(cn, run), meshJobsWithID(cn, wait)
		return len(r) > 0 && len(w) > 0 && r[0].State == proto.JobRunning && !r[0].Stale
	})
	if len(r) != 1 || len(w) != 1 {
		t.Fatalf("c shows a's running job %d times and the waiting one %d times", len(r), len(w))
	}
	if r[0].Origin != "a" || r[0].Node != "b" || r[0].Via != "b" || r[0].SeenAt.IsZero() || r[0].Spec.Env != nil {
		t.Fatalf("a's running job at c: origin %q node %q via %q seen %v", r[0].Origin, r[0].Node, r[0].Via, r[0].SeenAt)
	}
	if w[0].Origin != "a" || w[0].Via != "b" || w[0].Reason != "waiting: no room for this test" || w[0].QueuePos != 1 {
		t.Fatalf("a's waiting job at c: %+v", w[0])
	}
	// Shown only: c's own jobs and its scheduler never hold them.
	for _, j := range cn.daemon().State().Jobs {
		if j.Spec.ID == run || j.Spec.ID == wait {
			t.Fatalf("a's job %s is among c's own jobs", j.Spec.ID)
		}
	}
	// One hop: d sees c directly and b through c, but no job of a.
	waitVia(t, dn, "b", "c", proto.NodeOnline, "seen through c")
	time.Sleep(5 * dn.timing.MeshEvery)
	for _, j := range dn.daemon().State().MeshJobs {
		if j.Origin == "a" {
			t.Fatalf("d shows a's job %s, two hops away: %+v", j.Spec.ID, j)
		}
	}
	// a stops answering: b shows its jobs stale and passes them on so.
	an.stop()
	waitFor(t, 10*time.Second, "c shows a's job stale", func() bool {
		r = meshJobsWithID(cn, run)
		return len(r) == 1 && r[0].Stale && r[0].Via == "b"
	})
	// Once a has not been seen for proto.MeshJobsKeep, c leaves them out
	// even while b still passes them on (b's clock has not moved: it
	// still shows them stale), and they do not come back.
	cn.daemon().mesh.skew.Store(int64(proto.MeshJobsKeep + time.Second))
	waitFor(t, 10*time.Second, "c leaves a's jobs out", func() bool {
		return len(meshJobsWithID(cn, run)) == 0 && len(meshJobsWithID(cn, wait)) == 0
	})
	time.Sleep(3 * cn.timing.MeshEvery)
	if r := meshJobsWithID(cn, run); len(r) != 0 {
		t.Fatalf("a's job is back at c: %+v", r)
	}
}

// TestMeshJobsAnOriginsOwnAnswerWinsOverAPeers: in a full mesh c shows a's
// jobs from a's own answer, never a second time through b; once a's own
// session is gone and b still passes a's jobs on, those show (through b)
// rather than a's stale copy.
func TestMeshJobsAnOriginsOwnAnswerWinsOverAPeers(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	an, cn := c.nodes["a"], c.nodes["c"]
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	startAll(c, "b", "c")
	run, _ := originWithJobsOn(t, ctx, an, "b")
	waitLinked(c, "a", "b", "c")
	waitFor(t, 10*time.Second, "c shows a's job from a", func() bool {
		r := meshJobsWithID(cn, run)
		return len(r) == 1 && r[0].Via == "" && !r[0].Stale
	})
	// Several rounds: still once, still from a.
	time.Sleep(3 * cn.timing.MeshEvery)
	if r := meshJobsWithID(cn, run); len(r) != 1 || r[0].Via != "" {
		t.Fatalf("a's job at c: %+v", r)
	}
	// c drops its link with a; b still links a.
	linkOnly(c, [2]string{"a", "b"}, [2]string{"b", "c"})
	waitFor(t, 10*time.Second, "c shows a's job through b", func() bool {
		r := meshJobsWithID(cn, run)
		return len(r) == 1 && r[0].Via == "b" && !r[0].Stale
	})
}
