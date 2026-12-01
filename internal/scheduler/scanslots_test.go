package scheduler

import (
	"errors"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// scanSched has two scan slots, an origin without room (every job goes to
// devmac) and a fake clock.
func scanSched(t *testing.T, clk *fakeClock) *sched {
	t.Helper()
	full := self(gx10(t0))
	full.Metrics.MemAvailable = 9 * gib
	s := New(Options{Origin: "gx10", Now: clk.Now, Logf: t.Logf, ScanSlots: 2}).(*sched)
	s.UpdateNode(full)
	s.UpdateNode(devmac(t0))
	return s
}

func treeJob(id, tree string, opts ...jobOpt) *proto.Job {
	return newJob(id, "x", 1, 2*gib, 600, append([]jobOpt{inTree(tree)}, opts...)...)
}

func booked(s *sched, node string) []string { return s.Snapshot().Jobs[node] }

func TestAJobWaitingForAScanSlotIsNotBooked(t *testing.T) {
	clk := &fakeClock{t0}
	s := scanSched(t, clk)
	placed(t, s.Submit(treeJob("a", "/w/a")))
	placed(t, s.Submit(treeJob("b", "/w/b")))
	c := s.Submit(treeJob("c", "/w/c"))
	pending(t, c)
	if r := reason(s, "c"); !strings.Contains(r, "as many working trees as it scans at once (2)") {
		t.Fatalf("reason %q", r)
	}
	if got := booked(s, "devmac"); len(got) != 2 || s.Snapshot().Allocated["devmac"].Mem != 4*gib {
		t.Fatalf("booked %v (%v): the waiting job must not be", got, s.Snapshot().Allocated["devmac"])
	}
	s.Scanned("a")
	if pl := placed(t, c); pl.Node != "devmac" {
		t.Fatalf("%+v", pl)
	}
	if got := booked(s, "devmac"); len(got) != 3 {
		t.Fatalf("booked %v", got)
	}
}

// While a tree's first scan runs, further jobs of it are placed (they share
// the next scan); once only those are left, no more join, so the slot passes
// on.
func TestJobsOfATreeJoinOnlyWhileItsFirstScanRuns(t *testing.T) {
	clk := &fakeClock{t0}
	s := scanSched(t, clk)
	placed(t, s.Submit(treeJob("a1", "/w/a")))
	placed(t, s.Submit(treeJob("b1", "/w/b")))
	placed(t, s.Submit(treeJob("a2", "/w/a")))
	c := s.Submit(treeJob("c1", "/w/c"))
	pending(t, c)
	s.Scanned("a1") // a2 still waits for its scan: the tree keeps its slot
	pending(t, c)
	a3 := s.Submit(treeJob("a3", "/w/a"))
	pending(t, a3)
	if r := reason(s, "a3"); !strings.Contains(r, "scanning this working tree") {
		t.Fatalf("reason %q", r)
	}
	s.Scanned("a2")
	placed(t, c) // it waited longest: the free slot is its
	pending(t, a3)
	s.Scanned("b1")
	placed(t, a3)
}

// Includes and excludes make it another scan.
func TestAnotherSyncSelectionIsAnotherTree(t *testing.T) {
	clk := &fakeClock{t0}
	s := scanSched(t, clk)
	placed(t, s.Submit(treeJob("a", "/w/a")))
	placed(t, s.Submit(treeJob("b", "/w/b")))
	pending(t, s.Submit(treeJob("a-more", "/w/a", func(j *proto.Job) { j.Spec.SyncInclude = []string{"out"} })))
}

// A placement that ends without Scanned (its scan failed, it was canceled)
// frees its turn, and one never reported stops counting after the lease.
func TestAScanTurnIsFreedByTheEndOfAPlacementAndByTheLease(t *testing.T) {
	clk := &fakeClock{t0}
	s := scanSched(t, clk)
	placed(t, s.Submit(treeJob("a", "/w/a")))
	placed(t, s.Submit(treeJob("b", "/w/b")))
	c, d, e := s.Submit(treeJob("c", "/w/c")), s.Submit(treeJob("d", "/w/d")), s.Submit(treeJob("e", "/w/e"))
	pending(t, c)
	s.Release("a", nil)
	placed(t, c)
	pending(t, d)
	s.Reject("b", "devmac", &TreeError{Root: "/w/b", Err: errors.New("scan workspace: broken")})
	placed(t, d)
	pending(t, e)
	clk.Advance(defaultScanLease)
	s.UpdateNode(devmac(clk.Now()))
	placed(t, e)
}

// The bound is on scans: a job that runs here is neither held back nor
// takes a turn, and a job for another node waits rather than run here.
func TestScanSlotsNeverMoveAJobHere(t *testing.T) {
	clk := &fakeClock{t0}
	s := scanSched(t, clk)
	placed(t, s.Submit(treeJob("a", "/w/a")))
	placed(t, s.Submit(treeJob("b", "/w/b")))
	s.UpdateNode(self(gx10(t0))) // room here now
	if pl := placed(t, s.Submit(treeJob("here", "/w/c", withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal })))); !pl.Local {
		t.Fatalf("%+v", pl)
	}
	slow := self(gx10(t0))
	slow.Info.SingleCoreScore = 100 // far slower than devmac: offload
	s.UpdateNode(slow)
	remote := s.Submit(newJob("far", "x", 1, 2*gib, 3600, inTree("/w/d")))
	pending(t, remote)
	s.Scanned("a")
	if pl := placed(t, remote); pl.Local {
		t.Fatalf("%+v", pl)
	}
}

// A job larger than any node runs alone on the largest only in its turn.
func TestAnOversizeJobWaitsForItsScanTurn(t *testing.T) {
	clk := &fakeClock{t0}
	small := self(gx10(t0))
	small.Info.MemTotal = 16 * gib
	small.Info.Runtimes = []proto.Runtime{{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 20, Mem: 16 * gib, Available: true}}
	small.Metrics.MemAvailable = 9 * gib
	big := gx10(t0)
	big.Info.Name = "big"
	other := devmac(t0)
	s := New(Options{Origin: "gx10", Now: clk.Now, Logf: t.Logf, ScanSlots: 1}).(*sched)
	for _, n := range []proto.NodeState{small, big, other} {
		s.UpdateNode(n)
	}
	placed(t, s.Submit(treeJob("a", "/w/a", onNode("devmac"))))
	huge := s.Submit(newJob("huge", "x", 1, 500*gib, 600, inTree("/w/b")))
	pending(t, huge)
	if r := reason(s, "huge"); !strings.Contains(r, "scans at once (1)") {
		t.Fatalf("reason %q", r)
	}
	s.Scanned("a")
	if pl := placed(t, huge); pl.Node != "big" {
		t.Fatalf("%+v", pl)
	}
}

func TestNoScanBoundByDefault(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, devmac(t0))
	for _, id := range []string{"a", "b", "c", "d"} {
		placed(t, s.Submit(treeJob(id, "/w/"+id, onNode("devmac"))))
	}
	s.Scanned("a")
	s.Scanned("unknown")
}
