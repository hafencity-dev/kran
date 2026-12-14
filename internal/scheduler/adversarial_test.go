package scheduler

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Adversarial Scenario 1: 3 independent origins + 1 target under stale
// snapshots bursting 100 jobs. Every placement targeting t1 must pass the
// authoritative target.Admit(); target invariants (CPU, memory, slots) must
// never be oversubscribed, and transient busy rejections must never bench t1
// for 60s or trip its circuit breaker — all 102 jobs drain cleanly to completion.
func TestAdversarialThreeOriginsStaleSnapshotBurst(t *testing.T) {
	clk := &fakeClock{t0}
	mkTarget := func(now time.Time) proto.NodeState {
		return proto.NodeState{
			Info: proto.NodeInfo{
				Name: "t1", OS: "linux", Arch: "amd64", CPUs: 18, MemTotal: 40 * gib, SingleCoreScore: 1000,
				Runtimes: []proto.Runtime{{Kind: proto.RuntimeNative, OS: "linux", Arch: "amd64", CPUs: 18, Mem: 40 * gib, Available: true}},
			},
			Status:   proto.NodeOnline,
			Accepts:  true,
			Reserve:  proto.Resources{CPUs: 2, Mem: 8 * gib},
			Capacity: proto.Resources{CPUs: 16, Mem: 32 * gib},
			Metrics:  proto.NodeMetrics{Time: now, MemAvailable: 38 * gib, DiskFree: 200 * gib},
			Slots:    &proto.SlotState{PerRepo: 8},
		}
	}
	targetSched := New(Options{Origin: "t1", Now: clk.Now}).(*sched)
	tState := mkTarget(clk.Now())
	tState.Self = true
	targetSched.UpdateNode(tState)

	// Three small origins (cannot fit 4 CPU / 8 GiB jobs locally, forcing all
	// 102 jobs to compete for t1 with stale snapshots).
	origins := make([]*sched, 3)
	for i := range origins {
		name := fmt.Sprintf("o%d", i+1)
		oSelf := smallOrigin(t0)
		oSelf.Info.Name = name
		oSelf.Info.CPUs = 2
		oSelf.Capacity = proto.Resources{CPUs: 2, Mem: 2 * gib}
		oSelf.Metrics.MemAvailable = 2 * gib
		rem := mkTarget(t0)
		rem.Self = false
		origins[i] = schedAt(t, clk, name, oSelf, rem)
	}

	type pendingJob struct {
		origin int
		job    *proto.Job
		tk     Ticket
	}
	var queue []*pendingJob
	for i := 0; i < 102; i++ {
		oi := i % 3
		j := newJob(fmt.Sprintf("b%03d", i), "repoA", 4, 8*gib, 120)
		j.Spec.Workspace.RepoID = "repoA"
		queue = append(queue, &pendingJob{origin: oi, job: j, tk: origins[oi].Submit(j)})
	}

	type running struct {
		origin int
		id     string
	}
	var active []running
	completed := 0
	busyRejects := 0

	publishSnapshot := func(now time.Time) {
		snap := targetSched.Snapshot()
		rem := mkTarget(now)
		rem.Self = false
		rem.Allocated = snap.Allocated["t1"]
		rem.AllocatedJobs = snap.Jobs["t1"]
		rem.Running = snap.Running["t1"]
		rem.Metrics.MemAvailable = max(int64(8*gib), 38*gib-rem.Allocated.Mem)
		rem.Metrics.CPUBusy = min(100, 100*rem.Allocated.CPUs/float64(rem.Info.CPUs))
		for _, o := range origins {
			o.UpdateNode(rem)
		}
	}

	for step := 0; step < 300 && completed < len(queue); step++ {
		// Try admitting any newly placed tickets against authoritative targetSched.
		// Deliberately DO NOT refresh snapshots between origins in the same wave
		// so all 3 origins race with stale snapshots!
		for _, p := range queue {
			if p.tk == nil {
				continue
			}
			pl, ok := isPlaced(p.tk)
			if !ok {
				continue
			}
			if pl.Node != "t1" {
				t.Fatalf("unexpected placement node %s for %s", pl.Node, p.job.Spec.ID)
			}
			_, err := targetSched.Admit(p.job, pl.Runtime)
			if err != nil {
				var ae *AdmitError
				if !errors.As(err, &ae) || ae.Code != "busy" {
					t.Fatalf("unexpected non-busy admit error for %s: %v", p.job.Spec.ID, err)
				}
				busyRejects++
				p.tk = origins[p.origin].Reject(p.job.Spec.ID, "t1", err)
				continue
			}
			p.tk = nil
			active = append(active, running{origin: p.origin, id: p.job.Spec.ID})
		}

		// Assert target authoritative admission invariants after every wave!
		snap := targetSched.Snapshot()
		alloc := snap.Allocated["t1"]
		if alloc.Mem > 32*gib {
			t.Fatalf("step %d: target memory oversubscribed: %s > 32 GiB", step, fmtBytes(alloc.Mem))
		}
		if alloc.CPUs > 16*cpuOvercommit+1e-6 {
			t.Fatalf("step %d: target CPU oversubscribed: %.2f > %.2f", step, alloc.CPUs, 16*cpuOvercommit)
		}
		if snap.Running["t1"] > 8 {
			t.Fatalf("step %d: target exceeded 8 repo slots: running=%d", step, snap.Running["t1"])
		}

		// No origin may open a circuit breaker due to transient busy rejections.
		for i, o := range origins {
			o.mu.Lock()
			fails := o.nodes["t1"].brk.fails
			o.mu.Unlock()
			if fails != 0 {
				t.Fatalf("origin o%d recorded %d breaker failures on transient busy rejections", i+1, fails)
			}
		}

		// Advance clock briefly (2s — far less than old 60s backoff!) and finish
		// active batch, then push a refreshed snapshot to all 3 origins.
		clk.Advance(2 * time.Second)
		for _, r := range active {
			targetSched.Release(r.id, nil)
			origins[r.origin].Release(r.id, nil)
			completed++
		}
		active = active[:0]
		publishSnapshot(clk.Now())
		for _, o := range origins {
			o.Tick(clk.Now())
		}
	}

	if completed != len(queue) {
		t.Fatalf("only %d/%d jobs completed (busyRejects=%d)", completed, len(queue), busyRejects)
	}
	if busyRejects == 0 {
		t.Fatalf("expected stale-snapshot races to produce busy rejections against target Admit, got 0")
	}
}

