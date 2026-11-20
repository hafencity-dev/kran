package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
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

// The node's own admission refuses a native placement while
// runtime.native.enabled = false, whatever the origin computed (an older
// origin that does not read the offer): code refused, the reason names the
// switch (review A delta).
func TestNativeOffRefusesANativeAdmission(t *testing.T) {
	c := newCluster(t, "a", "b")
	b := c.nodes["b"]
	b.cfg.NativeOff = true
	d := b.start()
	for _, rt := range []proto.RuntimeKind{proto.RuntimeNative, ""} {
		err := d.target.admit("j1", "a", admitBody{Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}, Runtime: rt}, nil)
		var ae *admitError
		if !errors.As(err, &ae) || ae.code != codeRefused || !strings.Contains(ae.msg, "native runs are off on b") {
			t.Fatalf("runtime %q: %v, want refused with the switch named", rt, err)
		}
	}
}

// A job that can only run natively on such a machine and may run nowhere
// else (--remote, --no-fallback) is told why it cannot run there: its
// waiting line, or its exit if nothing could ever take it, names the switch
// (real scheduler; review A delta).
func TestNativeOffRemoteOnlyJobSaysWhy(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.real, b.real = true, true
	b.cfg.NativeOff = true
	b.start()
	a.start()
	waitFor(t, 10*time.Second, "b online in a's real scheduler", func() bool {
		for _, n := range a.daemon().State().Nodes {
			if n.Info.Name == "b" && n.Status == proto.NodeOnline && n.Info.CPUs > 0 {
				return true
			}
		}
		return false
	})
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(15 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo should-not-run")
	spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
	said := ""
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{hook: func(_ client.RunSession, t proto.FrameType, p []byte, _ *cliResult) error {
		if t == proto.FrameNotice && strings.Contains(string(p), "native runs are off on b") {
			said = string(p)
			return errCLIDies // seen: the job's own words name the switch
		}
		return nil
	}})
	if said == "" && (err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra || !strings.Contains(res.exit.Reason, "native runs are off on b")) {
		t.Fatalf("neither a waiting line nor an exit names the switch: %v %+v notices %+v", err, res.exit, res.notices)
	}
	if res.out() != "" {
		t.Fatalf("the job ran: %q", res.out())
	}
	if said == "" {
		said = res.exit.Reason
	}
	t.Logf("what it was told: %s", said)
}
