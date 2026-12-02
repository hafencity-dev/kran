package scheduler

import (
	"errors"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// shortMac is macbook-temp on 2026-12-02 01:13Z: a 48 GiB Mac at memory
// pressure level warn (52 % free by macOS, 12.9 GiB available by kran's
// reading), nothing of kran's running, and ten test database servers jobs
// left in its Linux VM: peaks 19.2 GiB, 2.4 GiB held, 8.6 GiB of the peaks
// given back by those at rest (the two largest kept for a wake).
func shortMac() proto.NodeState {
	compressed := int64(3 * gib)
	return proto.NodeState{
		Info: proto.NodeInfo{Name: "mbt", OS: "darwin", Arch: "arm64", CPUs: 12, MemTotal: 48 * gib, DiskTotal: 900 * gib,
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", CPUs: 12, Mem: 48 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 11, Mem: 35 * gib, Available: true, Docker: true},
			}},
		Self: true, Status: proto.NodeOnline, Accepts: true,
		Reserve:  proto.Resources{CPUs: 1, Mem: 1 * gib},
		Lends:    []string{proto.LendCPUs, proto.LendMem},
		MemByUse: true,
		Metrics: proto.NodeMetrics{Time: t0, MemAvailable: 12*gib + 900<<20, MemPressure: 48, MemPressureLevel: proto.MemLevelWarn,
			MemPressureMeasured: true, MemCompressed: &compressed, DiskFree: 500 * gib,
			Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
				MemAvailable: 20 * gib,
				Inside:       &proto.RuntimeInside{Time: t0, MemTotal: 35 * gib, MemAvailable: 20 * gib, MemFree: 18 * gib},
				OthersBooked: 19*gib + 200<<20, OthersUsed: 2*gib + 400<<20, OthersLent: 8*gib + 600<<20,
				Others: []proto.OtherContainer{{Name: "testpg-dev", Counted: 3*gib + 800<<20}, {Name: "testpg-dev-pg16", Counted: 3*gib + 500<<20}},
			}}},
	}
}

func admitOn(t *testing.T, n proto.NodeState, id string, mem int64) error {
	t.Helper()
	clk := &fakeClock{t0}
	s := New(Options{Origin: n.Info.Name, Now: clk.Now}).(*sched)
	s.UpdateNode(n)
	_, err := s.Admit(newJob(id, "x", 1, mem, 60), proto.RuntimeContainer)
	return err
}

// On a host short by its pressure alone, with nothing of kran's on it, the
// containers at rest give their room back (SPEC §6.3, "a container at rest
// on a short host"): a small job, the one that would collect them, is
// admitted on what the host still has; a job larger than that still waits,
// for the guard keeps every job inside the host's live memory.
func TestRestingContainersGiveBackOnAHostShortByPressureAlone(t *testing.T) {
	if err := admitOn(t, shortMac(), "collector", 512<<20); err != nil {
		t.Fatalf("a 512 MiB job on a short host with nothing of kran's on it: %v", err)
	}
	var ae *AdmitError
	if err := admitOn(t, shortMac(), "big", 6*gib); !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("a 6 GiB job, more than the host's live room: %v", err)
	}
}

// Everywhere else the short host still withholds the give-back.
func TestRestingContainersGiveNothingBackOnAShortHostOtherwise(t *testing.T) {
	for _, c := range []struct {
		name string
		mut  func(n *proto.NodeState)
	}{
		{"a kran job runs there", func(n *proto.NodeState) { n.Running = 1 }},
		{"pressure critical", func(n *proto.NodeState) { n.Metrics.MemPressureLevel = proto.MemLevelCritical }},
		{"available below the reserve", func(n *proto.NodeState) { n.Reserve.Mem = 13 * gib }},
		{"under a tenth available", func(n *proto.NodeState) { n.Metrics.MemAvailable = 4 * gib }},
		{"the VM not read from inside", func(n *proto.NodeState) {
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.Inside = nil
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		}},
		{"none at rest", func(n *proto.NodeState) {
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.OthersLent = 0
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		}},
	} {
		n := shortMac()
		c.mut(&n)
		var ae *AdmitError
		if err := admitOn(t, n, "collector", 512<<20); !errors.As(err, &ae) || ae.Code != "busy" {
			t.Errorf("%s: a 512 MiB job: %v, want busy", c.name, err)
		}
	}
}

// On the short-host exception the admitted job keeps a tenth of the machine
// available (hostShortOfMemory's own line): where the resting containers
// give back nearly all, the host's live figure alone would let a job take
// the host down to its reserve. Tonight's case is not touched: the
// collector still gets in.
func TestTheShortHostExceptionKeepsATenthOfTheMachine(t *testing.T) {
	n := shortMac()
	n.Metrics.MemAvailable = 6 * gib // a tenth of 48 GiB is 4.8 GiB
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.OthersBooked, rm.OthersUsed, rm.OthersLent = 4*gib, 2*gib, 2*gib-100<<20 // nearly all given back
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	var ae *AdmitError
	if err := admitOn(t, n, "big", 3*gib); !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("a 3 GiB job would leave 3 GiB available, under a tenth of the machine: %v, want busy", err)
	}
	if err := admitOn(t, n, "collector", 512<<20); err != nil {
		t.Fatalf("a 512 MiB job leaves 5.5 GiB available: %v", err)
	}
	if err := admitOn(t, shortMac(), "collector", 512<<20); err != nil {
		t.Fatalf("tonight's case, the collector: %v", err)
	}
}
