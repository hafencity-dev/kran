package daemon

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Room is judged in the runtime the job runs in (SPEC §6.3), end to end
// through two daemons with the real scheduler: node b offers a container
// runtime with memory of its own (8 GiB beside the host's 64), and its
// host has 600 MiB of live room over the reserve.

// ownRuntimeCluster starts a and b; in is the reading b takes inside its
// runtime (nil: none). containerOnly: b offers no native runtime, so a
// waiting job's reason is about the container runtime.
func ownRuntimeCluster(t *testing.T, in *proto.RuntimeInside, containerOnly bool) (a, b *testNode) {
	c := newCluster(t, "a", "b")
	a, b = c.nodes["a"], c.nodes["b"]
	a.real, b.real = true, true
	b.exec.runtimes = []proto.Runtime{
		{Kind: proto.RuntimeNative, OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: 16, Mem: 64 << 30, Available: !containerOnly},
		{Kind: proto.RuntimeContainer, OS: "linux", Arch: runtime.GOARCH, CPUs: 8, Mem: 8 << 30, Available: true, Docker: true},
	}
	b.prober.m.MemAvailable = 8<<30 + 600<<20
	// The host figures the rule needs beside the reading: its memory
	// pressure is measured, and nothing of its memory is compressed.
	b.prober.m.MemPressureMeasured, b.prober.m.MemCompressed = true, new(int64)
	b.prober.m.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{
		proto.RuntimeContainer: {MemAvailable: 7 << 30, Inside: in},
	}
	b.start()
	a.start()
	waitFor(t, 10*time.Second, "b online in a's scheduler", func() bool {
		for _, n := range a.daemon().State().Nodes {
			if n.Info.Name == "b" && n.Status == proto.NodeOnline && len(n.Info.Runtimes) == 2 && !n.Metrics.Time.IsZero() {
				return true
			}
		}
		return false
	})
	return a, b
}

func nodeOf(st proto.State, name string) proto.NodeState {
	for _, n := range st.Nodes {
		if n.Info.Name == name {
			return n
		}
	}
	return proto.NodeState{}
}

