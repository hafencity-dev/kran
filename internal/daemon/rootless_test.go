package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

func rootlessReadingOf(n *testNode, node string) *proto.RootlessEngine {
	for _, ns := range n.daemon().State().Nodes {
		if ns.Info.Name == node {
			return ns.RootlessEngine
		}
	}
	return nil
}

// A machine whose owner opted in reads the class at start, again while the
// reading is "unknown", and then keeps it; the reading is in its own state
// and, over the link, in its peer's. A machine that did not opt in sends
// none and never probes (SPEC §6.15).
func TestRootlessEngineReadingTravelsAndIsReadAgainWhileUnknown(t *testing.T) {
	var calls, other atomic.Int32
	_, a, b := twoNodesWith(t, func(a, b *testNode) {
		b.cfg.Accept.RootlessEngine = true
		b.timing.RootlessRetry = 10 * time.Millisecond
		b.rootlessProbe = func(context.Context) proto.RootlessEngine {
			if calls.Add(1) < 3 {
				return proto.RootlessEngine{State: proto.RootlessUnknown, Why: "the runner image of this kran version is not built yet"}
			}
			return proto.RootlessEngine{State: proto.RootlessOK}
		}
		a.rootlessProbe = func(context.Context) proto.RootlessEngine {
			other.Add(1)
			return proto.RootlessEngine{State: proto.RootlessOK}
		}
	})
	waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return rootlessReadingOf(a, "b").Offers() })
	waitFor(t, waitCeiling, "b's own reading", func() bool { return rootlessReadingOf(b, "b").Offers() })
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("b probed %d times, want 3 (twice unknown, then ok, then never again)", got)
	}
	if other.Load() != 0 || rootlessReadingOf(a, "a") != nil || rootlessReadingOf(b, "a") != nil {
		t.Fatalf("a did not opt in, yet probed %d times or sent %+v", other.Load(), rootlessReadingOf(b, "a"))
	}
}

// The machine itself refuses a job of the class at admission unless its
// owner opted in, its reading is "ok" and the job is in its container
// runtime: an origin's reading may be older than the machine's.
func TestRootlessEngineRefusedAtAdmission(t *testing.T) {
	needs := []string{proto.NeedRootlessEngine}
	for _, c := range []struct {
		name  string
		optIn bool
		r     *proto.RootlessEngine
		rt    proto.RuntimeKind
		needs []string
		want  string
	}{
		{"no need", false, nil, proto.RuntimeNative, nil, ""},
		{"not opted in", false, nil, proto.RuntimeContainer, needs, "b does not offer --needs rootless-engine (accept.rootless_engine is off there)"},
		{"blocked", true, &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "procfs: mount failed"}, proto.RuntimeContainer, needs,
			"b does not offer --needs rootless-engine now: a rootless container engine cannot start in a job there: procfs: mount failed"},
		{"unknown", true, &proto.RootlessEngine{State: proto.RootlessUnknown}, proto.RuntimeContainer, needs,
			"b does not offer --needs rootless-engine now: its rootless-engine reading is not taken yet"},
		{"native", true, &proto.RootlessEngine{State: proto.RootlessOK}, proto.RuntimeNative, needs,
			"--needs rootless-engine runs only in kran's Linux container, and the job was placed in the native runtime of b"},
		{"ok", true, &proto.RootlessEngine{State: proto.RootlessOK}, proto.RuntimeContainer, needs, ""},
	} {
		d := &Daemon{self: "b"}
		d.cfg.Accept.RootlessEngine = c.optIn
		if c.r != nil {
			d.rootless.Store(c.r)
		}
		if got := d.rootlessRefusal(c.needs, c.rt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A job of the class that can be placed nowhere is never handed back to
// kran run to run here: it ends as kran's failure (125) with the reason,
// and nothing ran (SPEC §6.15).
func TestUnplaceableRootlessEngineJobDoesNotFallBack(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.place = func(*proto.Job, map[string]proto.NodeState, map[string]bool) (scheduler.Placement, string, bool) {
		return scheduler.Placement{}, unplaceablePrefix + "no machine the job's flags allow offers --needs rootless-engine", false
	}
	n.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo ran")
	spec.Req.Needs = []string{proto.NeedRootlessEngine}
	res := &cliResult{}
	if err := runCLIInto(ctx, n.sock(), spec, cliOpts{}, res); err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if res.exit.Code != proto.ExitInfra || res.exit.Fallback || !strings.HasPrefix(res.exit.Reason, "no machine the job's flags allow offers --needs rootless-engine; not running it here either") {
		t.Fatalf("exit %+v", res.exit)
	}
	if strings.Contains(res.out(), "ran") {
		t.Fatalf("it ran: %q", res.out())
	}
}
