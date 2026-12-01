package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// Whether a job may be started again when kran's lending ends it (SPEC
// §6.1 step 8, review A N5): the origin's [submit] rerun_evicted is the
// outer bound and the repository's .kran.toml must opt in (its
// rerun_evicted, or the matching rule's), so a machine-wide switch alone
// never makes a deploy restartable; --rerun-evicted is the caller's word
// for one job, --no-rerun-evicted forbids it.
func TestBuildSpecRerunEvicted(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name      string
		cfg, repo bool
		rule      *bool
		flagYes   bool
		flagNo    bool
		want, bad bool
	}{
		{name: "default"},
		{name: "origin only", cfg: true},
		{name: "repository only", repo: true},
		{name: "origin and repository", cfg: true, repo: true, want: true},
		{name: "a rule says no", cfg: true, repo: true, rule: &no},
		{name: "a rule says yes", cfg: true, rule: &yes, want: true},
		{name: "a rule without the origin", rule: &yes},
		{name: "the flag alone", flagYes: true, want: true},
		{name: "--no-rerun-evicted over both", cfg: true, repo: true, flagNo: true},
		{name: "both flags", flagYes: true, flagNo: true, bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput("make", "deploy")
			cfg := config.Defaults()
			cfg.Submit.RerunEvicted = tc.cfg
			in.Config = &cfg
			pc := &workspace.ProjectConfig{RerunEvicted: tc.repo}
			if tc.rule != nil {
				pc.Rules = []workspace.Rule{{Match: "make*", RerunEvicted: tc.rule}}
			}
			in.Project = func(root string) (*workspace.ProjectConfig, error) { return pc, nil }
			in.Flags.RerunEvicted, in.Flags.NoRerunEvicted = tc.flagYes, tc.flagNo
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
			Message: "mac's Linux VM ran short of memory other jobs had lent this job, and the kernel ended it there (kran's lending, not the command); attempt 2 starts, never on borrowed memory"})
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
		s.push(proto.FrameNotice, proto.Notice{Kind: "rerun", JobID: "jl", Message: "here ran short of memory other jobs had lent this job; attempt 2 starts, never on borrowed memory"})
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

// kran status says, while jobs wait for CPUs, how many CPUs the running jobs
// booked and do not use, per machine, the most first (SPEC §6.3).
func TestStatusSaysCPUsBookedAndNotUsed(t *testing.T) {
	st := proto.State{
		Nodes: []proto.NodeState{
			{Info: proto.NodeInfo{Name: "mac"}, Allocated: proto.Resources{CPUs: 6}, InUse: &proto.Resources{CPUs: 3}},
			{Info: proto.NodeInfo{Name: "box"}, Allocated: proto.Resources{CPUs: 21}, Booked: &proto.Resources{CPUs: 10.1}, InUse: &proto.Resources{CPUs: 3.6}},
			{Info: proto.NodeInfo{Name: "busy"}, Allocated: proto.Resources{CPUs: 4}, InUse: &proto.Resources{CPUs: 4}},
			{Info: proto.NodeInfo{Name: "old"}, Allocated: proto.Resources{CPUs: 8}},
		},
		Jobs: []proto.Job{
			{State: proto.JobQueued, WaitFor: proto.WaitCPUs},
			{State: proto.JobQueued, WaitFor: proto.WaitMemory},
			{State: proto.JobQueued, WaitFor: proto.WaitCPUs},
		},
	}
	if got, want := cpuWaitLine(st), "2 jobs wait for CPUs while 9.5 CPUs are booked and not used (box 6.5, mac 3)"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	st.Jobs = st.Jobs[1:2]
	if got := cpuWaitLine(st); got != "" {
		t.Fatalf("no job waits for CPUs: %q", got)
	}
}

// kran status shows per machine how many jobs kran's memory lending ended
// there today, and --json carries the count (review A, N6).
func TestStatusCountsEvictionsPerMachine(t *testing.T) {
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "mac"}, Status: proto.NodeOnline, EvictedToday: 2},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	if got := out.String(); !strings.Contains(got, "2 jobs ended for lent memory today") || strings.Count(got, "memory today") != 1 {
		t.Fatalf("status:\n%s", got)
	}
	b, _ := json.Marshal(st.Nodes[1])
	if !strings.Contains(string(b), `"evicted_today":2`) {
		t.Fatalf("json %s", b)
	}
}

