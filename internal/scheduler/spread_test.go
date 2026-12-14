package scheduler

import (
	"fmt"
	"testing"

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
