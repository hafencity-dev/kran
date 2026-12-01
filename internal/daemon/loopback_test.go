package daemon

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

func hangingReading() proto.LoopbackRefusal {
	return proto.LoopbackRefusal{State: proto.LoopbackHangs, MS: 2000.4,
		IPv6: proto.LoopbackReading{State: proto.LoopbackOK, MS: 0.2}, WSL: true,
		At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func probeHangs(context.Context) proto.LoopbackRefusal { return hangingReading() }

func peerReading(n *testNode, peer string) *proto.LoopbackRefusal {
	for _, ns := range n.daemon().State().Nodes {
		if ns.Info.Name == peer {
			return ns.LoopbackRefusal
		}
	}
	return nil
}

// A node's closed-port reading is in its own state and, over the peer link,
// in the state of every machine linked with it (SPEC §6.14).
func TestLoopbackReadingTravelsInTheNodeState(t *testing.T) {
	_, a, b := twoNodesWith(t, func(_, b *testNode) { b.loopbackProbe = probeHangs })
	want := hangingReading()
	waitFor(t, waitCeiling, "b's own reading", func() bool {
		r := peerReading(b, "b")
		return r != nil && reflect.DeepEqual(*r, want)
	})
	waitFor(t, waitCeiling, "b's reading as a sees it", func() bool {
		r := peerReading(a, "b")
		return r != nil && reflect.DeepEqual(*r, want)
	})
	waitFor(t, waitCeiling, "a's reading as b sees it", func() bool {
		r := peerReading(b, "a")
		return r != nil && r.State == proto.LoopbackOK
	})
}

// The probe runs once at start and again every LoopbackEvery, which is 30
// minutes, and the state carries the latest reading.
func TestLoopbackProbeRunsAtStartAndAgain(t *testing.T) {
	if got := DefaultTiming().LoopbackEvery; got != 30*time.Minute {
		t.Fatalf("LoopbackEvery %s, want 30m", got)
	}
	c := newCluster(t, "a")
	n := c.nodes["a"]
	var runs atomic.Int64
	n.loopbackProbe = func(context.Context) proto.LoopbackRefusal {
		if runs.Add(1) < 3 {
			return proto.LoopbackRefusal{State: proto.LoopbackOK}
		}
		return hangingReading()
	}
	n.timing.LoopbackEvery = 10 * time.Millisecond
	n.start()
	waitFor(t, waitCeiling, "a later reading in the state", func() bool {
		return peerReading(n, "a").Reading() == proto.LoopbackHangs
	})
}

// A probe that does not return holds nothing up: the daemon starts, runs a
// job and stops, and its state has no reading.
func TestBlockedLoopbackProbeHoldsNothingUp(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	asked := make(chan struct{})
	n.loopbackProbe = func(ctx context.Context) proto.LoopbackRefusal {
		close(asked)
		<-ctx.Done()
		return hangingReading()
	}
	n.start()
	<-asked
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, n.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res)
	}
	if r := peerReading(n, "a"); r != nil {
		t.Fatalf("a reading before the probe returned: %+v", r)
	}
}

func loopbackNotices(res *cliResult) []proto.Notice {
	res.mu.Lock()
	defer res.mu.Unlock()
	var out []proto.Notice
	for _, n := range res.notices {
		if strings.Contains(n.Message, "do not refuse") {
			out = append(out, n)
		}
	}
	return out
}

// A job placed on a machine whose closed 127.0.0.1 ports do not refuse is
// told so in one notice that --quiet hides (kind "info"); a job on any
// other machine is told nothing.
func TestRemoteJobOnAHangingNodeIsToldOnce(t *testing.T) {
	const want = "closed 127.0.0.1 ports do not refuse on b (WSL mirrored networking): tests that expect a refusal wait about two minutes; ::1 refuses"
	for _, hangs := range []bool{true, false} {
		_, a, _ := twoNodesWith(t, func(a, b *testNode) {
			if hangs {
				b.loopbackProbe = probeHangs
			} else {
				// The origin's own fault says nothing of a job elsewhere.
				a.loopbackProbe = probeHangs
			}
		})
		if hangs {
			waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return peerReading(a, "b").Reading() == proto.LoopbackHangs })
		} else {
			waitFor(t, waitCeiling, "both readings as a sees them", func() bool {
				return peerReading(a, "a").Reading() == proto.LoopbackHangs && peerReading(a, "b").Reading() == proto.LoopbackOK
			})
		}
		ctx, cancel := testContext(30 * time.Second)
		defer cancel()
		res, err := runCLI(ctx, a.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true"), cliOpts{})
		if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
			t.Fatalf("%v %+v", err, res.exit)
		}
		ns := loopbackNotices(res)
		switch {
		case !hangs && len(ns) != 0:
			t.Fatalf("a healthy node: %+v", ns)
		case hangs && (len(ns) != 1 || ns[0].Message != want || ns[0].Kind != "info"):
			t.Fatalf("notices %+v, want one info notice %q", ns, want)
		}
	}
}

// A job that runs on this machine is told before its command starts, and
// once: a second start on the same machine (after kran's lending ended the
// first) says nothing again.
func TestLocalJobOnAHangingNodeIsToldOnce(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.loopbackProbe = probeHangs
	n.place = func(job *proto.Job, _ map[string]proto.NodeState, _ map[string]bool) (scheduler.Placement, string, bool) {
		return scheduler.Placement{Reason: "local", Borrows: job.Spec.MayBorrow()}, "", true
	}
	n.start()
	waitFor(t, waitCeiling, "the reading", func() bool { return peerReading(n, "a").Reading() == proto.LoopbackHangs })
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var told, afterDecision atomic.Bool
	var decided atomic.Bool
	res := &cliResult{evictLocal: 1}
	err := runCLIInto(ctx, n.sock(), rerunSpec(workspaceDir(t, map[string]string{"f": "x"}), "echo here", true), cliOpts{
		hook: func(_ client.RunSession, ft proto.FrameType, p []byte, _ *cliResult) error {
			switch {
			case ft == proto.FrameDecision:
				decided.Store(true)
			case ft == proto.FrameNotice && strings.Contains(string(p), "do not refuse"):
				told.Store(true)
				afterDecision.Store(decided.Load())
			}
			return nil
		}}, res)
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if len(res.decisions) != 2 {
		t.Fatalf("decisions %+v, want two starts", res.decisions)
	}
	if ns := loopbackNotices(res); len(ns) != 1 || !strings.Contains(ns[0].Message, "do not refuse on a ") {
		t.Fatalf("notices %+v, want one", ns)
	}
	if !told.Load() || afterDecision.Load() {
		t.Fatal("the line must come before the decision that starts the command")
	}
}

// A daemon given no probe reads this machine's loopback, every 30 minutes.
func TestDaemonProbesLoopbackByDefault(t *testing.T) {
	n := newCluster(t, "a").nodes["a"]
	d, err := New(Deps{Store: n.store, Sched: newFakeSched("a", alwaysLocal), Est: n.est, Prober: n.prober,
		Timing: Timing{Heartbeat: time.Second}})
	if err != nil {
		t.Fatal(err)
	}
	if d.deps.LoopbackProbe == nil || d.t.LoopbackEvery != 30*time.Minute {
		t.Fatalf("probe set %t, every %s", d.deps.LoopbackProbe != nil, d.t.LoopbackEvery)
	}
}
