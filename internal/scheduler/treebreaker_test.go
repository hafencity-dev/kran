package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// inTree puts the job in a working tree (Workspace.Root).
func inTree(root string) jobOpt { return func(j *proto.Job) { j.Spec.Workspace.Root = root } }

// rejectThrice places the job's three twins of tree root on there and
// rejects each with err, as three failed starts in a row.
func rejectThrice(t *testing.T, s *sched, root string, err error) {
	t.Helper()
	for i := 0; i < 3; i++ {
		id := root + "-" + string(rune('a'+i))
		pl := placed(t, s.Submit(newJob(id, "x", 1, gib, 600, onNode("there"), inTree(root), withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote }))))
		if pl.Node != "there" {
			t.Fatalf("%s: %+v", id, pl)
		}
		s.Cancel(id)
		s.Reject(id, "there", err)
		s.Release(id, nil)
	}
}

// Three starts of ONE working tree that failed for the tree's own cause
// (scheduler.TreeError) do not degrade the node: a job of another tree is
// placed there at once; a job of the same tree waits there, saying so; its
// first good start there ends its back-off.
func TestTreeFailuresDoNotDegradeTheNodeForOtherTrees(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), lender(t0))
	rejectThrice(t, s, "/w/broken", &TreeError{Root: "/w/broken", Err: errors.New("scan workspace: git ls-files failed")})
	if pl := placed(t, s.Submit(newJob("other", "y", 1, gib, 600, onNode("there"), inTree("/w/good")))); pl.Node != "there" {
		t.Fatalf("another tree: %+v", pl)
	}
	tk := s.Submit(newJob("same", "x", 1, gib, 600, onNode("there"), inTree("/w/broken")))
	pending(t, tk)
	if r := reason(s, "same"); !strings.Contains(r, "3 starts of this working tree (/w/broken) failed there in a row") || !strings.Contains(r, "Z (in ") {
		t.Fatalf("reason %q", r)
	}
	clk.Advance(breakerBaseCooldown + time.Second)
	s.UpdateNode(lender(clk.Now()))
	placed(t, tk)
	s.Release("same", &proto.Usage{WallSeconds: 5})
	s.mu.Lock()
	_, open := s.treeBrk["/w/broken\x00there"]
	s.mu.Unlock()
	if open {
		t.Fatal("a good start of the tree there did not end its back-off")
	}
}

// A failure of the node's own (its executor, its runtime) degrades it for
// every tree, with the cause named; the back-off grows from 30 s; a later
// good start ends it.
func TestMachineFailuresDegradeTheNodeUntilAGoodStart(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), lender(t0))
	rejectThrice(t, s, "/w/a", errors.New("start on there: docker is gone"))
	tk := s.Submit(newJob("b1", "y", 1, gib, 600, onNode("there"), inTree("/w/b")))
	pending(t, tk)
	if r := reason(s, "b1"); !strings.Contains(r, "the machine's own (last: start on there: docker is gone)") {
		t.Fatalf("reason %q", r)
	}
	clk.Advance(breakerBaseCooldown + time.Second)
	s.UpdateNode(lender(clk.Now()))
	placed(t, tk) // the probe
	s.Release("b1", &proto.Usage{WallSeconds: 5})
	s.mu.Lock()
	fails := s.nodes["there"].brk.fails
	s.mu.Unlock()
	if fails != 0 {
		t.Fatalf("after a good start the breaker counts %d failures", fails)
	}
}

// A job of the class the node holds room for is not held back by its
// tree's failed starts (the held room is for it); a failure of the node's
// own holds it back like any job.
func TestHeldClassIsPlacedDuringATreeBackoff(t *testing.T) {
	clk := &fakeClock{t0}
	node := holdOn(lender(t0), 1, 8*gib)
	s := schedAt(t, clk, "here", smallOrigin(t0), node)
	rejectThrice(t, s, "/w/gate", &TreeError{Root: "/w/gate", Err: errors.New("setup `pnpm install` failed with exit code 1 on there")})
	if pl := placed(t, s.Submit(newJob("ci", "y", 1, gib, 600, onNode("there"), inTree("/w/gate"), classJob()))); pl.Node != "there" {
		t.Fatalf("the class job: %+v", pl)
	}
	s.Release("ci", nil)
	rejectThrice(t, s, "/w/x", errors.New("start on there: docker is gone"))
	pending(t, s.Submit(newJob("ci2", "y", 1, gib, 600, onNode("there"), inTree("/w/other"), classJob())))
}