// Adversarial Scenario 5: Late RAM spike OOM prevention via MemCurve.
// Three running jobs each show only 50 MiB live at t=10s, but their family's
// remaining-peak MemCurve shows an upcoming 8 GiB spike at t=30..60s.
// A 4th job (even restartable!) must NOT be admitted on the 28 GiB usable node
// until the running jobs age past the spike, preventing a 32 GiB simultaneous OOM.
func TestAdversarialLateRAMSpikeBlockedByMemCurve(t *testing.T) {
	clk := &fakeClock{t0}
	// Remaining-peak buckets (0..15s, 15..30s, 30..60s, 60..120s):
	// spike of 8 GiB occurs in bucket 2 (30..60s), then drops to 1 GiB in bucket 3 (60..120s).
	spikeCurve := []int64{8 * gib, 8 * gib, 8 * gib, 1 * gib}

	node := lender(t0)
	node.Info.MemTotal = 32 * gib
	node.Reserve = proto.Resources{CPUs: 2, Mem: 4 * gib}
	node.Capacity = proto.Resources{CPUs: 14, Mem: 28 * gib}
	node.AskLimit = &proto.Resources{CPUs: 42, Mem: int64(1.5 * float64(28*gib))}
	node.Metrics.MemAvailable = 30 * gib
	node.Self = true

	s := schedAt(t, clk, "there", node)

	// Admit 3 jobs with the late-spike MemCurve (3 × 8 GiB = 24 GiB on 28 GiB node).
	for i := 1; i <= 3; i++ {
		j := newJob(fmt.Sprintf("s%d", i), "x", 2, 8*gib, 180, curve(spikeCurve), rerunnable())
		if _, err := s.Admit(j, proto.RuntimeNative); err != nil {
			t.Fatalf("admit s%d: %v", i, err)
		}
	}

	// At t=10s, all 3 jobs currently use only 50 MiB (real memory looks almost
	// empty: 29.8 GiB available!). MemCurve MUST still book each at 8 GiB
	// remaining peak, so a 4th 8 GiB restartable job is refused!
	clk.Advance(10 * time.Second)
	for i := 1; i <= 3; i++ {
		s.UpdateJobUsage(fmt.Sprintf("s%d", i), proto.Resources{CPUs: 1, Mem: 50 << 20})
	}
	node.Metrics.Time = clk.Now()
	node.Metrics.MemAvailable = 29 * gib
	s.UpdateNode(node)

	j4 := newJob("s4", "x", 2, 8*gib, 180, curve(spikeCurve), rerunnable())
	if pl, err := s.Admit(j4, proto.RuntimeNative); err == nil {
		t.Fatalf("s4 admitted during pre-spike low-usage window (%+v): would cause 32 GiB OOM at t=40s!", pl)
	}

	// At t=75s (65s after first reading -> bucket 3, remaining peak = 1 GiB each),
	// the running jobs are past their spike and safely lend memory -> s4 fits!
	clk.Advance(65 * time.Second)
	for i := 1; i <= 3; i++ {
		s.UpdateJobUsage(fmt.Sprintf("s%d", i), proto.Resources{CPUs: 1, Mem: 50 << 20})
	}
	node.Metrics.Time = clk.Now()
	node.Metrics.MemAvailable = 29 * gib
	s.UpdateNode(node)

	if _, err := s.Admit(j4, proto.RuntimeNative); err != nil {
		t.Fatalf("s4 should fit once running jobs aged past the spike (t=75s): %v", err)
	}
}

