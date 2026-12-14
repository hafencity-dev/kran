package scheduler

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A burst of parallel jobs across two identical idle remote peers spreads
// across both machines via startup pendingCPU + convex load contention rather
// than packing onto a single node until full.
func TestLoadProportionalSpreadFansOutBurstAcrossPeers(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.Metrics.MemAvailable = 8 * gib // origin at reserve -> jobs go remote
	p1 := devmac(t0)
	p1.Info.Name = "peer-a"
	p2 := devmac(t0)
	p2.Info.Name = "peer-b"
	s := newTestSched(t, clk, g, p1, p2)

	counts := map[string]int{}
	for i := 0; i < 6; i++ {
		pl := placed(t, s.Submit(newJob(fmt.Sprintf("j%d", i), "a", 2, 2*gib, 120)))
		counts[pl.Node]++
	}
	if counts["peer-a"] != 3 || counts["peer-b"] != 3 {
		t.Fatalf("expected balanced 3/3 spread across identical peers, got %v", counts)
	}
}

// A burst across heterogeneous peers (28-core vs 10-core) fills them
// proportionally to effective CPU capacity rather than round-robin 1:1.
func TestLoadProportionalSpreadRespectsHeterogeneousCapacity(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.Metrics.MemAvailable = 8 * gib // origin at reserve -> jobs go remote
	big := gx10(t0)
	big.Info.Name = "big"
	big.Info.CPUs = 30 // 28 schedulable after 2 reserve
	big.Capacity.CPUs = 28
	big.Self = false
	big.Link = proto.LinkInfo{Connected: true, RTTMillis: 2, BandwidthBps: 1e9}

	small := gx10(t0)
	small.Info.Name = "small"
	small.Info.CPUs = 12 // 10 schedulable after 2 reserve
	small.Capacity.CPUs = 10
	small.Self = false
	small.Link = proto.LinkInfo{Connected: true, RTTMillis: 2, BandwidthBps: 1e9}

	s := newTestSched(t, clk, g, big, small)
	counts := map[string]int{}
	for i := 0; i < 8; i++ {
		pl := placed(t, s.Submit(newJob(fmt.Sprintf("h%d", i), "a", 2, 2*gib, 120)))
		counts[pl.Node]++
	}
	if counts["big"] <= counts["small"] || counts["small"] == 0 {
		t.Fatalf("expected proportional spread favoring big while using small too, got %v", counts)
	}
}

// Independent origins seeing identical idle peers distribute their first job
// across peers via per-(jobID, node) near-tie hashing instead of thundering-
// herding onto the alphabetically first machine.
func TestNearTieHashBreaksMultiOriginThunderingHerd(t *testing.T) {
	p1 := devmac(t0)
	p1.Info.Name = "alpha"
	p2 := devmac(t0)
	p2.Info.Name = "beta"

	counts := map[string]int{}
	for i := 0; i < 20; i++ {
		clk := &fakeClock{t0}
		g := self(gx10(t0))
		g.Metrics.MemAvailable = 8 * gib
		s := newTestSched(t, clk, g, p1, p2)
		pl := placed(t, s.Submit(newJob(fmt.Sprintf("origin-job-%02d", i), "a", 2, 2*gib, 120)))
		counts[pl.Node]++
	}
	if counts["alpha"] == 0 || counts["beta"] == 0 {
		t.Fatalf("expected independent origins to split near-ties across alpha and beta, got %v", counts)
	}
}

// Review BUG 10: betterFor must satisfy strict weak ordering (irreflexive,
// asymmetric, transitive) for every triple of candidates, including the
// classic 100s / 102s / 104s descending-utilization cycle that broke pairwise
// tolerance comparisons.
func TestNearTieOrderingIsTransitive(t *testing.T) {
	mkCand := func(name string, self bool, total, util, load float64) *cand {
		info := proto.NodeInfo{Name: name, CPUs: 16}
		st := proto.NodeState{Info: info, Capacity: proto.Resources{CPUs: 16}}
		v := &nodeView{
			name: name,
			self: self,
			e:    &nodeEntry{st: st},
			host: pool{
				capCPU:          16,
				measuredBusyCPU: util * 16,
				allocCPU:        load * 16,
			},
		}
		return &cand{
			v:   v,
			rt:  rtView{rt: proto.Runtime{Kind: proto.RuntimeNative, CPUs: 16}},
			run: total,
		}
	}
	cands := []*cand{
		mkCand("a", false, 100, 0.50, 0.50),
		mkCand("b", false, 102, 0.30, 0.30),
		mkCand("c", false, 104, 0.10, 0.10),
		mkCand("d", false, 101.5, 0.31, 0.31),
		mkCand("e", false, 102.9, 0.29, 0.29),
		mkCand("origin", true, 100, 0.40, 0.40),
		mkCand("origin2", true, 102, 0.10, 0.10),
	}
	checkStrictWeak := func(minRemote float64, list []*cand) {
		t.Helper()
		less := func(x, y *cand) bool { return betterFor("job-1", minRemote, x, y) }
		for i, a := range list {
			if less(a, a) {
				t.Fatalf("minRemote=%g: irreflexivity violated for %s", minRemote, a.v.name)
			}
			for j, b := range list {
				if i != j && less(a, b) && less(b, a) {
					t.Fatalf("minRemote=%g: asymmetry violated for (%s, %s)", minRemote, a.v.name, b.v.name)
				}
				for _, c := range list {
					if less(a, b) && less(b, c) && !less(a, c) {
						t.Fatalf("minRemote=%g: transitivity violated: %s < %s < %s, but !(%s < %s)",
							minRemote, a.v.name, b.v.name, c.v.name, a.v.name, c.v.name)
					}
				}
			}
		}
	}
	checkStrictWeak(100.0, cands)
	// Sub-second centisecond-rounding boundary counterexample (0.100 / 0.102 / 0.104):
	// all three round to 10 cs, yet near=true must strictly precede near=false.
	checkStrictWeak(0.100, []*cand{
		mkCand("A", false, 0.100, 0.10, 0.50),
		mkCand("B", false, 0.102, 0.30, 0.35),
		mkCand("C", false, 0.104, 0.20, 0.41),
		mkCand("origin", true, 0.100, 0.25, 0.40),
	})
}

// Review BUG 11: startupPendingCPU must expire after cpuRampWindow (20s) even
// when the host metrics timestamp lags a.at (clock skew), and must always
// subtract fresh live CPU usage so observedKranCPU + pendingCPU never
// double-counts a running job.
func TestStartupPendingCPURespectsAgeBoundAndNeverDoubleCountsLive(t *testing.T) {
	a := &allocation{
		at:     t0,
		res:    proto.Resources{CPUs: 4},
		live:   &proto.Resources{CPUs: 3},
		liveAt: t0.Add(5 * time.Second),
	}
	// Lagging host timestamp (mt before a.at) at age=5s: subtracts fresh live (4 - 3 = 1 CPU).
	laggingMT := t0.Add(-10 * time.Second)
	if got := startupPendingCPU(a, t0.Add(5*time.Second), laggingMT); math.Abs(got-1.0) > 1e-9 {
		t.Fatalf("lagging mt with fresh live (3/4 CPUs): got %.3f, want 1.0 (no double-counting)", got)
	}
	// Lagging host timestamp at age=25s (> 20s cpuRampWindow): MUST be 0!
	if got := startupPendingCPU(a, t0.Add(25*time.Second), laggingMT); got != 0 {
		t.Fatalf("past cpuRampWindow with lagging mt: got %.3f, want 0", got)
	}
}
