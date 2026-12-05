package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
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
	const want = "closed 127.0.0.1 ports do not refuse on b (a WSL kernel; this is what mirrored networking does): tests that expect a refusal wait about two minutes; ::1 refuses"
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
		var order frameOrder
		res, err := runCLI(ctx, a.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "echo out"), cliOpts{hook: order.hook})
		if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
			t.Fatalf("%v %+v", err, res.exit)
		}
		if hangs && order.String() != "running told output" {
			t.Fatalf("frames %q: the line follows the running phase and precedes the output", order.String())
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

// frameOrder records, once each and as they arrive, a job's running phase,
// the closed-port line and its first output.
type frameOrder struct {
	mu   sync.Mutex
	seen []string
}

func (o *frameOrder) hook(_ client.RunSession, ft proto.FrameType, p []byte, _ *cliResult) error {
	var what string
	switch {
	case ft == proto.FramePhase && strings.Contains(string(p), `"running"`):
		what = "running"
	case ft == proto.FrameNotice && strings.Contains(string(p), "do not refuse"):
		what = "told"
	case ft == proto.FrameStdout:
		what = "output"
	default:
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !slices.Contains(o.seen, what) {
		o.seen = append(o.seen, what)
	}
	return nil
}

func (o *frameOrder) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Join(o.seen, " ")
}

// A job that never starts on a machine whose ports hang is not told of it,
// so the line is never what a caller reads as kran's reason: not when the
// target refuses the start, not when its setup fails there, and not when a
// local command cannot be launched.
func TestJobThatNeverStartsIsNotToldOfClosedPorts(t *testing.T) {
	for name, fail := range map[string]func(*fakeExec){
		"the start is refused": func(x *fakeExec) { x.startErr = errors.New("docker is gone") },
		"the setup fails": func(x *fakeExec) {
			x.endBeforeStart = &proto.Exit{Code: 1, State: proto.JobFailed, BeforeStart: true, Reason: "setup failed"}
		},
	} {
		_, a, b := twoNodesWith(t, func(_, b *testNode) { b.loopbackProbe = probeHangs })
		b.exec.mu.Lock()
		fail(b.exec)
		b.exec.mu.Unlock()
		waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return peerReading(a, "b").Reading() == proto.LoopbackHangs })
		ctx, cancel := testContext(30 * time.Second)
		defer cancel()
		res, err := runCLI(ctx, a.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true"), cliOpts{})
		if err != nil || res.exit == nil {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		if len(res.decisions) == 0 || res.decisions[0].Node != "b" {
			t.Fatalf("%s: decisions %+v, want a placement on b first", name, res.decisions)
		}
		if ns := loopbackNotices(res); len(ns) != 0 {
			t.Fatalf("%s: told of a machine it never ran on: %+v", name, ns)
		}
	}

	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.loopbackProbe = probeHangs
	n.start()
	waitFor(t, waitCeiling, "the reading", func() bool { return peerReading(n, "a").Reading() == proto.LoopbackHangs })
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true")
	spec.Argv = []string{"/no/such/command"}
	res, err := runCLI(ctx, n.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 127 {
		t.Fatalf("local: %v %+v", err, res)
	}
	if ns := loopbackNotices(res); len(ns) != 0 {
		t.Fatalf("local: told of a command that never started: %+v", ns)
	}
}

// A short command that printed nothing may end before its running phase went
// out: its exit says it ran, and the line comes with it.
func TestShortRemoteJobIsToldByItsExit(t *testing.T) {
	_, a, b := twoNodesWith(t, func(_, b *testNode) { b.loopbackProbe = probeHangs })
	b.exec.mu.Lock()
	// An exit without any running phase, of a command that did run.
	b.exec.endBeforeStart = &proto.Exit{State: proto.JobSucceeded}
	b.exec.mu.Unlock()
	waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return peerReading(a, "b").Reading() == proto.LoopbackHangs })
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("%v %+v", err, res.exit)
	}
	for _, ph := range res.phases {
		if ph.State == proto.JobRunning {
			t.Fatalf("a running phase arrived, so this shows nothing about the exit: %+v", res.phases)
		}
	}
	if ns := loopbackNotices(res); len(ns) != 1 {
		t.Fatalf("notices %+v, want one", ns)
	}
}

