package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The 2026-11-25 case: macbook-temp's VM has 17.5 GiB; containers earlier
// jobs left running are counted at 8.5 GiB and use 2. Its ledger leaves
// 8.1 GiB for jobs, its live memory 7.9, and low-priority jobs of 8.0 GiB
// pinned to it can never start.

const (
	laptopVM     = 17.5
	laptopOthers = 8.5
)

// laptop is that machine; used is what kran's jobs use in its VM now.
func laptop(now time.Time, used int64) proto.NodeState {
	n := vmHost(now)
	n.Info.CPUs, n.Info.PerfCPUs, n.Info.MemTotal = 12, 12, 48*gib
	n.Info.Runtimes[0].CPUs, n.Info.Runtimes[0].Mem = 12, 48*gib
	n.Info.Runtimes[1].CPUs, n.Info.Runtimes[1].Mem = 11, fgib(laptopVM)
	n.Reserve = proto.Resources{CPUs: 1, Mem: gib}
	n.Metrics.MemAvailable = 40*gib - used
	free := fgib(14.4) - used // 14.4 - (8.5 - 2) = 7.9 for jobs when idle
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{
		CPUBusy: 0.01, MemAvailable: free, OthersBooked: fgib(laptopOthers), OthersUsed: 2 * gib,
		Others: []proto.OtherContainer{{Name: "testpg", Counted: fgib(laptopOthers), Used: 2 * gib, CreatedBy: "gone"}},
	}
	n.Link = proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6}
	return n
}

// laptopAt advances the clock and reports the laptop with a fresh reading.
func laptopAt(s *sched, clk *fakeClock, d time.Duration, used int64) {
	clk.Advance(d)
	s.UpdateNode(laptop(clk.Now(), used))
	s.Tick(clk.Now())
}

func TestHoldOnlyWhereItCouldStartIdle(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), laptop(t0, 0))
	big := s.Submit(newJob("big", "low", 4, 8*gib, 700, onNode("there"), withPrio(proto.PriorityLow)))
	pending(t, big)
	laptopAt(s, clk, 3*time.Minute, 0)
	if r := reason(s, "big"); strings.Contains(r, "next in line on there:") == false || strings.Contains(r, "; next in line") {
		t.Errorf("reason %q", r)
	}
	// Nothing runs there and the job can never start: another job of the
	// same priority, of any length, starts at once.
	other := s.Submit(newJob("other", "b", 4, 7*gib, 3600, onNode("there"), withPrio(proto.PriorityLow)))
	if pl, ok := isPlaced(other); !ok || pl.Node != "there" {
		t.Fatalf("a job that fits waits behind one that never can: %q", reason(s, "other"))
	}
	pending(t, big)
	// Beside it, too: the machine was seen empty with 7.9 GiB, so what
	// runs there now gives back nothing that would fit 8.0.
	s.UpdateJobUsage("other", proto.Resources{CPUs: 3, Mem: 6 * gib})
	laptopAt(s, clk, time.Minute, 6*gib)
	small := s.Submit(newJob("small", "c", 1, gib/2, 7200, onNode("there"), withPrio(proto.PriorityLow)))
	if _, ok := isPlaced(small); !ok {
		t.Fatalf("held beside a running job: %q / %q", reason(s, "small"), reason(s, "big"))
	}
}

// A job that could start keeps its place: it holds while jobs run, and
// nothing slips in while the reading still counts the memory of the job
// that just ended.
func TestHoldFairnessForAJobThatCanStart(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), laptop(t0, 0))
	laptopAt(s, clk, 40*time.Second, 0) // seen empty: 7.9 GiB
	placed(t, s.Submit(newJob("run", "a", 4, 6*gib, 3600, onNode("there"))))
	head := s.Submit(newJob("head", "b", 4, fgib(7.5), 700, onNode("there")))
	pending(t, head)
	laptopAt(s, clk, 3*time.Minute, 6*gib)
	if r := reason(s, "head"); !strings.Contains(r, "; next in line on there") {
		t.Fatalf("a job that could start holds nothing: %q", r)
	}
	late := s.Submit(newJob("late", "c", 2, gib, 7200, onNode("there")))
	pending(t, late)
	// run ends; the reading still has its 6 GiB.
	s.Release("run", nil)
	pending(t, head)
	if _, ok := isPlaced(late); ok {
		t.Fatal("a later job slipped in before the machine's reading followed the job's end")
	}
	laptopAt(s, clk, 15*time.Second, 0)
	if _, ok := isPlaced(head); !ok {
		t.Fatalf("head waits: %q", reason(s, "head"))
	}
}

