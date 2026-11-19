package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Room a machine holds back for a class of jobs (SPEC §6.12).

// TestHeldRoomInAdmissionWithoutTheScheduler: an origin whose scheduler knows
// nothing of b's hold (a fake one, as an older kran) sends b a job outside
// the class: b's admission refuses it as busy and the job runs here; a
// job of the class runs on b.
func TestHeldRoomInAdmissionWithoutTheScheduler(t *testing.T) {
	rule := proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 20, Mem: 8 << 30, For: []string{"class=ci"}}}
	_, a, _ := acceptCluster(t, rule, true)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ran"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node == "b" || res.out() != "ran\n" {
		t.Fatalf("a job outside the class went to b: %v %+v", err, res)
	}
	found := false
	for _, n := range res.notices {
		if strings.Contains(n.Message, "holds 20 CPUs and 8.0 GiB back for jobs with class=ci") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no notice names the hold: %+v", res.notices)
	}
	res, err = runCLI(ctx, a.sock(), labelled(shSpec(ws, "echo class")), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node != "b" {
		t.Fatalf("a job of the class: %v %+v", err, res)
	}
}

// TestHeldRoomIsShownToOthers: b's status carries the hold, and what a job
// outside the class may use there is its free room without the held part.
func TestHeldRoomIsShownToOthers(t *testing.T) {
	rule := proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 4, Mem: 8 << 30, For: []string{"class=ci"}}}
	_, a, b := acceptCluster(t, rule, false)
	var ns proto.NodeState
	waitFor(t, 10*time.Second, "b's hold at a", func() bool {
		ns = viewOf(a, "b")
		return ns.AcceptRule != nil && ns.AcceptRule.Hold != nil && ns.FreeOutsideHold != nil
	})
	if ns.AcceptRule.Summary() != "4 CPUs, 8.0 GiB held for class=ci" {
		t.Fatalf("summary: %q", ns.AcceptRule.Summary())
	}
	if f := ns.FreeOutsideHold; f.CPUs != max(0, ns.Free.CPUs-4) || f.Mem != max(0, ns.Free.Mem-8<<30) {
		t.Fatalf("free outside the hold %+v, free %+v", *f, ns.Free)
	}
	if own := viewOf(b, "b"); own.FreeOutsideHold == nil {
		t.Fatalf("b's own view lacks it: %+v", own)
	}
}
