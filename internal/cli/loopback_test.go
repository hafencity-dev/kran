package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status says on a machine's line that its closed 127.0.0.1 ports do
// not refuse, and says nothing of any other reading, nor of an offline
// machine (SPEC §6.14).
func TestStatusSaysClosedPortsThatDoNotRefuse(t *testing.T) {
	hangs := &proto.LoopbackRefusal{State: proto.LoopbackHangs, WSL: true, IPv6: proto.LoopbackReading{State: proto.LoopbackOK}}
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline,
			LoopbackRefusal: hangs},
		{Info: proto.NodeInfo{Name: "fine"}, Status: proto.NodeOnline, LoopbackRefusal: &proto.LoopbackRefusal{State: proto.LoopbackOK}},
		{Info: proto.NodeInfo{Name: "pc"}, Status: proto.NodeDraining, LoopbackRefusal: hangs},
		{Info: proto.NodeInfo{Name: "gone"}, Status: proto.NodeOffline, LoopbackRefusal: hangs},
		{Info: proto.NodeInfo{Name: "old"}, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "odd"}, Status: proto.NodeOnline, LoopbackRefusal: &proto.LoopbackRefusal{State: proto.LoopbackUnknown}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	const tail = " (a WSL kernel; this is what mirrored networking does): tests that expect a refusal wait about two minutes; ::1 refuses"
	var said []string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "do not refuse") {
			said = append(said, l)
		}
	}
	if len(said) != 2 ||
		!strings.HasPrefix(said[0], "here (this machine) ") || !strings.Contains(said[0], " · closed 127.0.0.1 ports do not refuse here"+tail) ||
		!strings.HasPrefix(said[1], "pc ") || !strings.Contains(said[1], " · closed 127.0.0.1 ports do not refuse on pc"+tail) {
		t.Fatalf("status:\n%s", out.String())
	}
}

// The daemon's line about closed ports is an ordinary notice: kran run
// prints it once with its prefix, -q hides it, --json-events carries it.
func TestClosedPortNoticeFollowsQuiet(t *testing.T) {
	const msg = "closed 127.0.0.1 ports do not refuse on pc: tests that expect a refusal wait about two minutes"
	for _, mode := range []string{"plain", "quiet", "json"} {
		t.Run(mode, func(t *testing.T) {
			s := newFakeSession()
			h := newHarness(t, &fakeClient{sessions: []*fakeSession{s}}, "true")
			h.r.flags.Quiet = mode == "quiet"
			h.r.flags.JSONEvents = mode == "json"
			go func() {
				s.push(proto.FrameDecision, proto.Decision{JobID: "j", Mode: "remote", Node: "pc"})
				s.push(proto.FrameNotice, proto.Notice{Kind: "info", Message: msg, JobID: "j"})
				s.push(proto.FramePhase, proto.Phase{State: proto.JobRunning})
				s.push(proto.FrameExit, proto.Exit{JobID: "j", Code: 0, State: proto.JobSucceeded})
			}()
			if code := h.run(t); code != 0 {
				t.Fatal(code, h.stderr.String())
			}
			errs := h.stderr.String()
			want := map[string]int{"plain": 1, "quiet": 0, "json": 1}[mode]
			if strings.Count(errs, msg) != want || mode == "plain" && !strings.Contains(errs, "kran: "+msg+"\n") {
				t.Fatalf("stderr:\n%s", errs)
			}
		})
	}
}

// kran status says on a machine's line, and among its problems, that it has
// gone FirstReadingBound since its daemon started without its first
// reading (SPEC §6.3); before the bound it says nothing.
func TestStatusSaysAMachineHasNotReadItsMemory(t *testing.T) {
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here", StartedAt: now.Add(-time.Minute)}, Self: true, Status: proto.NodeOnline, Unread: []string{proto.UnreadHost}},
		{Info: proto.NodeInfo{Name: "mac", StartedAt: now.Add(-3 * time.Minute)}, Status: proto.NodeOnline, Unread: []string{proto.UnreadHost, proto.UnreadInside(proto.RuntimeContainer)}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, now)
	words := "has not read its memory or the memory inside its Linux VM in the 3m0s since its daemon started, so it takes no job (each is told busy)"
	got := out.String()
	if strings.Count(got, words) != 2 || !strings.Contains(got, "! mac "+words+": its daemon's metrics are not being read (kran doctor on mac)") {
		t.Fatalf("status:\n%s\nwant mac's line and problem: %q", got, words)
	}
	if strings.Contains(got, "here has not read") || strings.Contains(got, "1m0s since") {
		t.Errorf("before the bound nothing is said:\n%s", got)
	}
}

// kran status lists among its problems the way out of a short node whose
// memory containers jobs created hold, while jobs wait for memory.
func TestStatusNamesTheWayOutOfAShortHostHeldByContainers(t *testing.T) {
	st := &proto.State{Self: "gx", Jobs: []proto.Job{{State: proto.JobQueued, WaitFor: proto.WaitMemory}},
		Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "mbt"}, Status: proto.NodeOnline,
			RuntimeGuard: map[proto.RuntimeKind]string{proto.RuntimeContainer: proto.GuardHostShort},
			Metrics: proto.NodeMetrics{Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {OthersUsed: 1 << 30,
				Others: []proto.OtherContainer{{Name: "pg-a", Counted: 2 << 30}}}}}}}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	if want := "! mbt runs no job and reads short of memory while 1 job waits for memory; 1 containers jobs created hold 1.0 GiB there"; !strings.Contains(out.String(), want) {
		t.Fatalf("status:\n%s\nwant %q", out.String(), want)
	}
}

// kran status shows a node that took workspace slots out of use, so a node
// that keeps getting poisoned is seen by a human.
func TestStatusSaysANodeTookSlotsOutOfUse(t *testing.T) {
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "mac"}, Status: proto.NodeOnline, Slots: &proto.SlotState{TakenOut: 3, Unusable: 1}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	got := out.String()
	want := "! mac has 3 workspace slots taken out of use since its daemon started (entries of another user kran could neither give back nor delete; 1 not yet removed)"
	if !strings.Contains(got, want) || strings.Contains(got, "! here has") {
		t.Fatalf("status:\n%s\nwant %q for mac only", got, want)
	}
}