// Not seen empty yet: the estimate alone does not cost a job its turn.
func TestHoldNotSeenEmptyMayHold(t *testing.T) {
	clk := &fakeClock{t0}
	n := laptop(t0, 6*gib)
	n.Allocated = proto.Resources{CPUs: 4, Mem: 4 * gib} // another origin's job, booked below its use
	n.AllocatedJobs = []string{"foreign"}
	n.Running = 1
	s := schedAt(t, clk, "here", origin(t0), n)
	head := s.Submit(newJob("head", "b", 4, fgib(7.5), 700, onNode("there")))
	pending(t, head)
	clk.Advance(3 * time.Minute)
	n.Metrics.Time = clk.Now()
	s.UpdateNode(n)
	s.Tick(clk.Now())
	if r := reason(s, "head"); !strings.Contains(r, "; next in line on there") {
		t.Fatalf("reason %q", r)
	}
	// The other origin's job ends: its memory leaves the reading later.
	n.Allocated, n.AllocatedJobs, n.Running = proto.Resources{}, []string{}, 0
	s.UpdateNode(n)
	late := s.Submit(newJob("late", "c", 2, gib, 7200, onNode("there")))
	if _, ok := isPlaced(late); ok {
		t.Fatal("a later job slipped in right after the other origin's job ended")
	}
	laptopAt(s, clk, 15*time.Second, 0)
	if _, ok := isPlaced(head); !ok {
		t.Fatalf("head waits: %q", reason(s, "head"))
	}
}

// The held room comes back as soon as the job could start there.
func TestHoldReturnsWhenTheRoomDoes(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), laptop(t0, 0))
	big := s.Submit(newJob("big", "low", 4, 8*gib, 700, onNode("there")))
	laptopAt(s, clk, 3*time.Minute, 0)
	placed(t, s.Submit(newJob("other", "b", 4, 7*gib, 3600, onNode("there"))))
	grown := func(used int64) {
		n := laptop(clk.Now(), used)
		rm := n.Metrics.Runtimes[proto.RuntimeContainer]
		rm.OthersBooked, rm.OthersUsed, rm.Others = 2*gib, 2*gib, nil // the containers were removed
		n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		s.UpdateNode(n)
		s.Tick(clk.Now())
	}
	clk.Advance(time.Minute)
	grown(7 * gib)
	if r := reason(s, "big"); !strings.Contains(r, "; next in line on there") {
		t.Fatalf("reason %q", r)
	}
	s.Release("other", nil)
	clk.Advance(15 * time.Second)
	grown(0)
	if _, ok := isPlaced(big); !ok {
		t.Fatalf("big waits: %q", reason(s, "big"))
	}
}

// A hold of a lower priority does not count against a higher one; a hold
// of the same priority does; and the low job keeps its hold against its own.
func TestLowerPriorityNeverHoldsAgainstAHigherOne(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), laptop(t0, 0))
	laptopAt(s, clk, 40*time.Second, 0)
	placed(t, s.Submit(newJob("run", "a", 4, 4*gib, 3600, onNode("there"))))
	head := s.Submit(newJob("head", "b", 4, 7*gib, 700, onNode("there"), withPrio(proto.PriorityLow)))
	laptopAt(s, clk, 3*time.Minute, 4*gib)
	if r := reason(s, "head"); !strings.Contains(r, "; next in line on there") {
		t.Fatalf("reason %q", r)
	}
	low := s.Submit(newJob("low", "c", 2, gib, 4*3600, onNode("there"), withPrio(proto.PriorityLow)))
	pending(t, low)
	norm := s.Submit(newJob("norm", "d", 2, 2*gib, 7200, onNode("there")))
	if _, ok := isPlaced(norm); !ok {
		t.Fatalf("a low-priority hold kept out a normal job: %q", reason(s, "norm"))
	}
	if r := reason(s, "head"); !strings.Contains(r, "; next in line on there") {
		t.Errorf("head lost its hold: %q", r)
	}
	pending(t, low)
	pending(t, head)
	// A starving normal job takes the hold over.
	pending(t, s.Submit(newJob("big", "e", 4, 6*gib, 700, onNode("there"))))
	laptopAt(s, clk, 3*time.Minute, 6*gib)
	if r := reason(s, "big"); !strings.Contains(r, "; next in line on there") {
		t.Errorf("big: %q", r)
	}
	if r := reason(s, "head"); strings.Contains(r, "; next in line on") || !strings.Contains(r, "there is next for big") {
		t.Errorf("head: %q", r)
	}
	// Room for both at once: the one that waited longer is tried first.
	s.Release("run", nil)
	s.Release("norm", nil)
	laptopAt(s, clk, 15*time.Second, 0)
	if _, ok := isPlaced(head); !ok {
		t.Errorf("head: %q, big: %q", reason(s, "head"), reason(s, "big"))
	}
}

