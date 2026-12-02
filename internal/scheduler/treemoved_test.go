package scheduler

import (
	"errors"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job whose working tree kept changing while it was sent ends with what
// happened and that a run will do: no node is blamed, and "rerun without
// --remote" is not the advice (2026-12-02: four jobs from one tree).
func TestAJobWhoseTreeMovedEndsWithoutBlamingTheNode(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, self(gx10(t0)), devmac(t0))
	tk := s.Submit(newJob("j1", "a", 4, 4*gib, 60, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote })))
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("%+v", pl)
	}
	moved := "the job's working tree kept changing while it was sent to devmac (3 scans; the last: open blob 9057710ad90d: out.txt: file changed since scan); nothing ran there and devmac is fine: run the job again once the tree holds still"
	err := resolvedErr(t, s.Reject("j1", "devmac", &TreeError{Root: "/w", Err: errors.New(moved), Moved: true}))
	var ue *UnplaceableError
	if !errors.As(err, &ue) || ue.Reason != moved {
		t.Fatalf("err %v, want the reason %q", err, moved)
	}
	if n := s.nodes["devmac"]; n != nil && n.brk.fails != 0 {
		t.Fatalf("devmac's breaker counted it: %d", n.brk.fails)
	}
}