// A job whose record already says it runs is not told again when its start
// is reported once more: a stream reattached (a dropped link, or after a
// daemon restart, which also forgets who was told) sends the running phase
// again, and a kran run that reconnects reports its local start again.
func TestRunningJobIsNotToldAgain(t *testing.T) {
	forget := func(n *testNode, id, node string) {
		e := n.daemon().jobs.get(id)
		waitFor(t, waitCeiling, "the first line", func() bool {
			e.mu.Lock()
			defer e.mu.Unlock()
			return e.loopbackSaid[node]
		})
		e.mu.Lock()
		e.loopbackSaid = nil // as a restarted daemon knows nothing of it
		e.mu.Unlock()
	}

	c, a, _ := twoNodesWith(t, func(_, b *testNode) { b.loopbackProbe = probeHangs })
	waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return peerReading(a, "b").Reading() == proto.LoopbackHangs })
	gate := filepath.Join(t.TempDir(), "gate")
	script, want := gatedCounterScript(10, 3, gate)
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var drop, open sync.Once
	res, err := runCLI(ctx, a.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), script), cliOpts{
		hook: func(_ client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			switch {
			case ft == proto.FrameStdout && reachedLine(r, p, "3"):
				drop.Do(func() {
					forget(a, r.jobID, "b")
					c.net.SetDown("a", true)
					time.AfterFunc(900*time.Millisecond, func() { c.net.SetDown("a", false) })
				})
			case ft == proto.FrameNotice && strings.Contains(string(p), "reattached"):
				open.Do(func() { os.WriteFile(gate, nil, 0o600) })
			}
			return nil
		}})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.out() != want {
		t.Fatalf("remote: %v %+v %q", err, res.exit, res.out())
	}
	if ns := loopbackNotices(res); len(ns) != 1 {
		t.Fatalf("remote, after the reattach: %+v, want the first line only", ns)
	}

	l := newCluster(t, "a")
	n := l.nodes["a"]
	n.loopbackProbe = probeHangs
	n.start()
	waitFor(t, waitCeiling, "the reading", func() bool { return peerReading(n, "a").Reading() == proto.LoopbackHangs })
	res, err = runCLI(ctx, n.sock(), shSpec(workspaceDir(t, map[string]string{"f": "x"}), "true"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			var dc proto.Decision
			if ft != proto.FrameDecision || json.Unmarshal(p, &dc) != nil {
				return nil
			}
			// The start, reported before the harness reports it again.
			if err := rs.SendJSON(proto.FrameStarted, proto.Started{JobID: dc.JobID}); err != nil {
				return err
			}
			forget(n, dc.JobID, "a")
			return nil
		}})
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("local: %v %+v", err, res.exit)
	}
	if ns := loopbackNotices(res); len(ns) != 1 {
		t.Fatalf("local, after the second start report: %+v, want one", ns)
	}
}

// A job that runs on this machine is told once its command runs, and once: a
// second start on the same machine (after kran's lending ended the first)
// says nothing again.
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
	res := &cliResult{evictLocal: 1}
	err := runCLIInto(ctx, n.sock(), rerunSpec(workspaceDir(t, map[string]string{"f": "x"}), "echo here", true), cliOpts{}, res)
	if err != nil || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if len(res.decisions) != 2 {
		t.Fatalf("decisions %+v, want two starts", res.decisions)
	}
	if ns := loopbackNotices(res); len(ns) != 1 || !strings.Contains(ns[0].Message, "do not refuse on a ") {
		t.Fatalf("notices %+v, want one", ns)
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

// A job that needs a refusal and can be placed nowhere is not handed back
// to kran run to run here when this machine's closed ports hang: it ends
// as kran's failure with the reason (SPEC §6.14). Without the need, kran
// run runs it here as before.
func TestUnplaceableJobThatNeedsARefusalDoesNotFallBackToAHangingMachine(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.loopbackProbe = probeHangs
	n.place = func(*proto.Job, map[string]proto.NodeState, map[string]bool) (scheduler.Placement, string, bool) {
		return scheduler.Placement{}, unplaceablePrefix + "no node has an NVIDIA GPU", false
	}
	n.start()
	waitFor(t, waitCeiling, "the reading", func() bool { return peerReading(n, "a").Reading() == proto.LoopbackHangs })
	ws := workspaceDir(t, map[string]string{"f": "x"})

	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo ran")
	spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
	res := &cliResult{}
	if err := runCLIInto(ctx, n.sock(), spec, cliOpts{}, res); err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res.exit)
	}
	want := "no node has an NVIDIA GPU; not running it here either: closed 127.0.0.1 ports do not refuse on this machine (--needs loopback-refusal)"
	if res.exit.Code != proto.ExitInfra || res.exit.State != proto.JobInfraErr || res.exit.Fallback || res.exit.Reason != want {
		t.Fatalf("exit %+v, want 125 with %q", res.exit, want)
	}
	if strings.Contains(res.out(), "ran") {
		t.Fatalf("it ran: %q", res.out())
	}

	res = &cliResult{}
	// The error frame is what has kran run run it here (RunLocally).
	err := runCLIInto(ctx, n.sock(), shSpec(ws, "echo ran"), cliOpts{}, res)
	if err == nil || err.Error() != "no node has an NVIDIA GPU" || res.exit != nil {
		t.Fatalf("without the need: %v %+v, want the error frame", err, res.exit)
	}
}

