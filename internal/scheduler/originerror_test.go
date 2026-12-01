package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A start that failed for the origin's own cause (OriginError) takes every
// other node from the job, for good: it runs on the origin.
func TestAnOriginsOwnFailureTriesNoOtherNode(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, self(gx10(t0)), devmac(t0))
	third := devmac(t0)
	third.Info.Name = "third"
	s.UpdateNode(third)
	// A job free to go anywhere, its first start on a remote node.
	busy := self(gx10(t0))
	busy.Metrics.MemAvailable = 9 * gib // no room here for now
	s.UpdateNode(busy)
	pl := placed(t, s.Submit(newJob("free", "x", 4, 8*gib, 600)))
	if pl.Local {
		t.Fatalf("%+v: want a remote start", pl)
	}
	tk := s.Reject("free", pl.Node, &OriginError{Err: errors.New("scan workspace: gave up")})
	pending(t, tk) // not on the other remote node
	if r := reason(s, "free"); !strings.Contains(r, "scan workspace: gave up") {
		t.Fatalf("reason %q", r)
	}
	// Long after every back-off it is still only the origin that takes it.
	clk.Advance(time.Hour)
	for _, n := range []proto.NodeState{devmac(clk.Now()), third} {
		s.UpdateNode(n)
	}
	pending(t, tk)
	s.UpdateNode(self(gx10(clk.Now())))
	if got := placed(t, tk); !got.Local {
		t.Fatalf("%+v: want here", got)
	}
}

func TestAnOriginsOwnFailureEndsAJobThatMayNotRunHere(t *testing.T) {
	for _, c := range []struct {
		name string
		opt  jobOpt
		want string
	}{
		{"--remote", withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote }), "rerun without --remote"},
		{"--no-fallback", func(j *proto.Job) { j.Spec.NoFallback = true }, "rerun without --no-fallback"},
		{"pinned", onNode("devmac"), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			busy := self(gx10(t0))
			busy.Metrics.MemAvailable = 9 * gib
			third := devmac(t0)
			third.Info.Name = "third"
			s := newTestSched(t, clk, busy, devmac(t0), third)
			pl := placed(t, s.Submit(newJob("j", "x", 4, 8*gib, 600, c.opt)))
			if pl.Local {
				t.Fatalf("%+v: want a remote start", pl)
			}
			err := resolvedErr(t, s.Reject("j", pl.Node, &OriginError{Err: errors.New("scan workspace: gave up")}))
			var ue *UnplaceableError
			if !errors.As(err, &ue) || !strings.Contains(ue.Reason, "no other machine is tried") || !strings.Contains(ue.Reason, c.want) {
				t.Fatalf("%v", err)
			}
		})
	}
}

// A job the origin can never run is not left waiting there.
func TestAnOriginsOwnFailureEndsAJobTheOriginNeverTakes(t *testing.T) {
	clk := &fakeClock{t0}
	noGPU := self(gx10(t0))
	noGPU.Info.GPUs = nil
	far := gx10(t0)
	far.Info.Name = "far"
	s := newTestSched(t, clk, noGPU, far)
	pl := placed(t, s.Submit(newJob("g", "x", 4, 8*gib, 600, withReq(func(r *proto.Requirements) { r.GPU = true }))))
	if pl.Node != "far" {
		t.Fatalf("%+v", pl)
	}
	err := resolvedErr(t, s.Reject("g", "far", &OriginError{Err: errors.New("scan workspace: gave up")}))
	if !strings.Contains(err.Error(), "no other machine is tried") {
		t.Fatal(err)
	}
}

// Nothing is counted against the node or the tree: other jobs go there.
func TestAnOriginsOwnFailureCountsAgainstNoNode(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), lender(t0))
	rejectThrice(t, s, "/w/slow", &OriginError{Err: errors.New("scan workspace: gave up")})
	if pl := placed(t, s.Submit(newJob("same", "x", 1, gib, 600, onNode("there"), inTree("/w/slow")))); pl.Node != "there" {
		t.Fatalf("%+v", pl)
	}
}
