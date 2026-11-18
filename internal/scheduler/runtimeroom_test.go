package scheduler

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Room is judged in the runtime the job runs in (SPEC §6.3). The nodes
// here are "here" (the origin, Linux) and "there" (a peer); a "VM host" is
// a node whose container runtime has memory of its own.

// vmHost is a peer whose container runtime is a Linux VM: 28 CPUs and
// 96 GiB on the host, 24 CPUs and 40 GiB in the VM.
func vmHost(now time.Time) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "darwin", Arch: "arm64", CPUs: 28, PerfCPUs: 20, MemTotal: 96 * gib,
			DiskTotal: 1800 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", CPUs: 28, Mem: 96 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 24, Mem: 40 * gib, Available: true, Docker: true},
			},
		},
		Status:  proto.NodeOnline,
		Accepts: true,
		Reserve: proto.Resources{CPUs: 2, Mem: 8 * gib},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: 80 * gib, CPUBusy: 0.03, DiskFree: 900 * gib,
			Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {CPUBusy: 0.01, MemAvailable: 39 * gib}}},
	}
}

// linuxPeer is a Linux peer whose container runtime runs on its own
// kernel (same size as the host).
func linuxPeer(now time.Time) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "linux", Arch: "arm64", CPUs: 20, PerfCPUs: 20, MemTotal: 64 * gib,
			DiskTotal: 1800 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 20, Mem: 64 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 20, Mem: 64 * gib, Available: true, Docker: true},
			},
		},
		Status:  proto.NodeOnline,
		Accepts: true,
		Reserve: proto.Resources{CPUs: 2, Mem: 8 * gib},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: 60 * gib, CPUBusy: 0.03, DiskFree: 900 * gib,
			Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {CPUBusy: 0.03, MemAvailable: 60 * gib}}},
	}
}

// origin is this node: Linux, native, with little room of its own, so
// that jobs go to the peer or wait.
func origin(now time.Time) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{Name: "here", OS: "linux", Arch: "arm64", CPUs: 8, PerfCPUs: 8, MemTotal: 16 * gib,
			DiskTotal: 500 * gib, SingleCoreScore: 1000},
		Self: true, Status: proto.NodeOnline, Accepts: true,
		Reserve: proto.Resources{CPUs: 2, Mem: 8 * gib},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: 9 * gib, CPUBusy: 0.05, DiskFree: 300 * gib},
	}
}

// inside sets the reading taken inside the node's container runtime.
func inside(n *proto.NodeState, total, avail, free int64) {
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.Inside = &proto.RuntimeInside{Time: n.Metrics.Time, MemTotal: total, MemAvailable: avail, MemFree: free}
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
}

func schedAt(t *testing.T, clk *fakeClock, self string, nodes ...proto.NodeState) *sched {
	t.Helper()
	s := New(Options{Origin: self, Now: clk.Now, Logf: t.Logf}).(*sched)
	for _, n := range nodes {
		s.UpdateNode(n)
	}
	return s
}

func onNode(name string) jobOpt {
	return withReq(func(r *proto.Requirements) { r.Node = name })
}