// A low-priority job that can start only alone (larger than any node)
// holds the whole node, but not against a normal job.
func TestLowerPriorityOversizeHoldYields(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, self(gx10(t0)))
	placed(t, s.Submit(newJob("r0", "b1", 1, 4*gib, 3600, localOnly)))
	big := s.Submit(newJob("big", "b2", 4, 200*gib, 600, localOnly, withPrio(proto.PriorityLow)))
	clk.Advance(3 * time.Minute)
	s.Tick(clk.Now())
	pending(t, s.Submit(newJob("low", "c", 1, 2*gib, 600, localOnly, withPrio(proto.PriorityLow))))
	if _, ok := isPlaced(s.Submit(newJob("norm", "d", 1, 2*gib, 600, localOnly))); !ok {
		t.Fatalf("norm: %q", reason(s, "norm"))
	}
	pending(t, big)
}

// A node's admission judges the priority too.
func TestAdmitIgnoresAHoldOfALowerPriority(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, self(gx10(t0)))
	placed(t, s.Submit(newJob("fill", "x", 1, 80*gib, 600)))
	pending(t, s.Submit(newJob("big", "a", 1, 50*gib, 60, withPrio(proto.PriorityLow))))
	clk.Advance(3 * time.Minute)
	s.Tick(clk.Now())
	if _, err := s.Admit(newJob("lo", "remote", 1, 10*gib, 600, withPrio(proto.PriorityLow)), proto.RuntimeNative); err == nil {
		t.Error("a low-priority job of another origin passed a hold of its own priority")
	}
	if _, err := s.Admit(newJob("no", "remote", 1, 10*gib, 600), proto.RuntimeNative); err != nil {
		t.Errorf("a normal job of another origin: %v", err)
	}
}

// The empty machine is known not to fit the job: the 30 s after another
// job's end are no hold either.
func TestHoldNotWhileReadingsSettleWhereTheRoomIsKnown(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), laptop(t0, 0))
	pending(t, s.Submit(newJob("big", "low", 4, 8*gib, 700, onNode("there"))))
	laptopAt(s, clk, 3*time.Minute, 0)
	placed(t, s.Submit(newJob("one", "b", 4, gib, 10, onNode("there"))))
	s.UpdateJobUsage("one", proto.Resources{CPUs: 1, Mem: gib})
	laptopAt(s, clk, 20*time.Second, gib)
	s.Release("one", nil)
	if _, ok := isPlaced(s.Submit(newJob("two", "c", 4, 5*gib, 3600, onNode("there")))); !ok {
		t.Fatalf("two: %q / big: %q", reason(s, "two"), reason(s, "big"))
	}
}

// A job that may not run on lent memory needs its ask, not its booking: it
// holds nothing on a lending machine that never has it, idle or running.
func TestHoldOfAJobThatMayNotBorrowCountsItsAsk(t *testing.T) {
	clk := &fakeClock{t0}
	lending := func() proto.NodeState {
		n := linuxPeer(clk.Now())
		n.Lends, n.MemByUse, n.MeasuredBooking = []string{"cpus", "mem"}, true, true
		n.Metrics.MemAvailable = 38 * gib // the owner's programs; 30 for jobs
		n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.03, MemAvailable: 38 * gib}
		return n
	}
	s := schedAt(t, clk, "here", origin(t0), lending())
	step := func(d time.Duration) {
		clk.Advance(d)
		s.UpdateNode(lending())
		s.Tick(clk.Now())
	}
	big := s.Submit(newJob("big", "a", 2, 40*gib, 700, onNode("there"), func(j *proto.Job) { j.Estimate.LearnedMem, j.Estimate.LearnedRuns = 10*gib, 20 }))
	pending(t, big)
	step(3 * time.Minute)
	if r := reason(s, "big"); !strings.Contains(r, "; not next in line on there") {
		t.Errorf("idle: %q", r)
	}
	placed(t, s.Submit(newJob("run", "b", 2, 4*gib, 3600, onNode("there"))))
	step(time.Minute)
	if r := reason(s, "big"); !strings.Contains(r, "; not next in line on there") {
		t.Errorf("running: %q", r)
	}
}

