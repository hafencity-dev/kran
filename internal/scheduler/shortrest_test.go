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

// Everywhere else the short host still withholds the give-back. (A kran
// job running there no longer withholds it: TestIncidentAReplayed.)
func TestRestingContainersGiveNothingBackOnAShortHostOtherwise(t *testing.T) {
	for _, c := range []struct {
		name string
		mut  func(n *proto.NodeState)
	}{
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

// incidentA is macbook-temp in the night to 2026-12-02, as the wait reason
// gave it for 5.5 hours: 13.2 GiB available, a 1.0 GiB reserve, nine
// resting test database servers holding 2.4 GiB under 19.2 GiB of peaks an
// older kran recorded, a kran job running, a 4 GiB and a 6 GiB job
// waiting. The containers' figures are what the node reports for them,
// from an older kran's file (metrics.TestACarriedPeakIsReMeasuredForAWake)
// and on the rollout path through 79133c2, whose file has the measure mark
// but no held_peak (metrics.TestAPeakSavedWithoutItsHeldPeakIsCarried):
// 8909 MiB given back with
// the two largest carried peaks kept for a wake, 14900 MiB where only what
// it measured is kept.
func incidentA() proto.NodeState {
	n := shortMac()
	n.Running = 1
	n.Metrics.MemAvailable = 13517 * mib
	n.Metrics.MemPressureLevel = proto.MemLevelWarn
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.OthersBooked, rm.OthersUsed, rm.OthersLent, rm.OthersLentMeasured = 19660*mib, 2456*mib, 8909*mib, 14900*mib
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	return n
}

// Incident A through the rule (SPEC §6.3, "a container at rest on a short
// host"): with a kran job running the resting servers give back, counted at
// their rest bookings (4.65 GiB, 2.25 GiB of it they may take again) with
// the room kept for a wake only what the node measured them hold; the live
// figure is 13.2 - 1.0 - 2.25 = 9.95 GiB, and the 4 GiB and the 6 GiB job
// are each admitted. Before: nothing given back (a job ran there), and with
// the carried peaks kept for the wakes the 6 GiB job still waited.
func TestIncidentAReplayed(t *testing.T) {
	for _, mem := range []int64{4 * gib, 6 * gib} {
		if err := admitOn(t, incidentA(), "j", mem); err != nil {
			t.Errorf("a %d GiB job: %v", mem/gib, err)
		}
	}
	// One after the other on the same node the second waits, 51 MiB short.
	// On a short host every job is booked at its ask, so a reading of the
	// first one's use does not free it: what the first takes leaves the
	// host's available memory as its pending part shrinks. The wait is
	// bounded by the first job's end, or by a change of the host's figure
	// (review F9). Each alone is admitted, where for 5.5 hours neither was.
	clk := &fakeClock{t0}
	s := New(Options{Origin: "mbt", Now: clk.Now}).(*sched)
	s.UpdateNode(incidentA())
	if _, err := s.Admit(newJob("six", "x", 1, 6*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("the 6 GiB job first: %v", err)
	}
	var ae *AdmitError
	if _, err := s.Admit(newJob("four", "x", 1, 4*gib, 60), proto.RuntimeContainer); !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("the 4 GiB job beside it: %v, want busy by 51 MiB", err)
	}
	// An older node, which does not report the measured figure: the
	// carried peaks stay kept for the wakes and the 6 GiB job waits.
	old := incidentA()
	rm := old.Metrics.Runtimes[proto.RuntimeContainer]
	rm.OthersLentMeasured = 0
	old.Metrics.Runtimes[proto.RuntimeContainer] = rm
	if err := admitOn(t, old, "j", 6*gib); !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("an older node: %v", err)
	}
	if err := admitOn(t, old, "j", 4*gib); err != nil {
		t.Fatalf("an older node, the 4 GiB job: %v", err)
	}
}

// A host that is not short is untouched: the carried peaks stay kept for
// the wakes there (the mem-held review's B2), whatever the node measured.
func TestTheMeasuredFigureCountsOnlyOnAShortHost(t *testing.T) {
	m := incidentA().Metrics
	b1, p1, _, _ := othersOf(m, proto.RuntimeContainer, true, false)
	b2, p2, _, _ := othersOf(m, proto.RuntimeContainer, true, true)
	if b1 != (19660-8909)*mib || p1 != (19660-8909-2456)*mib || b2 != 4760*mib || p2 != 2304*mib {
		t.Fatalf("not short: %d/%d MiB, short: %d/%d MiB", b1/mib, p1/mib, b2/mib, p2/mib)
	}
}

// The view's wiring (review F6): on a host that is not short the measured
// figure is not taken, so the carried peaks stay kept for the wakes there
// (the mem-held review's B2); on a short one it is. Incident A's servers on
// a 48 GiB Mac at normal pressure with 40 GiB available: the VM's ledger
// counts them at 19660 - 8909 MiB; on the short incident host at their rest
// bookings, 4760 MiB.
func TestTheMeasuredFigureIsNotTakenOnAHostThatIsNotShort(t *testing.T) {
	n := incidentA()
	n.Metrics.MemAvailable, n.Metrics.MemPressure, n.Metrics.MemPressureLevel = 40*gib, 10, proto.MemLevelNormal
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.MemAvailable = 34 * gib
	rm.Inside = &proto.RuntimeInside{Time: t0, MemTotal: 35 * gib, MemAvailable: 34 * gib, MemFree: 33 * gib}
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	for _, c := range []struct {
		name   string
		n      proto.NodeState
		others int64
	}{{"not short", n, (19660 - 8909) * mib}, {"short", incidentA(), 4760 * mib}} {
		clk := &fakeClock{t0}
		s := New(Options{Origin: c.n.Info.Name, Now: clk.Now}).(*sched)
		s.UpdateNode(c.n)
		v := s.view(c.n.Info.Name, t0)
		if v.vm == nil || v.vm.othersBooked != c.others || !v.vm.othersRest {
			t.Fatalf("%s: the VM counts the containers at %d MiB, want %d", c.name, v.vm.othersBooked/mib, c.others/mib)
		}
	}
}