// tightHost puts two running jobs into the VM of "there" (6 and 8 GiB
// admitted, each using 100 MiB so far) and then lets the host's available
// memory fall to 22.6 GiB: with the 8 GiB reserve the host has 600 MiB of
// live room once the jobs' unused 13.8 GiB count against it. The VM itself
// has 26 GiB unallocated. mut edits the node's state as it is then reported.
func tightHost(t *testing.T, clk *fakeClock, mut func(n *proto.NodeState)) *sched {
	t.Helper()
	s := schedAt(t, clk, "here", origin(clk.Now()), vmHost(clk.Now()))
	for _, j := range []struct {
		id  string
		mem int64
	}{{"run1", 6 * gib}, {"run2", 8 * gib}} {
		if pl := placed(t, s.Submit(newJob(j.id, "a", 2, j.mem, 600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
			t.Fatalf("%s: %+v", j.id, pl)
		}
		s.UpdateJobUsage(j.id, proto.Resources{CPUs: 1, Mem: 100 * mib})
	}
	clk.Advance(30 * time.Second)
	n := vmHost(clk.Now())
	n.Metrics.MemAvailable = fgib(22.6)
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.1, MemAvailable: fgib(38.8)}
	if mut != nil {
		mut(&n)
	}
	s.UpdateNode(n)
	s.UpdateNode(origin(clk.Now()))
	return s
}

// A runtime with memory of its own that has room takes a job although the
// host's live memory would not hold it: the runtime serves the job out of
// memory it already holds, which costs the host nothing new.
func TestRoomInRuntimeAdmitsWhileHostIsTight(t *testing.T) {
	clk := &fakeClock{t0}
	s := tightHost(t, clk, func(n *proto.NodeState) { inside(n, 40*gib, 36*gib, 1*gib) })
	pl := placed(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
	if pl.Node != "there" || pl.Runtime != proto.RuntimeContainer || pl.Alloc.Mem != 8*gib {
		t.Fatalf("%+v", pl)
	}
}

// The same on the target: its own Admit is the second gate.
func TestRoomInRuntimeAdmitOnTargetWhileHostIsTight(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Metrics.MemAvailable = fgib(22.6)
	inside(&n, 40*gib, 36*gib, 512*mib)
	s := schedAt(t, clk, "there", n)
	// A native job takes 14 of the host's 14.6 GiB of live room.
	if _, err := s.Admit(newJob("n0", "x", 2, 14*gib, 60), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("container job with room in its runtime: %v", err)
	}
	// A native job needs the host's own live memory, and the reserve stays.
	_, err := s.Admit(newJob("n", "x", 2, 8*gib, 60), proto.RuntimeNative)
	var ae *AdmitError
	if !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("native job on a host with 100 MiB of room: %v", err)
	}
	if want := "there: needs 2 CPUs and 8.0 GiB, has 22 CPUs and 102 MiB free"; ae.Reason != want {
		t.Errorf("reason\n got %q\nwant %q", ae.Reason, want)
	}
}

// The target's refusal names the pool, like a wait reason.
func TestRoomAdmitRefusalNamesThePool(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Metrics.MemAvailable = fgib(22.6)
	s := schedAt(t, clk, "there", n)
	if _, err := s.Admit(newJob("n0", "x", 2, 14*gib, 60), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	var ae *AdmitError
	_, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer)
	if want := "there: needs 2 CPUs and 8.0 GiB, has 24 CPUs and 614 MiB free (its Linux VM is not measured from inside, so the job must fit there too)"; !errors.As(err, &ae) || ae.Reason != want {
		t.Errorf("host keeps it out\n got %v\nwant %q", err, want)
	}
	// The runtime itself is short (and the host too): the runtime is named.
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{MemAvailable: 6 * gib}
	s = schedAt(t, clk, "there", n)
	_, err = s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer)
	if want := "there: needs 2 CPUs and 8.0 GiB, its Linux VM has 24 CPUs and 6.0 GiB free"; !errors.As(err, &ae) || ae.Reason != want {
		t.Errorf("runtime keeps it out\n got %v\nwant %q", err, want)
	}
}