// Adversarial Scenario 2: Multi-origin heterogeneous spread under staggered
// bursts. Two independent origins burst 20 jobs across 3 heterogeneous peers
// (big 32c, mid 16c, small 8c); every peer receives work proportional to its
// capacity without herding onto one peer.
func TestAdversarialSpreadConvergesUnderStaggeredBursts(t *testing.T) {
	clk := &fakeClock{t0}
	mkPeer := func(name string, cpus float64, memGiB int64) proto.NodeState {
		return proto.NodeState{
			Info: proto.NodeInfo{
				Name: name, OS: "linux", Arch: "amd64", CPUs: int(cpus) + 2, MemTotal: (memGiB + 4) * gib, SingleCoreScore: 1000,
				Runtimes: []proto.Runtime{{Kind: proto.RuntimeNative, OS: "linux", Arch: "amd64", CPUs: int(cpus) + 2, Mem: (memGiB + 4) * gib, Available: true}},
			},
			Status:   proto.NodeOnline,
			Accepts:  true,
			Reserve:  proto.Resources{CPUs: 2, Mem: 4 * gib},
			Capacity: proto.Resources{CPUs: cpus, Mem: memGiB * gib},
			Metrics:  proto.NodeMetrics{Time: t0, MemAvailable: (memGiB + 2) * gib, DiskFree: 200 * gib},
			Slots:    &proto.SlotState{PerRepo: 16},
		}
	}
	originSelf := func(name string) proto.NodeState {
		o := smallOrigin(t0)
		o.Info.Name = name
		o.Info.CPUs = 2
		o.Capacity = proto.Resources{CPUs: 2, Mem: 2 * gib}
		o.Metrics.MemAvailable = 2 * gib
		return o
	}

	s1 := schedAt(t, clk, "o1", originSelf("o1"), mkPeer("big", 32, 64), mkPeer("mid", 16, 32), mkPeer("small", 8, 16))
	s2 := schedAt(t, clk, "o2", originSelf("o2"), mkPeer("big", 32, 64), mkPeer("mid", 16, 32), mkPeer("small", 8, 16))

	counts := map[string]int{}
	for i := 0; i < 10; i++ {
		pl1 := placed(t, s1.Submit(newJob(fmt.Sprintf("o1-%d", i), "r", 2, 2*gib, 120)))
		counts[pl1.Node]++
		pl2 := placed(t, s2.Submit(newJob(fmt.Sprintf("o2-%d", i), "r", 2, 2*gib, 120)))
		counts[pl2.Node]++
	}
	if counts["big"] == 0 || counts["mid"] == 0 || counts["small"] == 0 {
		t.Fatalf("expected all 3 peers to receive work, got %v", counts)
	}
	if !(counts["big"] >= counts["mid"] && counts["mid"] >= counts["small"]) {
		t.Fatalf("expected load-proportional spread (big >= mid >= small), got %v", counts)
	}
}
