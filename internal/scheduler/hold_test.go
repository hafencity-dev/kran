package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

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
// while 12 CPUs and 10 GiB stay free after them. The scheduler's CPU
// overcommit of 1.25 applies to the room beside the hold only: the 3.8
// free CPUs beside it (15.8 free in the VM) admit 4.8; the next one waits
// and says why, and a job of the class still starts at once.
func TestHeldRoomKeepsRoomForTheClass(t *testing.T) {
	s, _ := holding(t)
	a := placed(t, s.Submit(newJob("a", "x", 4, 2*gib, 600, remoteOnly())))
	if a.Node != "devmac" {
		t.Fatalf("a on %s", a.Node)
	}
	b := s.Submit(newJob("b", "y", 1, 2*gib, 600, remoteOnly()))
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
// admitted. While it runs, the hold is held only beyond its 8 CPUs: 4 more
// (SPEC §6.12), so a small job outside the class fits beside them again
// and a larger one does not.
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
	if _, err := s.Admit(newJob("larger", "y", 6, gib, 600), proto.RuntimeContainer); err == nil {
		t.Fatal("6 CPUs outside the class fit beside 4 still held: 16 - 8 = 8 free, (8 - 4) × 1.25 = 5")
	}
	if _, err := s.Admit(newJob("small", "y", 1, gib, 600), proto.RuntimeContainer); err != nil {
		t.Fatalf("1 CPU outside the class beside the 4 still held: %v", err)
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

// holdOn gives n a hold of cpus and mem for class=ci.
func holdOn(n proto.NodeState, cpus float64, mem int64) proto.NodeState {
	n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: cpus, Mem: mem, For: []string{"class=ci"}}}
	return n
}

func classJob() jobOpt { return withLabel("class", "ci") }

// TestHeldRoomOutsideJobNeverReservesTheHoldingMachine (review R2, B1):
// a job outside the class that starves never reserves a machine that
// holds room back from it, so a job of the class still starts there at
// once. devmac carries 16 CPUs of other origins' jobs.
func TestHeldRoomOutsideJobNeverReservesTheHoldingMachine(t *testing.T) {
	clk := &fakeClock{t: t0}
	dm := holdOn(devmac(t0), 12, 10*gib)
	dm.Allocated = proto.Resources{CPUs: 16, Mem: 4 * gib}
	dm.Running = 3
	dm.AllocatedJobs = []string{"f1", "f2", "f3"}
	s := newTestSched(t, clk, self(gx10(t0)), dm)
	w := s.Submit(newJob("w", "x", 5, 2*gib, 600, remoteOnly()))
	pending(t, w)
	clk.Advance(3 * time.Minute)
	s.Tick(clk.Now())
	if r := reason(s, "w"); strings.Contains(r, "next in line on devmac") {
		t.Fatalf("the outside job reserves the holding machine: %q", r)
	}
	if pl := placed(t, s.Submit(newJob("c", "z", 12, 4*gib, 600, remoteOnly(), classJob()))); pl.Node != "devmac" {
		t.Fatalf("the class's job: %+v", pl)
	}
	pending(t, w)
}

// TestHeldRoomBackfillPassesOnlyBesideTheHeldRoom: the replay of a held
// machine (heldGX10's numbers) with the class's jobs labelled and gx10
// holding 44 GiB back for them, 4 GiB beyond the 40 its two running class
// jobs booked (SPEC §6.12). A long job outside the class that would fit
// beside the waiting job (5 GiB of 6 spare) may not pass: its need counts
// the room still held (9 GiB).
func TestHeldRoomBackfillPassesOnlyBesideTheHeldRoom(t *testing.T) {
	clk := &fakeClock{t0}
	g := holdOn(self(gx10(t0)), 0, 44*gib)
	g.Metrics.MemAvailable = 64 * gib
	s := newTestSched(t, clk, g)
	local := withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal })
	placed(t, s.Submit(newJob("pre1", "b1", 3.4, 20*gib, 25*60, local, classJob())))
	placed(t, s.Submit(newJob("pre2", "b2", 3.4, 20*gib, 25*60, local, classJob())))
	head := s.Submit(newJob("pre3", "b3", 3.4, 30*gib, 25*60, local, classJob()))
	pending(t, head)
	clk.Advance(3 * time.Minute)
	s.Tick(clk.Now())
	if r := reason(s, "pre3"); !strings.Contains(r, "next in line on gx10") {
		t.Fatalf("head job is not holding gx10: %q", r)
	}
	// Without the hold this one passes (TestBackfillLongJobIntoRoomTheHeldJobDoesNotNeed).
	long := s.Submit(newJob("long-small", "a", 1, 5*gib, 3600))
	pending(t, long)
	// A job of the class of the same size still passes.
	placed(t, s.Submit(newJob("long-class", "c", 1, 5*gib, 3600, classJob())))
}