// Without a reading from inside the runtime the job must fit the host's
// live memory in full, as before; the reason says why.
func TestRoomGuardWhenRuntimeIsNotMeasuredInside(t *testing.T) {
	clk := &fakeClock{t0}
	s := tightHost(t, clk, nil)
	pending(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
	want := "waiting: needs 8.0 GiB, there has 814 MiB free (its Linux VM is not measured from inside, so the job must fit there too)"
	if r := reason(s, "j"); r != want {
		t.Errorf("reason\n got %q\nwant %q", r, want)
	}
}

// A reading older than proto.RuntimeInsideFresh against the sample that
// carries it counts as none.
func TestRoomGuardWhenInsideReadingIsStale(t *testing.T) {
	clk := &fakeClock{t0}
	s := tightHost(t, clk, func(n *proto.NodeState) {
		inside(n, 40*gib, 36*gib, 1*gib)
		rm := n.Metrics.Runtimes[proto.RuntimeContainer]
		rm.Inside.Time = n.Metrics.Time.Add(-proto.RuntimeInsideFresh - time.Second)
		n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	})
	pending(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
	if r := reason(s, "j"); !strings.Contains(r, "is not measured from inside") {
		t.Errorf("reason %q", r)
	}
}

// A host that is short of memory may hold the runtime's pages compressed
// or swapped out: the job must fit the host in full again.
func TestRoomGuardWhenHostIsShortOfMemory(t *testing.T) {
	for name, mut := range map[string]func(n *proto.NodeState){
		"memory pressure": func(n *proto.NodeState) { n.Metrics.MemPressure = 80 },
		"under a tenth available": func(n *proto.NodeState) {
			n.Metrics.MemAvailable = 9 * gib
		},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := tightHost(t, clk, func(n *proto.NodeState) {
				inside(n, 40*gib, 36*gib, 1*gib)
				mut(n)
			})
			pending(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
			if r := reason(s, "j"); !strings.Contains(r, "(there is short of memory, so the job must fit it too)") {
				t.Errorf("reason %q", r)
			}
		})
	}
}

// Free memory inside the runtime may be memory the host has not handed
// over yet: it is charged to the host, and the reason says how much.
func TestRoomFreeMemoryInsideIsChargedToHost(t *testing.T) {
	clk := &fakeClock{t0}
	// 30 GiB free inside: more than the running jobs' 13.8 GiB still to
	// come, so those are charged in full and the new job's 8 GiB as well.
	s := tightHost(t, clk, func(n *proto.NodeState) { inside(n, 40*gib, 36*gib, 30*gib) })
	pending(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
	want := "waiting: needs 8.0 GiB, there has 814 MiB free and its Linux VM would take 8.0 GiB more of it"
	if r := reason(s, "j"); r != want {
		t.Errorf("reason\n got %q\nwant %q", r, want)
	}
}

// However many jobs run in the runtime, together they can take from the
// host at most what is free inside it.
func TestRoomHostChargeIsBoundedByFreeMemoryInside(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Metrics.MemAvailable = 13 * gib // 5 GiB over the reserve
	inside(&n, 40*gib, 38*gib, 4*gib)
	s := schedAt(t, clk, "there", n)
	for _, id := range []string{"a", "b", "c"} {
		if _, err := s.Admit(newJob(id, "o", 2, 8*gib, 600), proto.RuntimeContainer); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	// Host live room: 5 GiB less the 4 GiB the three may take = 1 GiB.
	if free := s.Snapshot().Free["there"].Mem; free != 1*gib {
		t.Fatalf("host pool free = %s, want 1.0 GiB", fmtBytes(free))
	}
	// A native job of 2 GiB does not fit that, one of 1 GiB does.
	if _, err := s.Admit(newJob("n2", "o", 1, 2*gib, 600), proto.RuntimeNative); err == nil {
		t.Error("2 GiB native admitted into 1 GiB of host room")
	}
	if _, err := s.Admit(newJob("n1", "o", 1, 1*gib, 600), proto.RuntimeNative); err != nil {
		t.Errorf("1 GiB native: %v", err)
	}
}

// A runtime that has no room of its own refuses, however much the host
// has; the reason names the runtime.
func TestRoomRuntimeFullWhileHostHasRoom(t *testing.T) {
	for name, withInside := range map[string]bool{"measured inside": true, "not measured": false} {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{t0}
			n := vmHost(t0) // host: 80 GiB available
			n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{MemAvailable: 6 * gib}
			if withInside {
				inside(&n, 40*gib, 5*gib, 1*gib)
			}
			s := schedAt(t, clk, "here", origin(t0), n)
			pending(t, s.Submit(newJob("j", "a", 2, 8*gib, 600, onNode("there"))))
			want := "waiting: needs 8.0 GiB, there's Linux VM has 6.0 GiB free"
			if withInside {
				// 5 GiB available less the VM's own 2 GiB headroom.
				want = "waiting: needs 8.0 GiB, there's Linux VM has 3.0 GiB free"
			}
			if r := reason(s, "j"); r != want {
				t.Errorf("reason\n got %q\nwant %q", r, want)
			}
		})
	}
}

// A native job is admitted against the host pool alone, on a node with or
// without a runtime of its own memory: unchanged.
func TestRoomNativeJobUsesHostPoolOnly(t *testing.T) {
	clk := &fakeClock{t0}
	n := linuxPeer(t0)
	n.Info.Runtimes = n.Info.Runtimes[:1] // native only
	n.Metrics.Runtimes = nil
	n.Metrics.MemAvailable = 8*gib + fgib(1.5)
	s := schedAt(t, clk, "here", origin(t0), n)
	placed(t, s.Submit(newJob("fits", "a", 2, 1*gib, 600, onNode("there"))))
	pending(t, s.Submit(newJob("waits", "a", 2, 2*gib, 600, onNode("there"))))
	if r, want := reason(s, "waits"), "waiting: needs 2.0 GiB, there has 512 MiB free"; r != want {
		t.Errorf("reason\n got %q\nwant %q", r, want)
	}
	if by := s.Snapshot().FreeByRuntime["there"]; len(by) != 0 {
		t.Errorf("a native node reports room per runtime: %v", by)
	}
}

// A container runtime on the host's own kernel shares the host pool: a
// reading from inside changes nothing, and no room per runtime is reported.
func TestRoomContainerOnHostKernelSharesHostPool(t *testing.T) {
	for name, withInside := range map[string]bool{"plain": false, "with a reading from inside": true} {
		t.Run(name, func(t *testing.T) {
			clk := &fakeClock{t0}
			n := linuxPeer(t0)
			n.Self = true
			n.Metrics.MemAvailable = 8*gib + fgib(1.5)
			n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{MemAvailable: 8*gib + fgib(1.5)}
			if withInside {
				inside(&n, 64*gib, 60*gib, 0)
			}
			s := schedAt(t, clk, "there", n)
			if _, err := s.Admit(newJob("fits", "x", 2, 1*gib, 60), proto.RuntimeContainer); err != nil {
				t.Fatalf("1 GiB with 1.5 GiB of host room: %v", err)
			}
			_, err := s.Admit(newJob("waits", "x", 2, 2*gib, 60), proto.RuntimeContainer)
			var ae *AdmitError
			if !errors.As(err, &ae) || ae.Code != "busy" {
				t.Fatalf("2 GiB with 512 MiB of host room: %v", err)
			}
			if want := "there: needs 2 CPUs and 2.0 GiB, has 16 CPUs and 512 MiB free"; ae.Reason != want {
				t.Errorf("reason\n got %q\nwant %q", ae.Reason, want)
			}
			if by := s.Snapshot().FreeByRuntime["there"]; len(by) != 0 {
				t.Errorf("room per runtime reported for a runtime on the host's kernel: %v", by)
			}
		})
	}
}

// Memory of its own is decided by what the engine reports, not by the
// host's OS: a Linux host whose engine sits in a VM gets a pool for it.
func TestRoomEngineInVMOnLinuxHostHasOwnPool(t *testing.T) {
	clk := &fakeClock{t0}
	n := linuxPeer(t0)
	n.Self = true
	n.Info.Runtimes[1].Mem, n.Info.Runtimes[1].CPUs = 16*gib, 8
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{MemAvailable: 15 * gib}
	s := schedAt(t, clk, "there", n)
	// 10 GiB fits the host (52 GiB of room) and the VM (15.2 GiB).
	if _, err := s.Admit(newJob("a", "x", 2, 10*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	// A second one fits the host but not the VM.
	if _, err := s.Admit(newJob("b", "x", 2, 10*gib, 60), proto.RuntimeContainer); err == nil {
		t.Fatal("the engine's VM was overcommitted: the host's memory was taken for the runtime's")
	}
	by := s.Snapshot().FreeByRuntime["there"]
	if got := by[proto.RuntimeContainer].Mem; got != 5*gib {
		t.Errorf("room for a container job = %s, want 5.0 GiB (15 GiB available inside less 10 GiB pending)", fmtBytes(got))
	}
}

// The host's ledger still counts every job: what kran promises on a node
// never exceeds the node, whatever the runtime holds.
func TestRoomHostLedgerCountsJobsInRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Info.MemTotal, n.Info.Runtimes[0].Mem = 48*gib, 48*gib // 40 GiB schedulable
	n.Metrics.MemAvailable = 44 * gib
	inside(&n, 40*gib, 38*gib, 0)
	s := schedAt(t, clk, "there", n)
	if _, err := s.Admit(newJob("native", "x", 2, 30*gib, 60), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Admit(newJob("vm", "x", 2, 12*gib, 60), proto.RuntimeContainer); err == nil {
		t.Fatal("42 GiB promised on a node with 40 GiB schedulable")
	}
	if _, err := s.Admit(newJob("vm2", "x", 2, 10*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("10 GiB beside 30 on 40: %v", err)
	}
}

// The runtime's CPUs are host threads: host CPUs taken by native work
// still keep a job out of the runtime.
func TestRoomHostCPUStillGatesRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Metrics.CPUBusy = 1 // all 28 host CPUs busy outside kran
	inside(&n, 40*gib, 38*gib, 0)
	s := schedAt(t, clk, "there", n)
	if _, err := s.Admit(newJob("c", "x", 8, 2*gib, 60), proto.RuntimeContainer); err == nil {
		t.Fatal("8 CPUs admitted into the VM of a host with no CPU free")
	}
}

// The node's room is reported per pool: the host's for a native job, the
// runtime's for a job in it.
func TestRoomReportedPerRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	s := tightHost(t, clk, func(n *proto.NodeState) { inside(n, 40*gib, 36*gib, 1*gib) })
	snap := s.Snapshot()
	// Host: 22.6 available - 8 reserve - 1 GiB the VM's jobs may still take.
	if got, want := snap.Free["there"].Mem, fgib(13.6); got != want {
		t.Errorf("host pool free = %d, want %d", got, want)
	}
	// VM: 36 available - 2 headroom - 13.8 pending.
	by, ok := snap.FreeByRuntime["there"][proto.RuntimeContainer]
	if want := 36*gib - 2*gib - (14*gib - 200*mib); !ok || by.Mem != want {
		t.Errorf("room for a container job = %d (reported %v), want %d", by.Mem, ok, want)
	}
	// 24 in the VM - 4 allocated - 0.4 busy there beyond the jobs' own 2
	// (the host has 22 free).
	if math.Abs(by.CPUs-19.6) > 1e-9 {
		t.Errorf("CPUs for a container job = %v, want 19.6", by.CPUs)
	}

	// Under the guard the host's live room bounds a container job too.
	clk2 := &fakeClock{t0}
	s2 := tightHost(t, clk2, nil)
	by2 := s2.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer]
	if want := fgib(22.6) - 8*gib - (14*gib - 200*mib); by2.Mem != want {
		t.Errorf("guarded room for a container job = %d, want %d", by2.Mem, want)
	}
}

// A job starving for room in the runtime holds it there; the hold takes
// from the host only what the job would.
func TestRoomHoldForStarvingJobInRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	inside(&n, 40*gib, 38*gib, 0)
	s := schedAt(t, clk, "here", origin(t0), n)
	placed(t, s.Submit(newJob("fill", "a", 2, 20*gib, 3600, onNode("there"))))
	tk := s.Submit(newJob("big", "b", 2, 30*gib, 600, onNode("there")))
	pending(t, tk)
	clk.Advance(3 * time.Minute)
	s.Tick(clk.Now())
	if r := reason(s, "big"); !strings.Contains(r, "there's Linux VM has") || !strings.Contains(r, "next in line on there") {
		t.Errorf("reason %q", r)
	}
	// A job that fits the VM now, but neither ends before the held job can
	// start nor fits beside it afterwards (8 GiB are left then), is kept out …
	long := s.Submit(newJob("long", "c", 2, 10*gib, 7200, onNode("there")))
	pending(t, long)
	// … and a native job of the host is not: the hold costs the host no
	// live memory (nothing is free inside the VM), only its ledger share.
	nat := withReq(func(r *proto.Requirements) { r.Node, r.OS = "there", proto.OSAny })
	if pl := placed(t, s.Submit(newJob("nat", "d", 2, 20*gib, 7200, nat))); pl.Runtime != proto.RuntimeNative {
		t.Errorf("%+v", pl)
	}
	s.Release("fill", nil)
	if pl := placed(t, tk); pl.Runtime != proto.RuntimeContainer {
		t.Errorf("%+v", pl)
	}
}

