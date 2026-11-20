package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// runtime.native.enabled = false: a machine offers its native runtime to no
// other machine's job (its status says so, with the reason), and its own
// admission refuses a native placement whatever the origin computed (an
// origin of any version: the node's own offer decides). The job then runs
// elsewhere, here on its origin. The machine's own local jobs are not
// affected (its own view keeps its native runtime).
func TestNativeOffKeepsOtherMachinesJobsOut(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.cfg.NativeOff = true
	b.start()
	a.start()
	c.waitOnline("a", "b")
	native := func(ns proto.NodeState) *proto.Runtime {
		for i := range ns.Info.Runtimes {
			if ns.Info.Runtimes[i].Kind == proto.RuntimeNative {
				return &ns.Info.Runtimes[i]
			}
		}
		return nil
	}
	waitFor(t, 10*time.Second, "b's native runtime as a sees it", func() bool {
		rt := native(viewOf(a, "b"))
		return rt != nil && !rt.Available
	})
	if rt := native(viewOf(a, "b")); !strings.Contains(rt.Reason, "native runs are off on b") {
		t.Fatalf("b's native runtime at a: %+v", rt)
	}
	if rt := native(viewOf(b, "b")); rt == nil || !rt.Available {
		t.Fatalf("b's own view of its native runtime: %+v (its own jobs keep it)", rt)
	}
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ran"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "a" {
		t.Fatalf("%v %+v", err, res.exit)
	}
	b.exec.mu.Lock()
	n := len(b.exec.started)
	b.exec.mu.Unlock()
	if n != 0 {
		t.Fatalf("b started %d jobs of a natively", n)
	}
}
