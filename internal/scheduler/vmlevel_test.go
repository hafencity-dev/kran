package scheduler

import (
	"strings"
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
// decides while macOS says its pressure is normal (SPEC §6.3), and the VM's
// jobs not read yet are bounded by the Mac's available memory above its
// reserve: today's macbook-temp offered about 2 GB for a VM nearly empty
// inside, because the VM's free memory, the Mac's swap and all it
// compressed, and the test servers' peaks, were charged to the Mac's 12.46
// GB available. Now a 10-GiB container job starts there (11.4 GB above the
// reserve); at warn or critical, or from a node that does not say its level
// (older), the rule before holds.
func TestVMRoomFromInsideWhenTheHostLevelIsNormal(t *testing.T) {
	headroom := proto.RuntimeHeadroom(37752172544)
	inside := int64(35288170496) - headroom - (6521133987 - 1874832913)
	aboveReserve := int64(12461096960) - 1<<30
	for _, tc := range []struct {
		name, level string
		room        func(int64) bool
		fits        bool
	}{
		{"normal", proto.MemLevelNormal, func(r int64) bool { return r == min(inside, aboveReserve) }, true},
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
			tk := s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there")))
			if !tc.fits {
				pending(t, tk)
				return
			}
			if pl := placed(t, tk); pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("j: %+v", pl)
			}
			// The cap: j is not read yet, so a second 10-GiB job would take
			// the Mac below its reserve (20 GiB of 11.4 GB) and waits,
			// though the VM has room for it.
			pending(t, s.Submit(newJob("k", "a", 4, 10*gib, 600, onNode("there"))))
			if r := reason(s, "k"); !strings.Contains(r, "of its live memory") {
				t.Fatalf("k waits for %q, want the Mac's live memory", r)
			}
		})
	}
	// One job larger than the Mac has above its reserve waits too.
	clk0 := &fakeClock{t0}
	s0 := schedAt(t, clk0, "here", smallOrigin(t0), macbookTemp(t0, proto.MemLevelNormal))
	pending(t, s0.Submit(newJob("big", "a", 4, 12*gib, 600, onNode("there"))))
	// Normal, but the Mac short by its other figures (memorystatus above 75):
	// short wins.
	clk := &fakeClock{t0}
	n := macbookTemp(t0, proto.MemLevelNormal)
	n.Metrics.MemPressure = 80
	s := schedAt(t, clk, "here", smallOrigin(t0), n)
	pending(t, s.Submit(newJob("j", "a", 4, 10*gib, 600, onNode("there"))))
}

// A Mac's VM disk is judged by its own reading (SPEC §6.3): on 2026-11-26
// a job on macbook-temp ended "no space left on device" with the krunkit
// VM's 160-GiB disk full while the Mac had 450 GiB free. With the VM's
// disk below the floor no container job is placed there and the node's own
// admission refuses one.
func TestVMDiskBelowTheFloorTakesNoContainerJob(t *testing.T) {
	full := func(now time.Time) proto.NodeState {
		n := macbookTemp(now, proto.MemLevelNormal)
		rm := n.Metrics.Runtimes[proto.RuntimeContainer]
		in := *rm.Inside
		in.DiskFree, in.DiskTotal = 3*gib, 160*gib
		rm.Inside = &in
		n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		return n
	}
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), full(t0))
	tk := s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there")))
	pending(t, tk)
	if r := reason(s, "c"); !strings.Contains(r, "Linux VM's disk almost full (3.0 GiB free)") {
		t.Fatalf("reason %q", r)
	}
	// The node's own admission says the same.
	st := full(t0)
	st.Info.Name = "there"
	ts := New(Options{Origin: "there", Now: clk.Now, Logf: t.Logf}).(*sched)
	ts.UpdateNode(st)
	if _, err := ts.Admit(newJob("d", "a", 2, 2*gib, 600), proto.RuntimeContainer); err == nil || !strings.Contains(err.Error(), "disk almost full") {
		t.Fatalf("admit: %v, want refused for the VM's disk", err)
	}
	// With room on the VM's disk the job starts there.
	ok := func(now time.Time) proto.NodeState {
		n := full(now)
		n.Metrics.Runtimes[proto.RuntimeContainer].Inside.DiskFree = 60 * gib
		return n
	}
	s = schedAt(t, clk, "here", smallOrigin(t0), ok(t0))
	if pl := placed(t, s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("c: %+v", pl)
	}
}

// macOS's own verdict makes the Mac short also where what the VM holds is
// measured (review): fully grown, the VM serves a 20-GiB job from memory
// it holds, so at normal the job starts; at warn or critical the Mac is
// short, the job must fit the Mac's 11.5 GB above its reserve in full, and
// waits.
func TestMacPressureLevelWarnIsShort(t *testing.T) {
	for _, tc := range []struct {
		level string
		fits  bool
	}{{proto.MemLevelNormal, true}, {proto.MemLevelWarn, false}, {proto.MemLevelCritical, false}, {"", true}} {
		t.Run("level "+tc.level, func(t *testing.T) {
			n := macbookTemp(t0, tc.level)
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			in := *rm.Inside
			in.VMTouched, in.VMWhy = in.MemTotal, "" // fully grown, measured
			rm.Inside = &in
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
			clk := &fakeClock{t0}
			s := schedAt(t, clk, "here", smallOrigin(t0), n)
			tk := s.Submit(newJob("j", "a", 4, 20*gib, 600, onNode("there")))
			if !tc.fits {
				pending(t, tk)
				if r := reason(s, "j"); !strings.Contains(r, "is short of memory") {
					t.Fatalf("reason %q", r)
				}
				return
			}
			placed(t, tk)
		})
	}
}
