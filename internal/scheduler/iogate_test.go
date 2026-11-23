package scheduler

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

func ioGated(n proto.NodeState, above bool) proto.NodeState {
	n.IOGate = &proto.IOGate{Max: 50, WindowSeconds: 60, Pressure: 72, Above: above}
	return n
}

// A node whose own gate says its I/O pressure stayed above its limit for
// the window is not chosen for a new job, and the wait reason names it;
// below the limit, with no gate, or from an older node (no field) it is
// unaffected (SPEC §6.3).
func TestIOGateKeepsNewJobsOffANodeAboveItsLimit(t *testing.T) {
	cases := []struct {
		name string
		mut  func(n proto.NodeState) proto.NodeState
		want string // "" = placed on devmac
	}{
		{"above its limit", func(n proto.NodeState) proto.NodeState { return ioGated(n, true) }, "devmac: I/O pressure 72% above its 50% limit for 60 s"},
		{"gate published, not above", func(n proto.NodeState) proto.NodeState { return ioGated(n, false) }, ""},
		{"no field (older node)", func(n proto.NodeState) proto.NodeState { return n }, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := newTestSched(t, clk, self(gx10(t0)), c.mut(devmac(t0)))
			tk := s.Submit(newJob("j", "a", 1, gib, 60, withReq(func(r *proto.Requirements) { r.Node = "devmac" })))
			if c.want == "" {
				placed(t, tk)
				return
			}
			pending(t, tk)
			if r := reason(s, "j"); r != c.want {
				t.Errorf("reason\n got %q\nwant %q", r, c.want)
			}
		})
	}
}

// Without a pinned node the job goes to the node that is not gated.
func TestIOGateSendsAJobToAnotherNode(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, self(gx10(t0)), ioGated(devmac(t0), true))
	pl := placed(t, s.Submit(newJob("j", "a", 1, gib, 60)))
	if pl.Node == "devmac" {
		t.Fatalf("placed on the gated node devmac")
	}
}

// The node's own admission refuses a start while its gate is above, with
// the busy code its origins treat as "wait", and admits once it is below;
// a job it already admitted stays (SPEC §6.3).
func TestIOGateAdmitRefusesBusyAndKeepsRunningJobs(t *testing.T) {
	clk := &fakeClock{t0}
	me := self(devmac(t0))
	me.Info.Name = "there"
	s := schedAt(t, clk, "there", me)
	if _, err := s.Admit(newJob("g0", "x", 1, gib, 600), proto.RuntimeNative); err != nil {
		t.Fatalf("first guest: %v", err)
	}
	s.UpdateNode(ioGated(me, true))
	_, err := s.Admit(newJob("g1", "x", 1, gib, 600), proto.RuntimeNative)
	ae, ok := err.(*AdmitError)
	if !ok || ae.Code != "busy" || ae.Reason != "there: I/O pressure 72% above its 50% limit for 60 s" {
		t.Fatalf("second guest: %v", err)
	}
	if got := s.Snapshot().Jobs["there"]; len(got) != 1 || got[0] != "g0" {
		t.Fatalf("running guest touched: %v", got)
	}
	s.UpdateNode(ioGated(me, false))
	if _, err := s.Admit(newJob("g1", "x", 1, gib, 600), proto.RuntimeNative); err != nil {
		t.Fatalf("below the limit again: %v", err)
	}
}

// The gate does not refuse the node's hold class (its own jobs cause the
// pressure and hold the room anyway), at admission or in placement; and the
// origin's own machine never leaves its own job waiting on its own gate.
func TestIOGateExemptions(t *testing.T) {
	holdClassNode := func(n proto.NodeState) proto.NodeState { return holdOn(n, 4, 4*gib) }
	t.Run("hold class at admission", func(t *testing.T) {
		clk := &fakeClock{t0}
		me := self(holdClassNode(ioGated(devmac(t0), true)))
		me.Info.Name = "there"
		s := schedAt(t, clk, "there", me)
		if _, err := s.Admit(newJob("c1", "x", 1, gib, 600, classJob()), proto.RuntimeNative); err != nil {
			t.Fatalf("a job of the hold class was refused by the gate: %v", err)
		}
		if _, err := s.Admit(newJob("o1", "x", 1, gib, 600), proto.RuntimeNative); err == nil {
			t.Fatal("a job outside the class was admitted past the gate")
		}
	})
	t.Run("hold class in placement", func(t *testing.T) {
		clk := &fakeClock{t0}
		s := newTestSched(t, clk, self(gx10(t0)), holdClassNode(ioGated(devmac(t0), true)))
		placed(t, s.Submit(newJob("c1", "a", 1, gib, 60, classJob(), withReq(func(r *proto.Requirements) { r.Node = "devmac" }))))
	})
	t.Run("the origin's own machine", func(t *testing.T) {
		clk := &fakeClock{t0}
		s := newTestSched(t, clk, ioGated(self(gx10(t0)), true))
		placed(t, s.Submit(newJob("j", "a", 1, gib, 60)))
	})
}
