package scheduler

import (
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// While a job of a node's hold class is booked there, the CPUs the jobs on
// it asked for together stay at most 2 × the CPUs kran may use (SPEC §6.3,
// §6.12), whatever its ask_limit (3 × by default); it is 3 × again once the
// class's job ended. The node: 16 CPUs less a 3-CPU reserve (13 usable),
// holding 10 CPUs for class=ci, ask limit 39. Other origins' jobs there
// asked for 20 CPUs and book 2. A class job asks 10; beside it an outside
// job of 1 CPU fits the bookings (2 + 10 + 1 = 13) and the held room (all
// of it booked by the class) but not the asks (31 > 26).
func TestAsksBesideARunningClassJob(t *testing.T) {
	node := func(limit float64) proto.NodeState {
		n := lender(t0)
		n.Info.CPUs, n.Info.PerfCPUs, n.Info.Runtimes[0].CPUs = 16, 16, 16
		n.Reserve = proto.Resources{CPUs: 3, Mem: 4 * gib}
		n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 10, Mem: 4 * gib, For: []string{"class=ci"}}}
		n.AskLimit = &proto.Resources{CPUs: limit, Mem: 1 << 50}
		n.Allocated = proto.Resources{CPUs: 20, Mem: 8 * gib}
		n.Booked = &proto.Resources{CPUs: 2, Mem: 8 * gib}
		n.AllocatedJobs = []string{"f1"}
		n.Running = 1
		return n
	}
	for _, tc := range []struct {
		name  string
		limit float64 // the ask_limit the node says while the class job runs
	}{
		{"the node says 3 × (an older rule, or the scheduler's own view)", 39},
		{"the node says 2 × itself (this version, while a class job runs)", 26},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := schedAt(t, clk, "here", smallOrigin(t0), node(39))
			bound := func() (float64, bool) {
				s.mu.Lock()
				defer s.mu.Unlock()
				v := s.view("there", clk.Now())
				return v.host.askCapCPU, v.host.askCapBesideClass
			}
			if b, beside := bound(); b != 39 || beside {
				t.Fatalf("no class job: the bound is %g (beside a class job: %v), want 39", b, beside)
			}
			placed(t, s.Submit(newJob("c", "z", 10, 2*gib, 3600, onNode("there"), classJob())))
			s.UpdateNode(node(tc.limit))
			if b, beside := bound(); b != 26 || !beside {
				t.Fatalf("a class job runs: the bound is %g (beside a class job: %v), want 26", b, beside)
			}
			o := s.Submit(newJob("o", "y", 1, gib, 600, onNode("there"), rerunnable()))
			pending(t, o)
			if r := reason(s, "o"); !strings.Contains(r, "asked for 30 CPUs") || !strings.Contains(r, "of the 26 CPUs") || !strings.Contains(r, "2 × its CPUs while a job of its hold class runs there") {
				t.Fatalf("reason %q", r)
			}
			s.Release("c", nil)
			s.UpdateNode(node(39))
			if b, beside := bound(); b != 39 || beside {
				t.Fatalf("the class job ended: the bound is %g (beside a class job: %v), want 39 again", b, beside)
			}
		})
	}
}

// A node without a hold, or one that says no ask limit (older), is not
// bounded by it.
func TestAsksBesideClassOnlyWhereTheNodeHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(n *proto.NodeState)
		want float64
	}{
		{"no hold", func(n *proto.NodeState) { n.AcceptRule = nil }, 42},
		{"no ask limit (older)", func(n *proto.NodeState) { n.AskLimit = nil }, unboundedAsks},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			n := lender(t0)
			n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 10, Mem: 4 * gib, For: []string{"class=ci"}}}
			n.AskLimit = &proto.Resources{CPUs: 42, Mem: 1 << 50}
			tc.mut(&n)
			s := schedAt(t, clk, "here", smallOrigin(t0), n)
			placed(t, s.Submit(newJob("c", "z", 8, 2*gib, 3600, onNode("there"), classJob())))
			s.mu.Lock()
			v := s.view("there", clk.Now())
			s.mu.Unlock()
			if v.host.askCapCPU != tc.want || v.host.askCapBesideClass {
				t.Fatalf("bound %g (beside %v), want %g", v.host.askCapCPU, v.host.askCapBesideClass, tc.want)
			}
		})
	}
}