// TestHeldRoomWaitEstimateCountsTheHeldRoom: gx10 holds 16 CPUs back for
// the class and is full with a class job that ends in ~3 s. While it runs
// it uses the hold; when it ends the hold is held again (the wait
// estimate gives it back). A job outside the class would fit there then by
// its own size, but never beside the held room: it does not wait for gx10
// and goes to devmac at once (TestDeferForBetterNode waits ~5 s without
// the hold).
func TestHeldRoomWaitEstimateCountsTheHeldRoom(t *testing.T) {
	clk := &fakeClock{t0}
	d := devmac(t0)
	d.Link.BandwidthBps = 2e6
	s := newTestSched(t, clk, holdOn(self(gx10(t0)), 16, 0), d)
	placed(t, s.Submit(newJob("fill", "x", 18, gib, 3, classJob())))
	if pl := placed(t, s.Submit(newJob("j", "a", 8, 4*gib, 60))); pl.Node != "devmac" {
		t.Fatalf("%+v", pl)
	}
}

// TestHeldRoomShortJobWaitsBesideTheHeldRoom: a 3 s job stays on its own
// machine (it is too short to send); when that machine holds its memory
// back for the class, the job outside the class waits there instead of
// taking the held room, and a short job of the class starts.
func TestHeldRoomShortJobWaitsBesideTheHeldRoom(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, holdOn(self(gx10(t0)), 0, 113*gib))
	tk := s.Submit(newJob("short", "a", 1, gib, 3))
	pending(t, tk)
	if r := reason(s, "short"); !strings.Contains(r, "too short to send elsewhere") {
		t.Fatalf("reason %q", r)
	}
	placed(t, s.Submit(newJob("short-class", "b", 1, gib, 3, classJob())))
}

// TestHeldRoomRelieveKeepsSpareBesideTheHeldRoom: a busy origin sends a
// result-only check to devmac only while devmac keeps spare room after it
// (TestRelieveBusyOrigin, "busy CPUs relieve"). With 8 CPUs held back, the
// check's need (2 + 8 of 16) leaves too little: it stays here.
func TestHeldRoomRelieveKeepsSpareBesideTheHeldRoom(t *testing.T) {
	g := self(gx10(t0))
	g.Metrics.CPUBusy = 0.85
	d := holdOn(devmac(t0), 8, 0)
	d.Info.SingleCoreScore = 900
	s := newTestSched(t, &fakeClock{t0}, g, d)
	j := newJob("b", "b", 2, 2*gib, 300)
	j.Estimate.ResultOnly = true
	if pl := placed(t, s.Submit(j)); pl.Node != "gx10" || strings.Contains(pl.Reason, "relieving") {
		t.Fatalf("placed on %s: %s", pl.Node, pl.Reason)
	}
}

// TestAcceptRuleSameShapeJobsAreJudgedApart: a pass reuses a "fits
// nowhere" verdict for jobs of the same shape; jobs that an accept rule
// or a held room judges differently (labels, owner) are not of the same
// shape. gx10 is full, devmac refuses class=ci: the labelled job waits,
// an unlabelled job of the same size goes to devmac.
func TestAcceptRuleSameShapeJobsAreJudgedApart(t *testing.T) {
	clk := &fakeClock{t: t0}
	dm := devmac(t0)
	dm.AcceptRule = &proto.AcceptRule{Refuse: []string{"class=ci"}}
	s := newTestSched(t, clk, self(gx10(t0)), dm)
	placed(t, s.Submit(newJob("fill", "x", 18, gib, 3600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
	pending(t, s.Submit(newJob("ci", "a", 4, 2*gib, 600, classJob())))
	if pl := placed(t, s.Submit(newJob("plain", "a", 4, 2*gib, 600))); pl.Node != "devmac" {
		t.Fatalf("%+v", pl)
	}
}
