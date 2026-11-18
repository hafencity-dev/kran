package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// heldInRuntime: on "there" a job of 30 GiB fills the runtime (it uses all
// of it, so nothing of it is pending) and a job of 20 GiB has starved for
// room in the runtime and holds the node. 4 GiB are free inside the
// runtime, so the held job will take 4 GiB of the host's live memory when
// it starts; the host has 6 GiB of live room now.
func heldInRuntime(t *testing.T) (*sched, *fakeClock, Ticket) {
	t.Helper()
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), vmHost(t0))
	placed(t, s.Submit(newJob("fill", "a", 2, 30*gib, 3600, onNode("there"))))
	s.UpdateJobUsage("fill", proto.Resources{CPUs: 2, Mem: 30 * gib})
	big := s.Submit(newJob("big", "b", 2, 20*gib, 600, onNode("there")))
	pending(t, big)
	clk.Advance(3 * time.Minute)
	n := vmHost(clk.Now())
	n.Metrics.MemAvailable = 14 * gib // 6 GiB over the reserve
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.1, MemAvailable: 10 * gib}
	inside(&n, 40*gib, 9*gib, 4*gib)
	s.UpdateNode(n)
	s.UpdateNode(origin(clk.Now()))
	s.Tick(clk.Now())
	pending(t, big)
	if r := reason(s, "big"); !strings.Contains(r, "there's Linux VM has") || !strings.Contains(r, "next in line on there") {
		t.Fatalf("the job is not holding there for room in its runtime: %q", r)
	}
	return s, clk, big
}

// fillEnds releases the job that fills the runtime and reports the node as
// it then reads: the runtime has its room back (most of it still held as
// cache, 4 GiB free), the host's available memory is what it was.
func fillEnds(s *sched, clk *fakeClock) {
	s.Release("fill", nil)
	n := vmHost(clk.Now())
	n.Metrics.MemAvailable = 14 * gib
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.1, MemAvailable: 39 * gib}
	inside(&n, 40*gib, 38*gib, 4*gib)
	s.UpdateNode(n)
}

// A job may pass a held one only into room the held job does not need.
// A held job in a runtime with memory of its own needs its charge of the
// host's live memory, not its whole size: the room beside it on the host
// is the host's live room less that charge, and jobs that end in the
// runtime give the host's live memory nothing back.
func TestBackfillKeepsHostRoomOfAJobHeldInRuntime(t *testing.T) {
	anyOS := withReq(func(r *proto.Requirements) { r.Node, r.OS = "there", proto.OSAny })
	// 6 GiB for two hours, natively or in the runtime: it fits now, it does
	// not end before the held job can start, and it would leave the host
	// less than the 4 GiB the held job takes there.
	s, clk, big := heldInRuntime(t)
	pending(t, s.Submit(newJob("long", "c", 2, 6*gib, 7200, anyOS)))
	if r := reason(s, "long"); !strings.Contains(r, "held for a job that has waited longer") {
		t.Errorf("reason %q", r)
	}
	// The held job starts when the runtime has room.
	fillEnds(s, clk)
	if pl := placed(t, big); pl.Runtime != proto.RuntimeContainer {
		t.Errorf("%+v", pl)
	}

	// 2 GiB for two hours on the host leaves the held job its 4 GiB: it passes.
	s, clk, big = heldInRuntime(t)
	if pl := placed(t, s.Submit(newJob("beside", "c", 2, 2*gib, 7200, anyOS))); pl.Node != "there" || pl.Runtime != proto.RuntimeNative {
		t.Errorf("%+v", pl)
	}
	s.UpdateJobUsage("beside", proto.Resources{CPUs: 2, Mem: 2 * gib})
	pending(t, big)
	fillEnds(s, clk)
	if pl := placed(t, big); pl.Runtime != proto.RuntimeContainer {
		t.Errorf("the held job did not start after a job passed beside it: %+v", pl)
	}
}

// A job that ends before the held job can start passes, also in the runtime.
func TestBackfillShortJobPassesAJobHeldInRuntime(t *testing.T) {
	s, _, big := heldInRuntime(t)
	if pl := placed(t, s.Submit(newJob("short", "c", 2, 4*gib, 60, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
		t.Errorf("%+v", pl)
	}
	pending(t, big)
}
