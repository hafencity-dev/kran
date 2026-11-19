package scheduler

import (
	"errors"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Room a machine holds back for a class of jobs (SPEC §6.12).

func withLabel(k, v string) jobOpt {
	return func(j *proto.Job) {
		if j.Spec.Labels == nil {
			j.Spec.Labels = map[string]string{}
		}
		j.Spec.Labels[k] = v
	}
}

func remoteOnly() jobOpt {
	return withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote })
}

// holding: devmac (16 CPUs, 31 GiB in its Linux VM) holds 12 CPUs and
// 10 GiB for jobs labelled class=ci.
func holding(t *testing.T) (*sched, *fakeClock) {
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 12, Mem: 10 * gib, For: []string{"class=ci"}}}
	return newTestSched(t, clk, self(gx10(t0)), dm), clk
}

// TestHeldRoomKeepsRoomForTheClass: jobs outside the class fill devmac only
// while 12 CPUs and 10 GiB stay free after them (CPUs counted with the
// scheduler's overcommit of 1.25: 16 CPUs admit 20); the next one waits
// and says why, and a job of the class still starts at once.
func TestHeldRoomKeepsRoomForTheClass(t *testing.T) {
	s, _ := holding(t)
	a := placed(t, s.Submit(newJob("a", "x", 6, 2*gib, 600, remoteOnly())))
	if a.Node != "devmac" {
		t.Fatalf("a on %s", a.Node)
	}
	b := s.Submit(newJob("b", "y", 3, 2*gib, 600, remoteOnly()))
	pending(t, b)
	if r := reason(s, "b"); !strings.Contains(r, "but holds 12 CPUs and 10.0 GiB back for jobs with class=ci") {
		t.Fatalf("b's reason: %q", r)
	}
	c := placed(t, s.Submit(newJob("c", "z", 12, 10*gib, 600, remoteOnly(), withLabel("class", "ci"))))
	if c.Node != "devmac" {
		t.Fatalf("the class's job on %s", c.Node)
	}
}

// TestHeldRoomMatchingJobUsesTheWholeMachine: a job of the class may take
// everything, held room included.
func TestHeldRoomMatchingJobUsesTheWholeMachine(t *testing.T) {
	s, _ := holding(t)
	pl := placed(t, s.Submit(newJob("big", "x", 16, 24*gib, 600, remoteOnly(), withLabel("class", "ci"))))
	if pl.Node != "devmac" || pl.Alloc.CPUs != 16 {
		t.Fatalf("placed %+v", pl)
	}
	// The same job outside the class does not fit there.
	pending(t, s.Submit(newJob("other", "y", 16, 24*gib, 600, remoteOnly())))
}

// TestHeldRoomInAdmission: the machine's own admission counts the hold too,
// whatever the origin's scheduler decided: a job outside the class that
// would eat into the held room is refused as busy; one of the class is
// admitted.
func TestHeldRoomInAdmission(t *testing.T) {
	clk := &fakeClock{t: t0}
	dm := self(devmac(t0))
	dm.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 12, Mem: 10 * gib, For: []string{"class=ci"}}}
	s := New(Options{Origin: "devmac", Now: clk.Now, Logf: t.Logf}).(*sched)
	s.UpdateNode(dm)
	_, err := s.Admit(newJob("guest", "x", 8, 2*gib, 600), proto.RuntimeContainer)
	var ae *AdmitError
	if err == nil || !errors.As(err, &ae) || ae.Code != "busy" || !strings.Contains(ae.Reason, "but it holds 12 CPUs and 10.0 GiB back for jobs with class=ci") {
		t.Fatalf("outside the class: %v", err)
	}
	if _, err := s.Admit(newJob("ci", "x", 8, 2*gib, 600, withLabel("class", "ci")), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class: %v", err)
	}
	if _, err := s.Admit(newJob("small", "y", 1, gib, 600), proto.RuntimeContainer); err == nil {
		t.Fatal("a small job outside the class fits only while 12 CPUs stay free: 16 - 8 - 1 < 12")
	}
}

// TestHeldRoomNeverRunsAnOversizeJobAloneOnIt: a job larger than any machine
// runs alone on the largest, never on one that holds room back from it.
func TestHeldRoomNeverRunsAnOversizeJobAloneOnIt(t *testing.T) {
	s, _ := holding(t)
	tk := s.Submit(newJob("huge", "x", 4, 200*gib, 600, remoteOnly()))
	pending(t, tk)
	if r := reason(s, "huge"); !strings.Contains(r, "devmac holds 12 CPUs and 10.0 GiB back for jobs with class=ci, so it cannot run alone there") {
		t.Fatalf("reason: %q", r)
	}
}
