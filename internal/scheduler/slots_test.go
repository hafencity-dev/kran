package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Workspace slots as a bound (SPEC §6.7). "there" is a Linux peer with
// room for many jobs; its native jobs keep their slots on its disk.

const slotRepo = "repo-x" // newJob's repository for owner "x"

func slotPeer(now time.Time, slots *proto.SlotState) proto.NodeState {
	n := linuxPeer(now)
	for i := range n.Info.Runtimes {
		n.Info.Runtimes[i].SlotLoc = proto.SlotLocHost
	}
	n.Slots = slots
	return n
}

func busySlots(perRepo, busy int) *proto.SlotState {
	return &proto.SlotState{PerRepo: perRepo, Repos: []proto.RepoSlots{{Repo: slotRepo, Loc: proto.SlotLocHost, Slots: busy, Busy: busy, Max: perRepo}}}
}

// A node whose slots of the job's repository are all in use is not
// chosen: the job waits and says so; a job of another repository goes.
func TestSlotsFullNodeIsNotChosen(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), slotPeer(t0, busySlots(4, 4)))
	tk := s.Submit(newJob("j", "x", 1, gib, 600, onNode("there")))
	pending(t, tk)
	if r := reason(s, "j"); r != "waiting: all 4 workspace slots of this repository on there are in use" {
		t.Fatalf("reason %q", r)
	}
	if pl := placed(t, s.Submit(newJob("other", "y", 1, gib, 600, onNode("there")))); pl.Node != "there" {
		t.Fatalf("another repository: %+v", pl)
	}
	// A slot frees: the job goes.
	s.UpdateNode(slotPeer(t0, busySlots(4, 3)))
	if pl := placed(t, tk); pl.Node != "there" {
		t.Fatalf("%+v", pl)
	}
}

// A machine with more slots per repository takes a fifth job of it.
func TestSlotsFifthJobOnALargeMachine(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), slotPeer(t0, busySlots(10, 4)))
	if pl := placed(t, s.Submit(newJob("j5", "x", 1, gib, 600, onNode("there")))); pl.Node != "there" {
		t.Fatalf("%+v", pl)
	}
}

// Jobs this scheduler placed there count before the node's report shows
// them: four placed at once, the fifth waits.
func TestSlotsOwnPlacementsCount(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), slotPeer(t0, &proto.SlotState{PerRepo: 4}))
	for i := 0; i < 4; i++ {
		placed(t, s.Submit(newJob("j"+string(rune('0'+i)), "x", 1, gib, 600, onNode("there"))))
	}
	tk := s.Submit(newJob("j4", "x", 1, gib, 600, onNode("there")))
	pending(t, tk)
	if r := reason(s, "j4"); !strings.Contains(r, "all 4 workspace slots") {
		t.Fatalf("reason %q", r)
	}
	s.Release("j0", nil)
	placed(t, tk)
}

// An unpinned job goes to another machine with a free slot.
func TestSlotsJobGoesWhereASlotIsFree(t *testing.T) {
	clk := &fakeClock{t0}
	other := slotPeer(t0, &proto.SlotState{PerRepo: 4})
	other.Info.Name = "elsewhere"
	s := schedAt(t, clk, "here", origin(t0), slotPeer(t0, busySlots(4, 4)), other)
	if pl := placed(t, s.Submit(newJob("j", "x", 1, gib, 600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote })))); pl.Node != "elsewhere" {
		t.Fatalf("%+v", pl)
	}
}

// A node that does not report its slots (older) is not bounded by them
// here; its own wait and the requeue (daemon) handle a full one.
func TestSlotsOlderNodeIsNotCounted(t *testing.T) {
	clk := &fakeClock{t0}
	n := linuxPeer(t0)
	s := schedAt(t, clk, "here", origin(t0), n)
	for i := 0; i < 5; i++ {
		placed(t, s.Submit(newJob("j"+string(rune('0'+i)), "x", 1, gib, 600, onNode("there"))))
	}
}

// The node's own admission refuses a job whose repository's slots are all
// in use (counting what it admitted but is not syncing yet), as busy;
// its own local jobs hold no slot.
func TestSlotsAdmitRefusesWhenFull(t *testing.T) {
	clk := &fakeClock{t0}
	me := slotPeer(t0, &proto.SlotState{PerRepo: 4})
	me.Self, me.Link = true, proto.LinkInfo{}
	s := schedAt(t, clk, "there", me)
	// Its own local jobs of the repository: no slots.
	for i := 0; i < 4; i++ {
		placed(t, s.Submit(newJob("l"+string(rune('0'+i)), "x", 1, gib, 600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
	}
	for i := 0; i < 4; i++ {
		if _, err := s.Admit(newJob("g"+string(rune('0'+i)), "x", 1, gib, 600), proto.RuntimeNative); err != nil {
			t.Fatalf("guest %d: %v", i, err)
		}
	}
	_, err := s.Admit(newJob("g4", "x", 1, gib, 600), proto.RuntimeNative)
	ae, ok := err.(*AdmitError)
	if !ok || ae.Code != "busy" || ae.Reason != "there: all 4 workspace slots of this repository on there are in use" {
		t.Fatalf("fifth guest: %v", err)
	}
}

// B3 (review): one repository's full slots do not hold back a job of
// another repository with the same owner and shape in the same pass.
func TestSlotsFullRepoDoesNotHoldAnotherRepo(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), slotPeer(t0, busySlots(4, 4)))
	a := s.Submit(newJob("a", "x", 1, gib, 600, onNode("there")))
	b := newJob("b", "x", 1, gib, 600, onNode("there"))
	b.Spec.Workspace.RepoID = "repo-other"
	tb := s.Submit(b)
	pending(t, a)
	if pl := placed(t, tb); pl.Node != "there" {
		t.Fatalf("another repository's job: %+v", pl)
	}
	// The same with both queued before a pass (one pass judges both).
	s2 := schedAt(t, clk, "here", origin(t0), slotPeer(t0, busySlots(4, 4)))
	ja := newJob("a2", "x", 1, gib, 600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote }))
	jb := newJob("b2", "x", 1, gib, 600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote }))
	jb.Spec.Workspace.RepoID = "repo-other"
	ta := s2.Submit(ja)
	tb2 := s2.Submit(jb)
	pending(t, ta)
	if pl := placed(t, tb2); pl.Node != "there" {
		t.Fatalf("--remote job of another repository: %+v (reason %q)", pl, reason(s2, "b2"))
	}
}

// Measure, do not declare (SPEC §6.6): a job whose estimate is its
// measured need capped by its flag is booked at that estimate on a node
// that books by measurement, and at its flag on one that does not (older),
// whose cap would come from the booking.
func TestFlagIsACeilingOnlyWhereTheNodeSaysSo(t *testing.T) {
	for _, measured := range []bool{true, false} {
		clk := &fakeClock{t0}
		n := linuxPeer(t0)
		n.MeasuredBooking = measured
		s := schedAt(t, clk, "here", origin(t0), n)
		j := newJob("j", "x", 2, 3*gib, 600, onNode("there"), withReq(func(r *proto.Requirements) { r.CPUs, r.Mem = 8, 12*gib }))
		j.Spec.Req.Node = "there"
		pl := placed(t, s.Submit(j))
		want := proto.Resources{CPUs: 2, Mem: 3 * gib}
		if !measured {
			want = proto.Resources{CPUs: 8, Mem: 12 * gib}
		}
		if pl.Alloc != want {
			t.Errorf("measured_booking=%v: booked %+v, want %+v", measured, pl.Alloc, want)
		}
	}
}