// A host below its owner's reserve, but not short of memory, takes no
// native job; a job its VM serves from memory it already holds costs the
// host nothing new and is admitted, and the room reported for it is the VM's.
func TestRoomHostBelowItsReserveStillServesFromRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Reserve.Mem = 12 * gib
	n.Metrics.MemAvailable = 10 * gib // 2 GiB under the reserve, over a tenth of 96
	inside(&n, 40*gib, 36*gib, 0)
	s := schedAt(t, clk, "there", n)
	if by := s.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer]; by.Mem != 34*gib {
		t.Errorf("room for a container job = %s, want 34.0 GiB (36 available inside less 2 headroom)", fmtBytes(by.Mem))
	}
	if _, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("a job that takes nothing new from the host: %v", err)
	}
	if _, err := s.Admit(newJob("n", "x", 2, 1*gib, 60), proto.RuntimeNative); err == nil {
		t.Fatal("a native job was admitted into a host below its reserve")
	}
	// With memory free inside, the job would take it from the host: refused.
	inside(&n, 40*gib, 36*gib, 1*gib)
	s = schedAt(t, clk, "there", n)
	_, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer)
	var ae *AdmitError
	if want := "there: needs 2 CPUs and 8.0 GiB, has 26 CPUs and 0 MiB free and its Linux VM would take 1.0 GiB more of it"; !errors.As(err, &ae) || ae.Reason != want {
		t.Errorf("refusal\n got %v\nwant %q", err, want)
	}
	if by := s.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer]; by.Mem != 0 {
		t.Errorf("room for a container job = %s, want none", fmtBytes(by.Mem))
	}
}

