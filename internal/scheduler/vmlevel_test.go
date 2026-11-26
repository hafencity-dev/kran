package scheduler

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// macbookTemp is macbook-temp as kran status read it on 2026-11-26 at
// 19:14Z: a 48-GiB Mac with 12.46 GB available, 18.34 GB compressed, 3.6 GB
// of swap used and memorystatus pressure 52; its krunkit VM of 37.75 GB with
// 35.29 GB available inside (9.30 GB free), the test database servers jobs
// left running counted at 6.52 GB (using 1.87 GB); what the VM holds of the
// Mac not measured ("footprint's dirty memory (29510 MiB) and phys_footprint
// (63443 MiB) disagree"). level is macOS's own pressure verdict ("" = not
// read: an older node).
func macbookTemp(now time.Time, level string) proto.NodeState {
	const vmTotal = int64(37752172544)
	compressed := int64(18338906112)
	return proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "darwin", Arch: "arm64", CPUs: 12, PerfCPUs: 8, MemTotal: 51539607552,
			DiskTotal: 994 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", CPUs: 12, Mem: 51539607552, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 11, Mem: vmTotal, Available: true, Docker: true},
			},
		},
		Status: proto.NodeOnline, Accepts: true,
		Lends: []string{proto.LendCPUs, proto.LendMem}, MemByUse: true,
		Reserve: proto.Resources{CPUs: 1, Mem: 1 << 30},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: 12461096960, CPUBusy: 0.03, DiskFree: 450 * gib,
			MemPressure: 52, MemPressureMeasured: true, MemPressureLevel: level, MemCompressed: &compressed, SwapUsed: 3606577152,
			Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
				CPUBusy: 0.03, MemAvailable: 35039632266, OthersBooked: 6521133987, OthersUsed: 1874832913,
				Others: []proto.OtherContainer{{Name: "lokalaise-testpg-dev", Counted: 4048006676, Used: 490314137}},
				Inside: &proto.RuntimeInside{Time: now, MemTotal: vmTotal, MemAvailable: 35288170496, MemFree: 9304064000,
					VMWhy: "footprint's dirty memory (29510 MiB) and phys_footprint (63443 MiB) disagree"}}}},
	}
}

// When what the VM holds of the Mac is not measured, the VM's own room
// decides while macOS says its pressure is normal (SPEC §6.3): today's
// macbook-temp offered about 2 GB for a VM nearly empty inside, because the
// VM's free memory, the Mac's swap and all it compressed were charged to the
// Mac's 12.46 GB available. Now a 20-GiB container job starts there; at warn
// or critical, or from a node that does not say its level (older), the rule
// before holds.
func TestVMRoomFromInsideWhenTheHostLevelIsNormal(t *testing.T) {
	headroom := proto.RuntimeHeadroom(37752172544)
	inside := int64(35288170496) - headroom - (6521133987 - 1874832913)
	for _, tc := range []struct {
		name, level string
		room        func(int64) bool
		fits        bool
	}{
		{"normal", proto.MemLevelNormal, func(r int64) bool { return r == inside }, true},
		{"not read (older node)", "", func(r int64) bool { return r < 8*gib }, false},
		{"warn", proto.MemLevelWarn, func(r int64) bool { return r < 8*gib }, false},
		{"critical", proto.MemLevelCritical, func(r int64) bool { return r < 8*gib }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := schedAt(t, clk, "here", smallOrigin(t0), macbookTemp(t0, tc.level))
			snap := s.Snapshot()
			room := snap.FreeByRuntime["there"][proto.RuntimeContainer].Mem
			if !tc.room(room) {
				t.Fatalf("the VM's room is %s (inside it %s less its headroom and what the servers may take again)", fmtBytes(room), fmtBytes(inside))
			}
			tk := s.Submit(newJob("j", "a", 4, 20*gib, 600, onNode("there")))
			if !tc.fits {
				pending(t, tk)
				return
			}
			if pl := placed(t, tk); pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("j: %+v", pl)
			}
		})
	}
	// Normal, but the Mac short by its other figures (memorystatus above 75):
	// short wins.
	clk := &fakeClock{t0}
	n := macbookTemp(t0, proto.MemLevelNormal)
	n.Metrics.MemPressure = 80
	s := schedAt(t, clk, "here", smallOrigin(t0), n)
	pending(t, s.Submit(newJob("j", "a", 4, 20*gib, 600, onNode("there"))))
}