func TestRuntimeRoomJobRunsInRuntimeWhileHostIsTight(t *testing.T) {
	a, b := ownRuntimeCluster(t, &proto.RuntimeInside{MemTotal: 8 << 30, MemAvailable: 7 << 30, MemFree: 256 << 20}, false)
	ws := workspaceDir(t, map[string]string{"f": "in the runtime\n"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()

	// Both nodes say what a job of each kind gets on b: 600 MiB natively,
	// 6.5 GiB in the runtime (7 GiB available less its 512 MiB headroom).
	for _, n := range []*testNode{a, b} {
		st := nodeOf(n.daemon().State(), "b")
		if st.Free.Mem != 600<<20 {
			t.Errorf("%s: b's host pool free = %d, want %d", n.name, st.Free.Mem, 600<<20)
		}
		if by, ok := st.FreeByRuntime[proto.RuntimeContainer]; !ok || by.Mem != 7<<30-512<<20 {
			t.Errorf("%s: b's room for a container job = %+v (reported %v), want %d", n.name, by, ok, 7<<30-512<<20)
		}
		if len(st.RuntimeGuard) != 0 {
			t.Errorf("%s: b's measured runtime is reported as guarded: %v", n.name, st.RuntimeGuard)
		}
	}

	spec := shSpec(ws, "cat f")
	spec.Req.Node, spec.Req.OS, spec.Req.Mem = "b", proto.OSAny, 2<<30
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Node != "b" || res.exit.Code != 0 || res.out() != "in the runtime\n" {
		t.Fatalf("exit %+v out %q notices %+v", res.exit, res.out(), res.notices)
	}
	if len(res.decisions) == 0 || res.decisions[len(res.decisions)-1].Runtime != proto.RuntimeContainer {
		t.Fatalf("decisions %+v: want the container runtime (2 GiB do not fit b's host)", res.decisions)
	}
	// Its memory cap was bounded by the runtime's memory, not the host's.
	b.exec.mu.Lock()
	got := b.exec.startMemAvail
	b.exec.mu.Unlock()
	if got != 7<<30 {
		t.Errorf("start request: available memory %d, want the runtime's %d", got, int64(7<<30))
	}
}

func TestRuntimeRoomJobWaitsWithoutInsideReading(t *testing.T) {
	a, b := ownRuntimeCluster(t, nil, true)
	// Simulate that b had an inside reading earlier that subsequently went
	// missing/stale: per SPEC §6.3 ("the first reading"), a daemon that has
	// NEVER read inside its VM refuses VM jobs as unread, whereas one whose
	// inside reading failed after the first falls back to the host guard.
	b.daemon().insideSeen.Store(proto.RuntimeContainer, true)
	b.daemon().publishSelf()
	waitFor(t, 5*time.Second, "a sees b unread cleared", func() bool {
		return len(nodeOf(a.daemon().State(), "b").Unread) == 0
	})
	ws := workspaceDir(t, map[string]string{"f": "x\n"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()

	spec := shSpec(ws, "cat f")
	spec.Req.Node, spec.Req.OS, spec.Req.Mem = "b", proto.OSAny, 2<<30
	done := make(chan struct{})
	res := &cliResult{}
	go func() {
		defer close(done)
		runCLIInto(ctx, a.sock(), spec, cliOpts{}, res)
	}()
	// The reason names the bound (the host's live memory) and why it gates a
	// job in the VM.
	want := "(its Linux VM is not measured from inside, so the job must fit b too)"
	var last string
	waitFor(t, 10*time.Second, "the job waits for b's host", func() bool {
		for _, j := range a.daemon().State().Jobs {
			if j.State == proto.JobQueued {
				last = j.Reason
				return strings.Contains(j.Reason, "b has 600 MiB free of its live memory (") && strings.Contains(j.Reason, want)
			}
		}
		return false
	})
	if t.Failed() {
		t.Logf("last reason: %q", last)
	}
	// The guarded room is what the host has.
	bst := nodeOf(a.daemon().State(), "b")
	if by := bst.FreeByRuntime[proto.RuntimeContainer]; by.Mem != 600<<20 {
		t.Errorf("guarded room for a container job on b = %d, want %d", by.Mem, 600<<20)
	}
	// Status carries why, in a few words.
	if g := bst.RuntimeGuard[proto.RuntimeContainer]; g != "not measured from inside" {
		t.Errorf("guard of b's runtime = %q, want %q", g, "not measured from inside")
	}
	cancel()
	<-done
}

func TestRuntimeMemAvailableForCap(t *testing.T) {
	now := time.Now()
	info := proto.NodeInfo{OS: "linux", MemTotal: 64 << 30, Runtimes: []proto.Runtime{
		{Kind: proto.RuntimeNative, OS: "linux", Mem: 64 << 30, Available: true},
		{Kind: proto.RuntimeContainer, OS: "linux", Mem: 64 << 30, Available: true},
	}}
	m := proto.NodeMetrics{Time: now, MemAvailable: 40 << 30, Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{
		proto.RuntimeContainer: {MemAvailable: 40 << 30},
	}}
	// Runtimes on the host's kernel: the host's available memory applies (0).
	for _, k := range []proto.RuntimeKind{proto.RuntimeNative, proto.RuntimeContainer} {
		if got := runtimeMemAvailable(info, k, m); got != 0 {
			t.Errorf("%s on the host's kernel: %d, want 0 (the host's)", k, got)
		}
	}
	// Memory of its own: the runtime's size, its live figure, and the
	// reading from inside while it is good; the smallest counts.
	info.Runtimes[1].Mem = 8 << 30
	m.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{}
	if got := runtimeMemAvailable(info, proto.RuntimeContainer, m); got != 8<<30 {
		t.Errorf("no live figure: %d, want the runtime's size", got)
	}
	m.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{MemAvailable: 6 << 30,
		Inside: &proto.RuntimeInside{Time: now, MemTotal: 8 << 30, MemAvailable: 5 << 30}}
	if got := runtimeMemAvailable(info, proto.RuntimeContainer, m); got != 5<<30 {
		t.Errorf("with a reading from inside: %d, want %d", got, int64(5<<30))
	}
	m.Runtimes[proto.RuntimeContainer].Inside.Time = now.Add(-time.Minute)
	if got := runtimeMemAvailable(info, proto.RuntimeContainer, m); got != 6<<30 {
		t.Errorf("stale reading: %d, want %d", got, int64(6<<30))
	}
	if got := runtimeMemAvailable(info, proto.RuntimeNative, m); got != 0 {
		t.Errorf("native beside it: %d, want 0", got)
	}
}

// Mixed versions on the peer link: an older node's status has no
// free_by_runtime and no reading from inside, and decodes; a newer node's
// status decodes for an older reader with every field it knows unchanged.
func TestRuntimeRoomPeerStatusAcrossVersions(t *testing.T) {
	type oldStatus struct {
		Metrics struct {
			Runtimes map[proto.RuntimeKind]struct {
				CPUBusy      float64 `json:"cpu_busy"`
				MemAvailable int64   `json:"mem_available"`
			} `json:"runtimes"`
		} `json:"metrics"`
		Free      proto.Resources `json:"free"`
		Allocated proto.Resources `json:"allocated"`
		Running   int             `json:"running"`
	}
	st := peerStatus{
		Metrics: proto.NodeMetrics{Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
			MemAvailable: 7 << 30, Inside: &proto.RuntimeInside{Time: time.Now(), MemTotal: 8 << 30, MemAvailable: 7 << 30, MemFree: 1 << 30}}}},
		Free: proto.Resources{CPUs: 4, Mem: 1 << 30}, Allocated: proto.Resources{CPUs: 2, Mem: 2 << 30}, Running: 1,
		FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 3, Mem: 5 << 30}},
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var old oldStatus
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatalf("an older node cannot read a newer node's status: %v", err)
	}
	if old.Free != st.Free || old.Allocated != st.Allocated || old.Running != 1 || old.Metrics.Runtimes[proto.RuntimeContainer].MemAvailable != 7<<30 {
		t.Errorf("an older node reads other values: %+v", old)
	}
	ob, _ := json.Marshal(old)
	var back peerStatus
	if err := json.Unmarshal(ob, &back); err != nil {
		t.Fatalf("a newer node cannot read an older node's status: %v", err)
	}
	if back.FreeByRuntime != nil || back.Metrics.Runtimes[proto.RuntimeContainer].Inside != nil || back.Free != st.Free {
		t.Errorf("a newer node reads an older node's status as %+v", back)
	}
}
