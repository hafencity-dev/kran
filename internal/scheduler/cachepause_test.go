package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The node's pause for its caches (SPEC §6.2) refuses every job but those of
// the class the node holds room for (accept.hold): the land gate's docs and
// walls jobs are never made to wait for a cache pass. On the origin the
// runtime reads unavailable to the others, with the pause's own words, and
// is placed on for a job of the class; at the node, its own admission says
// the same.
func TestACachePauseNeverRefusesAJobOfTheHeldClass(t *testing.T) {
	paused := func() proto.NodeState {
		n := macbookTemp(t0, proto.MemLevelNormal)
		n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 2, Mem: 2 * gib, For: []string{"lkland=gate"}}}
		rts := append([]proto.Runtime(nil), n.Info.Runtimes...)
		for i := range rts {
			if rts[i].Kind == proto.RuntimeContainer {
				rts[i].Available = false
				rts[i].Reason = "kran is trimming its caches on the Docker disk (they hold 23 GiB, over their budget of 15 GiB): since 14:42 container jobs wait for 2 running container jobs to end, at most until 14:57"
				rts[i].Hold = &proto.RuntimeHold{Reason: proto.RuntimeHoldCacheTrim, Since: t0, Until: t0.Add(15 * time.Minute), Used: 23 * gib, Budget: 15 * gib}
			}
		}
		n.Info.Runtimes = rts
		return n
	}
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), paused())
	gate := s.Submit(newJob("gate", "a", 2, 2*gib, 600, onNode("there"), withLabel("lkland", "gate")))
	other := s.Submit(newJob("other", "a", 2, 2*gib, 600, onNode("there")))
	if pl := placed(t, gate); pl.Runtime != proto.RuntimeContainer || pl.Node != "there" {
		t.Fatalf("the gate's job: %+v", pl)
	}
	pending(t, other)
	if r := reason(s, "other"); !strings.Contains(r, "trimming its caches") {
		t.Fatalf("a job outside the class waits with the pause's words, got %q", r)
	}

	// The node's own admission.
	st := paused()
	st.Info.Name = "there"
	ts := New(Options{Origin: "there", Now: clk.Now, Logf: t.Logf}).(*sched)
	ts.UpdateNode(st)
	if _, err := ts.Admit(newJob("d", "a", 2, 2*gib, 600), proto.RuntimeContainer); err == nil || !strings.Contains(err.Error(), "no container runtime available") {
		t.Fatalf("a job outside the class: %v, want refused for the pause", err)
	}
	if _, err := ts.Admit(newJob("g", "a", 2, 2*gib, 600, withLabel("lkland", "gate")), proto.RuntimeContainer); err != nil {
		t.Fatalf("a job of the class: %v", err)
	}

	// A runtime that is unavailable for any other reason stays so for the class.
	broken := paused()
	rts := append([]proto.Runtime(nil), broken.Info.Runtimes...)
	for i := range rts {
		if rts[i].Kind == proto.RuntimeContainer {
			rts[i].Hold = nil
			rts[i].Reason = "docker is not running"
		}
	}
	broken.Info.Runtimes = rts
	s2 := schedAt(t, clk, "here", smallOrigin(t0), broken)
	pending(t, s2.Submit(newJob("gate2", "a", 2, 2*gib, 600, onNode("there"), withLabel("lkland", "gate"))))
}

func TestCachePauseListedBesideResourceWait(t *testing.T) {
	n := macbookTemp(t0, proto.MemLevelNormal)
	for i := range n.Info.Runtimes {
		rt := &n.Info.Runtimes[i]
		if rt.Kind == proto.RuntimeContainer {
			rt.Available = false
			rt.Reason = "trimming caches"
			rt.Hold = &proto.RuntimeHold{Reason: proto.RuntimeHoldCacheTrim, Since: t0, Until: t0.Add(5 * time.Minute)}
		}
	}
	s := schedAt(t, &fakeClock{t0}, "here", smallOrigin(t0), n)
	pending(t, s.Submit(newJob("waiting", "owner", 2, 4*gib, 60)))
	if r := reason(s, "waiting"); !strings.Contains(r, "trimming caches") || !strings.Contains(r, "here") {
		t.Fatalf("missing cache pause or resource reason: %q", r)
	}
}