// What the host has swapped out may be the runtime's pages: they stay out
// after a shortage has passed and come back when a job touches them. The
// host's used swap is therefore charged like free memory inside the runtime.
func TestRoomHostSwapIsChargedToHost(t *testing.T) {
	clk := &fakeClock{t0}
	n := vmHost(t0)
	n.Self = true
	n.Metrics.MemAvailable = 10 * gib // 2 GiB over the reserve; not short of memory
	n.Metrics.SwapTotal, n.Metrics.SwapUsed = 8*gib, 4*gib
	inside(&n, 40*gib, 36*gib, 0)
	s := schedAt(t, clk, "there", n)
	_, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer)
	var ae *AdmitError
	if want := "there: needs 2 CPUs and 8.0 GiB, has 26 CPUs and 2.0 GiB free and its Linux VM would take 4.0 GiB more of it"; !errors.As(err, &ae) || ae.Reason != want {
		t.Fatalf("4 GiB of host swap in use, 2 GiB of host room\n got %v\nwant %q", err, want)
	}
	// With less swapped out than the host has room for, the job is admitted
	// and the host's room shrinks by that much.
	n.Metrics.SwapUsed = 1 * gib
	s = schedAt(t, clk, "there", n)
	if _, err := s.Admit(newJob("c", "x", 2, 8*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("1 GiB of host swap in use, 2 GiB of host room: %v", err)
	}
	if free := s.Snapshot().Free["there"].Mem; free != 1*gib {
		t.Errorf("host pool free = %s, want 1.0 GiB", fmtBytes(free))
	}
}