// Review A delta, D1 (probe P4): a rule's rerun_evicted = false wins over
// every other rule that matches the command, an earlier general one too: a
// repository with rerun_evicted = true, a first rule `*` for sizes and a
// later `./deploy.sh*` with rerun_evicted = false never restarts a deploy,
// and still restarts its other commands.
func TestRerunExclusionWinsOverAnEarlierMatchingRuleGuard(t *testing.T) {
	no := false
	pc := &workspace.ProjectConfig{RerunEvicted: true, Rules: []workspace.Rule{
		{Match: "*", CPUs: 2},
		{Match: "./deploy.sh*", RerunEvicted: &no},
	}}
	cfg := config.Defaults()
	cfg.Submit.RerunEvicted = true
	for _, tc := range []struct {
		argv []string
		want bool
	}{
		{[]string{"./deploy.sh", "prod"}, false},
		{[]string{"go", "test", "./..."}, true},
	} {
		in := testInput(tc.argv...)
		in.Config = &cfg
		in.Project = func(root string) (*workspace.ProjectConfig, error) { return pc, nil }
		spec, err := BuildSpec(context.Background(), in)
		if err != nil || spec.Req.RerunEvicted != tc.want {
			t.Fatalf("%v: %v, restartable %v, want %v", tc.argv, err, spec.Req.RerunEvicted, tc.want)
		}
	}
}

// kran status keeps kran's three kinds of end apart (review, records):
// lending ends ("for lent memory"), ends because the machine ran out of
// memory as a whole, and hold ends (holdloan_test); and it lists the
// containers that are not kran's a machine counts, at their peak, with the
// job that created one through kran's proxy, so the owner sees why it
// lends less. --json carries both.
func TestStatusShowsMachineOOMEndsAndCountedContainers(t *testing.T) {
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, EvictedToday: 1, RuntimeOOMToday: 3, OwnCapToday: 2,
			Metrics: proto.NodeMetrics{Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
				OthersBooked: 2560 << 20,
				Others: []proto.OtherContainer{
					{Name: "db-dev-twin", Counted: 1792 << 20, CreatedBy: "0hpzz1"},
					{Name: "db-dev", Counted: 512 << 20, CreatedBy: "0hpzz1"},
					{Name: "db-gate1", Counted: 128 << 20},
					{Name: "db-gate2", Counted: 128 << 20},
				}}}}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	got := out.String()
	for _, want := range []string{
		"1 job ended for lent memory today",
		"3 jobs ended as the machine ran out of memory today",
		"2 jobs hit their own memory cap today",
		"counts 4 containers jobs created at their peak, 2.5 GiB: db-dev-twin 1.8 GiB (made by job 0hpzz1), db-dev 512.0 MiB (made by job 0hpzz1), db-gate1 128.0 MiB, 1 more",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks %q:\n%s", want, got)
		}
	}
	// A container at rest (SPEC §6.3) shows its booking beside its peak.
	rm := st.Nodes[1].Metrics.Runtimes[proto.RuntimeContainer]
	rm.OthersLent, rm.Others[0].Lends, rm.Others[1].Lends, rm.Others[2].Lends = 64<<20, 1280<<20, 256<<20, 64<<20
	st.Nodes[1].Metrics.Runtimes[proto.RuntimeContainer] = rm
	out.Reset()
	a.printStatus(st, time.Now())
	if want := "counts 4 containers jobs created at their peak, 2.5 GiB (64.0 MiB of it given back at rest): db-dev-twin 1.8 GiB (at rest, kept at its peak for a wake, made by job 0hpzz1), db-dev 512.0 MiB (at rest, kept at its peak for a wake, made by job 0hpzz1), db-gate1 128.0 MiB (at rest, booked at 64.0 MiB)"; !strings.Contains(out.String(), want) {
		t.Fatalf("status lacks %q:\n%s", want, out.String())
	}
	b, _ := json.Marshal(st.Nodes[1])
	if !strings.Contains(string(b), `"runtime_oom_today":3`) || !strings.Contains(string(b), `"own_cap_today":2`) || !strings.Contains(string(b), `"created_by":"0hpzz1"`) {
		t.Fatalf("json %s", b)
	}
}

// kran status shows how often the link to a machine dropped today, so a
// flaky link is visible; a calm link and this machine say nothing.
func TestStatusCountsLinkDropsPerMachine(t *testing.T) {
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "pc"}, Status: proto.NodeOnline, Link: proto.LinkInfo{Connected: true, DropsToday: 4}},
		{Info: proto.NodeInfo{Name: "mac"}, Status: proto.NodeOnline, Link: proto.LinkInfo{Connected: true}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	got := out.String()
	if strings.Count(got, "link dropped") != 1 || !strings.Contains(got, "link dropped 4 times today") {
		t.Fatalf("status:\n%s", got)
	}
	b, _ := json.Marshal(st.Nodes[1].Link)
	if !strings.Contains(string(b), `"drops_today":4`) {
		t.Fatalf("json %s", b)
	}
}