// readingsThen is a probe that reads first, then rest on every later call,
// and counts its calls.
func readingsThen(first, rest proto.LoopbackRefusal, calls *atomic.Int32) func(context.Context) proto.LoopbackRefusal {
	return func(context.Context) proto.LoopbackRefusal {
		if calls.Add(1) == 1 {
			return first
		}
		return rest
	}
}

func refusingReading() proto.LoopbackRefusal {
	return proto.LoopbackRefusal{State: proto.LoopbackOK, MS: 0.1, IPv6: proto.LoopbackReading{State: proto.LoopbackOK},
		At: time.Date(2026, 1, 2, 3, 34, 5, 0, time.UTC)}
}

// Before a job that --needs a refusal fails because this machine, the only
// one its flags allow, read "hangs", the daemon reads it once more, on
// demand: one bad reading does not refuse such jobs until the next regular
// probe, 30 minutes later. Only a machine that still hangs fails it, and it
// is read again once (SPEC §6.14).
func TestNeedsLoopbackRefusalReadsTheMachineAgainBeforeFailing(t *testing.T) {
	for _, c := range []struct {
		name  string
		then  proto.LoopbackRefusal
		code  int
		out   string
		calls int32
	}{
		{"refuses now", refusingReading(), 0, "ran\n", 2},
		{"still hangs", hangingReading(), proto.ExitInfra, "", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := newCluster(t, "a").nodes["a"]
			n.real = true
			var calls atomic.Int32
			n.loopbackProbe = readingsThen(hangingReading(), c.then, &calls)
			n.start()
			waitFor(t, waitCeiling, "the first reading", func() bool { return peerReading(n, "a").Reading() == proto.LoopbackHangs })
			n.daemon().publishSelf() // the scheduler has it, whatever the loop's timing
			ctx, cancel := testContext(30 * time.Second)
			defer cancel()
			spec := shSpec(workspaceDir(t, map[string]string{"f": "x"}), "echo ran")
			spec.Req.Prefer = proto.PreferLocal
			spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
			res := &cliResult{}
			err := runCLIInto(ctx, n.sock(), spec, cliOpts{}, res)
			if err != nil || res.exit == nil || res.exit.Code != c.code || res.out() != c.out {
				t.Fatalf("%v exit %+v out %q", err, res.exit, res.out())
			}
			if c.code == proto.ExitInfra && !strings.Contains(res.exit.Reason, "closed 127.0.0.1 ports do not refuse on a, the only machine") {
				t.Fatalf("reason %q", res.exit.Reason)
			}
			if got := calls.Load(); got != c.calls {
				t.Fatalf("probed %d times, want %d (start, one reading again)", got, c.calls)
			}
			if r := peerReading(n, "a").Reading(); r != c.then.State {
				t.Fatalf("the machine's reading %s, want the new one %s", r, c.then.State)
			}
		})
	}
}

// The same for a linked machine: the origin asks it to read again
// (node.loopback) and places the job there when it now refuses; a peer on
// an older kran, which does not know the method, keeps its reading and the
// job fails as before (SPEC §6.14).
func TestNeedsLoopbackRefusalAsksAPeerToReadAgain(t *testing.T) {
	for _, older := range []bool{false, true} {
		t.Run(map[bool]string{false: "current", true: "older"}[older], func(t *testing.T) {
			c := newCluster(t, "a", "b")
			a, b := c.nodes["a"], c.nodes["b"]
			a.real, b.real = true, true
			var calls atomic.Int32
			b.loopbackProbe = readingsThen(hangingReading(), refusingReading(), &calls)
			if older {
				b.methodsOff = map[string]bool{proto.PeerNodeLoopback: true}
			}
			b.start()
			a.start()
			waitFor(t, waitCeiling, "b's hang as a sees it", func() bool { return peerReading(a, "b").Reading() == proto.LoopbackHangs })
			a.daemon().peers.get("b").push(false) // a's scheduler has it, whatever the push's timing
			ctx, cancel := testContext(30 * time.Second)
			defer cancel()
			spec := shSpec(workspaceDir(t, map[string]string{"f": "x"}), "echo ran")
			spec.Req.Node = "b"
			spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
			res := &cliResult{}
			err := runCLIInto(ctx, a.sock(), spec, cliOpts{}, res)
			if older {
				// Failed on b's reading; a refuses, so kran run would run
				// it there (the error frame).
				if err == nil || !strings.HasPrefix(err.Error(), "closed 127.0.0.1 ports do not refuse on b, the only machine") ||
					res.exit != nil || res.out() != "" || calls.Load() != 1 {
					t.Fatalf("%v exit %+v out %q probes %d", err, res.exit, res.out(), calls.Load())
				}
				return
			}
			if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "ran\n" || calls.Load() != 2 {
				t.Fatalf("%v exit %+v out %q probes %d", err, res.exit, res.out(), calls.Load())
			}
			if r := peerReading(a, "b").Reading(); r != proto.LoopbackOK {
				t.Fatalf("b as a sees it: %s", r)
			}
		})
	}
}
