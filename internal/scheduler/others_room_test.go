package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The room a Mac's node offers a job in its VM beside the containers jobs
// left running, from its report of 2026-12-01 (a VM of 27.3 GiB, 23.9 GiB
// of it available inside; six test database servers and 21 small
// containers; no job placed here): with the figures the older node reported
// and with those this version counts for the same containers (metrics,
// TestTheMacCase). "vm" is the room with memory to spare on the machine, so
// the VM's own figures bind; "machine" with the 13.3 GiB the Mac had
// available at that read, which bound it too (less the 1 GiB it keeps).
func TestTheRoomBesideContainersCountedByWhatTheyHold(t *testing.T) {
	const vm, avail, free = 29363388416, 25684148224, 15404081152
	const peaks, held = 12966466346, 2071547078
	const machine = 14233337856 - gib
	node := func(now time.Time, o proto.RuntimeMetrics, spare bool) proto.NodeState {
		n := vmHost(now)
		n.Info.Runtimes[1].Mem = vm
		n.Reserve.Mem = gib
		n.Lends, n.MemByUse = []string{proto.LendCPUs, proto.LendMem}, true
		// What the stats witness takes off the VM's memory.
		o.MemAvailable = vm - o.MemAvailable
		n.Metrics.Runtimes[proto.RuntimeContainer] = o
		if !spare {
			n.Info.MemTotal = 48 * gib
			n.Metrics.MemAvailable = machine + gib
		}
		inside(&n, vm, avail, free)
		n.Metrics.MemPressureLevel = proto.MemLevelNormal
		return n
	}
	// this version reports on a fresh read what is given back, and on a
	// stale one nothing, with the same use for 3 minutes; MemAvailable holds
	// what is taken off.
	now := func(booked, lent int64) proto.RuntimeMetrics {
		return proto.RuntimeMetrics{OthersBooked: booked, OthersUsed: held, OthersLent: lent, MemAvailable: held}
	}
	for _, tc := range []struct {
		name                 string
		rm                   proto.RuntimeMetrics
		counted, room, bound int64
	}{
		{"older node, fresh read", proto.RuntimeMetrics{OthersBooked: 12977925246, OthersUsed: 2067062050, OthersLent: 2320163143, MemAvailable: vm - 26996517517},
			10657762103, 15625278751, machine}, // 9.93 GiB counted, 14.55 GiB room
		{"older node, stale read", proto.RuntimeMetrics{OthersBooked: 12977925246},
			12977925246, 11238053558, 11238053558}, // 12.09, 10.47
		{"peaks as held now", now(held, 0), held, 24215978804, machine},                                   // 1.93, 22.55
		{"peaks as counted before, two wakes", now(peaks, 2451024608), 10515441738, 15772084144, machine}, // 9.79, 14.69
		{"peaks as counted before, one wake", now(peaks, 5933264009), 7033202337, 19254323545, machine},   // 6.55, 17.93
		{"peaks as counted before, none kept", now(peaks, 9651042219), 3315424127, 22972101755, machine},  // 3.09, 21.39
		{"peaks as counted before, the node books by asks", now(peaks, 0), peaks, 13321059536, machine},   // 12.08, 12.41
		{"peaks as counted before, stale read", now(peaks, 0), peaks, 13321059536, machine},               // 12.08, 12.41
	} {
		for _, host := range []struct {
			spare bool
			room  int64
		}{{true, tc.room}, {false, min(tc.room, tc.bound)}} {
			n := node(t0, tc.rm, host.spare)
			if strings.HasSuffix(tc.name, "books by asks") {
				n.Lends = []string{proto.LendCPUs}
			}
			snap := schedAt(t, &fakeClock{t0}, "here", smallOrigin(t0), n).Snapshot()
			counted, room := snap.OthersCounted["there"][proto.RuntimeContainer], snap.FreeByRuntime["there"][proto.RuntimeContainer].Mem
			if counted != tc.counted || room != host.room {
				t.Errorf("%s (memory to spare %v): counted %d, room %d; want %d, %d", tc.name, host.spare, counted, room, tc.counted, host.room)
			}
		}
	}
}
