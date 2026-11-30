package scheduler

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// accept.hold.prefer_elsewhere (SPEC §6.12): while a job of the hold's
// class runs on a node, a job outside the class goes to another node where
// it fits as well; it still lands on that node when it fits nowhere else,
// and nothing changes while no job of the class runs there or with the
// key off.

func preferElsewhereEnv(t *testing.T, prefer, classRuns bool) *sched {
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 2, Mem: 2 * gib, For: []string{"class=ci"}, PreferElsewhere: prefer}}
	s := schedAt(t, clk, "here", origin(t0), dm, linuxPeer(t0))
	if classRuns {
		gate := placed(t, s.Submit(newJob("gate", "g", 6, 6*gib, 1200, classJob(), withReq(func(r *proto.Requirements) { r.Node = "devmac" }))))
		if gate.Node != "devmac" {
			t.Fatalf("the class's job on %s", gate.Node)
		}
	}
	return s
}

func TestPreferElsewherePlacesOutsideJobsOnAnotherNode(t *testing.T) {
	for _, c := range []struct {
		name             string
		prefer, classRun bool
		want             string
	}{
		{"off, class runs", false, true, "devmac"},
		{"on, no class job", true, false, "devmac"},
		{"on, class runs", true, true, "there"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := preferElsewhereEnv(t, c.prefer, c.classRun)
			pl := placed(t, s.Submit(newJob("o1", "x", 2, 2*gib, 600, remoteOnly())))
			if pl.Node != c.want {
				t.Fatalf("o1 on %s, want %s (%s)", pl.Node, c.want, pl.Reason)
			}
		})
	}
}

// A job of the class is not sent away, and an outside job that fits only
// on the preferring node still lands there (never a refusal).
func TestPreferElsewhereIsNeverARefusal(t *testing.T) {
	s := preferElsewhereEnv(t, true, true)
	if pl := placed(t, s.Submit(newJob("ci2", "g", 2, 2*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("a second class job on %s, want devmac", pl.Node)
	}
	// Fill the other node.
	fill := placed(t, s.Submit(newJob("fill", "f", 20, 40*gib, 3600, withReq(func(r *proto.Requirements) { r.Node = "there" }))))
	if fill.Node != "there" {
		t.Fatalf("fill on %s", fill.Node)
	}
	if pl := placed(t, s.Submit(newJob("o2", "x", 2, 2*gib, 600, remoteOnly()))); pl.Node != "devmac" {
		t.Fatalf("o2 fits only on devmac, placed on %s", pl.Node)
	}
}

// Another origin's class job, as the node reports it (HoldInUse), counts
// the same: the walls job is placed by the gate's machine, the other
// sessions' jobs may come from anywhere.
func TestPreferElsewhereSeesAnotherOriginsClassJob(t *testing.T) {
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 2, Mem: 2 * gib, For: []string{"class=ci"}, PreferElsewhere: true}}
	dm.Allocated = proto.Resources{CPUs: 6, Mem: 6 * gib}
	dm.AllocatedJobs, dm.Running = []string{"theirs"}, 1
	dm.HoldInUse = &proto.Resources{CPUs: 6, Mem: 6 * gib}
	s := schedAt(t, clk, "here", origin(t0), dm, linuxPeer(t0))
	if pl := placed(t, s.Submit(newJob("o1", "x", 2, 2*gib, 600, remoteOnly()))); pl.Node != "there" {
		t.Fatalf("o1 on %s, want there", pl.Node)
	}
}
