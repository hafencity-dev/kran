package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/proto"
)

// [submit] rerun_evicted says whether this machine's jobs may be started
// again when kran's lending ends one (SPEC §6.1 step 8); off by default;
// --rerun-evicted and --no-rerun-evicted override it per job.
func TestBuildSpecRerunEvicted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cfg       bool
		yes, no   bool
		want, bad bool
	}{
		{"default", false, false, false, false, false},
		{"config", true, false, false, true, false},
		{"flag", false, true, false, true, false},
		{"flag over config", true, false, true, false, false},
		{"both flags", false, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput("go", "test", "./...")
			cfg := config.Defaults()
			cfg.Submit.RerunEvicted = tc.cfg
			in.Config = &cfg
			in.Flags.RerunEvicted, in.Flags.NoRerunEvicted = tc.yes, tc.no
			spec, err := BuildSpec(context.Background(), in)
			if tc.bad {
				if err == nil {
					t.Fatal("both flags accepted")
				}
				return
			}
			if err != nil || spec.Req.RerunEvicted != tc.want {
				t.Fatalf("%v: rerun_evicted %v, want %v", err, spec.Req.RerunEvicted, tc.want)
			}
		})
	}
}

// A remote job kran's lending ended: the daemon's rerun notice is printed
// (also with --quiet), kran run stays attached for the next attempt's
// decision and exits with that attempt's code.
func TestRerunNoticeKeepsRunAttached(t *testing.T) {
	s := newFakeSession()
	h := newHarness(t, &fakeClient{sessions: []*fakeSession{s}}, "go", "test")
	h.r.flags.Quiet = true
	go func() {
		waitFor(t, func() bool { return s.count(proto.FrameSubmit) == 1 })
		s.push(proto.FrameDecision, proto.Decision{JobID: "j1", Mode: "remote", Node: "mac", Runtime: proto.RuntimeContainer})
		s.push(proto.FramePhase, proto.Phase{State: proto.JobRunning})
		s.push(proto.FrameStdout, []byte("partial\n"))
		s.push(proto.FrameNotice, proto.Notice{Kind: "rerun", JobID: "j1",
			Message: "mac's Linux VM ran short of memory other jobs had lent this job, and the kernel ended it there (kran's lending, not the command); attempt 2 starts, booked at its full ask"})
		s.push(proto.FrameDecision, proto.Decision{JobID: "j1", Mode: "remote", Node: "box", Runtime: proto.RuntimeNative})
		s.push(proto.FramePhase, proto.Phase{State: proto.JobRunning})
		s.push(proto.FrameStdout, []byte("done\n"))
		s.push(proto.FrameExit, proto.Exit{JobID: "j1", Code: 0, State: proto.JobSucceeded, Node: "box"})
	}()
	if code := h.run(t); code != 0 {
		t.Fatalf("code %d", code)
	}
	if h.stdout.String() != "partial\ndone\n" {
		t.Fatalf("stdout %q", h.stdout.String())
	}
	if se := h.stderr.String(); strings.Count(se, "attempt 2 starts") != 1 || !strings.HasPrefix(se, "kran: mac's Linux VM ran short") {
		t.Fatalf("stderr %q: want the one rerun line, even with --quiet", se)
	}
}

// A local job kran's lending ended: kran run reports its exit (Evicted)
// and, when the daemon answers with the rerun notice instead of recording
// it, runs the next attempt it is given and exits with that one's code.
func TestRerunOfALocalJob(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran-once")
	s := newFakeSession()
	h := newHarness(t, &fakeClient{sessions: []*fakeSession{s}}, "sh", "-c", "test -f "+marker+" && exit 0; touch "+marker+"; exit 3")
	h.r.tm.ExitConfirm = 10 * time.Second
	go func() {
		waitFor(t, func() bool { return s.count(proto.FrameSubmit) == 1 })
		s.push(proto.FrameDecision, proto.Decision{JobID: "jl", Mode: "local", Envelope: &proto.LocalEnvelope{Borrower: true}})
		waitFor(t, func() bool { return s.count(proto.FrameExit) == 1 })
		s.push(proto.FrameNotice, proto.Notice{Kind: "rerun", JobID: "jl", Message: "here ran short of memory other jobs had lent this job; attempt 2 starts, booked at its full ask"})
		s.push(proto.FrameDecision, proto.Decision{JobID: "jl", Mode: "local", Envelope: &proto.LocalEnvelope{}})
		waitFor(t, func() bool { return s.count(proto.FrameExit) == 2 })
		s.push(proto.FrameExit, proto.Exit{JobID: "jl", Code: 0, State: proto.JobSucceeded})
	}()
	if code := h.run(t); code != 0 {
		t.Fatalf("code %d, want the second attempt's 0", code)
	}
	if n := s.count(proto.FrameStarted); n != 2 {
		t.Fatalf("started %d times, want 2", n)
	}
}

// Whether a local exit is an eviction (SPEC §6.3): the kernel's OOM killer
// ended a borrower, not at its own cap (nine tenths of the cap or more).
func TestLocalEvictedIsABorrowerOOMBelowItsCap(t *testing.T) {
	for _, tc := range []struct {
		name     string
		result   string
		borrower bool
		cap      int64
		peak     int64
		want     bool
	}{
		{"borrower, no cap", "oom-kill", true, 0, 2 << 30, true},
		{"borrower, far below its cap", "oom-kill", true, 8 << 30, 2 << 30, true},
		{"borrower at its cap", "oom-kill", true, 8 << 30, 8 << 30, false},
		{"not a borrower", "oom-kill", false, 0, 2 << 30, false},
		{"no OOM kill", "exit-code", true, 0, 2 << 30, false},
	} {
		p := &localProc{borrower: tc.borrower, memMax: tc.cap}
		if got := p.evicted(proto.Exit{Usage: proto.Usage{PeakMem: tc.peak}}, tc.result); got != tc.want {
			t.Errorf("%s: evicted %v, want %v", tc.name, got, tc.want)
		}
	}
}

// kran status says, while jobs wait for memory, how much the machines'
// running jobs booked and do not use, the machines with the most first.
func TestStatusSaysMemoryBookedAndNotUsed(t *testing.T) {
	gib := int64(1 << 30)
	st := proto.State{
		Nodes: []proto.NodeState{
			{Info: proto.NodeInfo{Name: "box"}, Allocated: proto.Resources{Mem: 16 * gib}, InUse: &proto.Resources{Mem: 4 * gib}},
			{Info: proto.NodeInfo{Name: "mac"}, Allocated: proto.Resources{Mem: 30 * gib}, Booked: &proto.Resources{Mem: 22 * gib}, InUse: &proto.Resources{Mem: 2 * gib}},
			{Info: proto.NodeInfo{Name: "old"}, Allocated: proto.Resources{Mem: 8 * gib}},
		},
		Jobs: []proto.Job{
			{State: proto.JobQueued, WaitFor: proto.WaitMemory},
			{State: proto.JobQueued, WaitFor: proto.WaitCPUs},
			{State: proto.JobQueued, WaitFor: proto.WaitMemory},
			{State: proto.JobRunning},
		},
	}
	if got, want := memoryWaitLine(st), "2 jobs wait for memory while 32.0 GiB are booked and not used (mac 20.0 GiB, box 12.0 GiB)"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	st.Jobs = st.Jobs[1:2]
	if got := memoryWaitLine(st); got != "" {
		t.Fatalf("no job waits for memory: %q", got)
	}
}