// A low-priority job whose hold is taken over holds another machine it
// could start on before a younger job of its priority does.
func TestDisplacedHoldMovesToAnotherMachine(t *testing.T) {
	clk := &fakeClock{t0}
	nodes := func(d time.Duration) []proto.NodeState {
		clk.Advance(d)
		a, b := laptop(clk.Now(), 6*gib), laptop(clk.Now(), 6*gib)
		b.Info.Name = "there2"
		return []proto.NodeState{a, b}
	}
	first := nodes(0)
	s := schedAt(t, clk, "here", origin(t0), first[0], first[1])
	remote := withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferRemote })
	placed(t, s.Submit(newJob("r1", "a", 4, fgib(1.2), 3600, onNode("there"))))
	placed(t, s.Submit(newJob("r2", "a", 4, fgib(1.2), 3600, onNode("there2"))))
	step := func(d time.Duration) {
		for _, n := range nodes(d) {
			s.UpdateNode(n)
		}
		s.Tick(clk.Now())
	}
	low1 := s.Submit(newJob("low1", "b", 4, 7*gib, 700, remote, withPrio(proto.PriorityLow)))
	pending(t, low1)
	step(3 * time.Minute)
	first1 := reason(s, "low1")
	at := "there"
	if strings.Contains(first1, "; next in line on there2") {
		at = "there2"
	} else if !strings.Contains(first1, "; next in line on there") {
		t.Fatalf("low1: %q", first1)
	}
	pending(t, s.Submit(newJob("low2", "c", 4, 7*gib, 700, remote, withPrio(proto.PriorityLow))))
	pending(t, s.Submit(newJob("norm", "d", 4, 7*gib, 700, onNode(at))))
	step(3 * time.Minute)
	if r := reason(s, "norm"); !strings.HasSuffix(r, "; next in line on "+at) {
		t.Errorf("norm: %q", r)
	}
	if r := reason(s, "low1"); !strings.Contains(r, "; next in line on") || strings.HasSuffix(r, "; next in line on "+at) {
		t.Errorf("low1: %q, was %q", r, first1)
	}
	if r := reason(s, "low2"); strings.Contains(r, "; next in line on") {
		t.Errorf("low2: %q", r)
	}
}

// A room seen while the owner's programs used the machine says nothing for
// long: a machine that never runs empty keeps no old figure against a job
// that could start there (review 2, F1: 60 of 60 younger jobs passed it).
func TestHoldNotDeniedByAnOldEmptyRoom(t *testing.T) {
	clk := &fakeClock{t0}
	peer := func(avail int64) proto.NodeState {
		n := linuxPeer(clk.Now())
		n.Metrics.MemAvailable = avail
		n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.03, MemAvailable: avail}
		return n
	}
	s := schedAt(t, clk, "here", origin(t0), peer(30*gib))
	step := func(d time.Duration, avail int64) {
		clk.Advance(d)
		s.UpdateNode(peer(avail))
		s.Tick(clk.Now())
	}
	step(40*time.Second, 30*gib) // seen empty beside the owner's 30 GiB: 22 GiB
	running := []string{"a", "b", "c", "d"}
	for _, id := range running {
		placed(t, s.Submit(newJob(id, id, 2, 2*gib, 3600, onNode("there"))))
	}
	use := func() int64 { // the owner's programs ended; each job uses 7 GiB
		for _, id := range running {
			s.UpdateJobUsage(id, proto.Resources{CPUs: 1, Mem: 7 * gib})
		}
		return 60*gib - int64(len(running))*7*gib
	}
	big := s.Submit(newJob("big", "x", 2, 40*gib, 700, onNode("there")))
	pending(t, big)
	step(3*time.Minute, use())
	passed := 0
	var waiting []string
	for i := 0; i < 60; i++ {
		id := "y" + strings.Repeat("i", i+1)
		young := s.Submit(newJob(id, id, 2, 2*gib, 3600, onNode("there")))
		if _, ok := isPlaced(young); ok {
			running = append(running, id)
			passed++
		} else {
			waiting = append(waiting, id)
		}
		if len(running) > 0 {
			s.Release(running[0], nil)
			running = running[1:]
		}
		step(time.Minute, use())
		if _, ok := isPlaced(big); ok {
			if passed > 20 {
				t.Fatalf("big started after %d younger jobs (%d waited)", passed, len(waiting))
			}
			return
		}
	}
	t.Fatalf("big never started, %d younger jobs did: %q", passed, reason(s, "big"))
}

// A machine first heard of (a restarted daemon) is not judged empty by that
// report: the jobs running there may not be known yet.
func TestHoldNewMachineIsNotSeenEmptyAtOnce(t *testing.T) {
	clk := &fakeClock{t0}
	n := laptop(t0, 6*gib) // a job's 6 GiB are in the reading, the job is not reported yet
	s := schedAt(t, clk, "here", origin(t0), n)
	n.Allocated = proto.Resources{CPUs: 4, Mem: gib}
	n.AllocatedJobs, n.Running = []string{"foreign"}, 1
	clk.Advance(5 * time.Second)
	n.Metrics.Time = clk.Now()
	s.UpdateNode(n)
	head := s.Submit(newJob("head", "b", 4, fgib(7.5), 700, onNode("there")))
	pending(t, head)
	clk.Advance(3 * time.Minute)
	n.Metrics.Time = clk.Now()
	s.UpdateNode(n)
	s.Tick(clk.Now())
	if r := reason(s, "head"); !strings.Contains(r, "; next in line on there") {
		t.Fatalf("reason %q", r)
	}
}
