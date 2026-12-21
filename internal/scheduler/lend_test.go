package scheduler

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Bookings follow use (SPEC §6.3, lend.go). The nodes are "here" (the
// origin) and "there", a Linux peer with 16 CPUs and 64 GiB that lends CPUs
// and memory: capacity 14 CPUs and 60 GiB after its 2-CPU, 4-GiB reserve,
// and an ask limit of 28 CPUs (cpu_asks 2) and 75 GiB (mem_asks 1.25).
// Job "a" asks 12 CPUs and 48 GiB, has a learned need of 5 GiB and uses 1
// CPU and 4 GiB; "b" asks 8 CPUs and 24 GiB.
//
// From admission a books its learned need, 5 GiB, and all 12 CPUs. So b
// waits for CPUs only: 2 free (× 1.25). After the warm-up a books
// max(1.5, 2) = 2 CPUs and the 4 GiB it uses (it did not grow after its
// warm-up), and b fits on every bound: 12 CPUs, a ledger of 56 GiB, live
// 56 − 4 = 52 GiB, and
// asks of 20 CPUs and 72 GiB within the limit.

func lender(now time.Time) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "linux", Arch: "arm64", CPUs: 16, PerfCPUs: 16, MemTotal: 64 * gib,
			DiskTotal: 1800 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 16, Mem: 64 * gib, Available: true}},
		},
		Status: proto.NodeOnline, Accepts: true,
		Lends:    []string{proto.LendCPUs, proto.LendMem},
		MemByUse: true,
		AskLimit: &proto.Resources{CPUs: 28, Mem: 75 * gib},
		Reserve:  proto.Resources{CPUs: 2, Mem: 4 * gib},
		Link:     proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: 56 * gib, CPUBusy: 1.0 / 16, DiskFree: 900 * gib,
			MemPressureMeasured: true},
	}
}

// smallOrigin is "here" with no room for a or b, so they go "there" or wait.
func smallOrigin(now time.Time) proto.NodeState {
	n := origin(now)
	n.Metrics.MemAvailable = 9 * gib
	return n
}

var askA = proto.Resources{CPUs: 12, Mem: 48 * gib}
var useA = proto.Resources{CPUs: 1, Mem: 4 * gib}

// learned gives the job a learned memory need (Estimate.LearnedMem).
func learned(mem int64) jobOpt { return func(j *proto.Job) { j.Estimate.LearnedMem = mem } }

func firmJob() jobOpt { return withReq(func(r *proto.Requirements) { r.Firm = true }) }

// rerunnable lets the job be started again when kran's lending ends it
// (Requirements.RerunEvicted): only such a job is placed on lent memory.
func rerunnable() jobOpt { return withReq(func(r *proto.Requirements) { r.RerunEvicted = true }) }

type lendEnv struct {
	t    *testing.T
	clk  *fakeClock
	s    *sched
	node func(time.Time) proto.NodeState
}

// lendSetup places a (learned need 5 GiB unless aOpts say otherwise) on
// there and returns the scheduler. mut changes how "there" reports itself.
func lendSetup(t *testing.T, mut func(n *proto.NodeState), aOpts ...jobOpt) *lendEnv {
	t.Helper()
	return lendSetupUse(t, mut, useA, aOpts...)
}

// lendSetupUse is lendSetup with a's first reading of use.
func lendSetupUse(t *testing.T, mut func(n *proto.NodeState), use proto.Resources, aOpts ...jobOpt) *lendEnv {
	t.Helper()
	clk := &fakeClock{t0}
	node := func(now time.Time) proto.NodeState {
		n := lender(now)
		if mut != nil {
			mut(&n)
		}
		return n
	}
	s := schedAt(t, clk, "here", smallOrigin(t0), node(t0))
	opts := append([]jobOpt{onNode("there"), learned(5 * gib)}, aOpts...)
	pl := placed(t, s.Submit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, opts...)))
	if pl.Node != "there" || pl.Alloc != askA {
		t.Fatalf("a: %+v", pl)
	}
	e := &lendEnv{t: t, clk: clk, s: s, node: node}
	// The first reading comes after the placement.
	clk.Advance(2 * time.Second)
	e.step(0, use)
	return e
}

// step advances the clock by d in readings every 2 s, a using use.
func (e *lendEnv) step(d time.Duration, use proto.Resources) {
	end := e.clk.Now().Add(d)
	for {
		e.s.UpdateJobUsage("a", use)
		e.s.UpdateNode(e.node(e.clk.Now()))
		e.s.UpdateNode(smallOrigin(e.clk.Now()))
		if !e.clk.Now().Before(end) {
			return
		}
		e.clk.Advance(min(2*time.Second, end.Sub(e.clk.Now())))
	}
}

func (e *lendEnv) bookedOf(id string) proto.Resources {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	e.s.view("there", e.clk.Now())
	return e.s.jobs[id].alloc.book
}

func (e *lendEnv) booked() proto.Resources { return e.bookedOf("a") }

func bJob(opts ...jobOpt) *proto.Job {
	return newJob("b", "y", 8, 24*gib, 600, append([]jobOpt{onNode("there")}, opts...)...)
}

// First placement and a pinned job: a is booked at its learned memory
// need from admission and at its CPU ask until its warm-up ends; b waits
// for CPUs and starts beside a once a lends them. b's alloc stays its ask,
// and it runs on lent room (Borrows): the asks there exceed capacity.
func TestLendFirstPlacementOfPinnedJob(t *testing.T) {
	e := lendSetup(t, nil)
	if b := e.booked(); b != (proto.Resources{CPUs: 12, Mem: 5 * gib}) {
		t.Fatalf("a books %+v after its first reading, want 12 CPUs and its learned 5 GiB (it uses 4)", b)
	}
	e.step(lendWarmup-4*time.Second, useA)
	if b := e.booked(); b.CPUs != 12 {
		t.Fatalf("a books %+v during its warm-up, want its 12 CPUs", b)
	}
	tb := e.s.Submit(bJob(rerunnable()))
	pending(t, tb)
	if r := reason(e.s, "b"); !strings.Contains(r, "there has") {
		t.Fatalf("reason %q", r)
	}
	e.step(4*time.Second, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: 1.5, Mem: 4 * gib}) {
		t.Fatalf("a books %+v after its warm-up, want 1.5 CPUs and the 4 GiB it uses", b)
	}
	pl := placed(t, tb)
	if pl.Node != "there" || pl.Alloc != (proto.Resources{CPUs: 8, Mem: 24 * gib}) {
		t.Fatalf("b: %+v (its alloc must stay its ask)", pl)
	}
	if !pl.Borrows {
		t.Fatal("b runs on lent memory (72 GiB asked on 60) but is not marked a borrower")
	}
	if a := e.s.Snapshot().Placements["a"]; a.Borrows {
		t.Fatal("a was placed into an empty node, yet is marked a borrower")
	}
}

// Admission (SPEC §6.3): before its first reading a job is booked at its
// learned need where memory is lent and it asked for more; otherwise at its
// ask. The ask stays its alloc.
func TestLendAdmissionBooksLearnedNeed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lends []string
		mem   int64 // what a asks
		want  int64
	}{
		{"memory lent", []string{proto.LendCPUs, proto.LendMem}, 48 * gib, 5 * gib},
		{"asked for less", []string{proto.LendCPUs, proto.LendMem}, 3 * gib, 3 * gib},
		{"CPUs only", []string{proto.LendCPUs}, 48 * gib, 48 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			n := lender(t0)
			n.Lends = tc.lends
			s := schedAt(t, clk, "here", smallOrigin(t0), n)
			pl := placed(t, s.Submit(newJob("a", "x", 12, tc.mem, 3600, onNode("there"), learned(5*gib))))
			s.mu.Lock()
			book := s.jobs["a"].alloc.book
			s.mu.Unlock()
			if book != (proto.Resources{CPUs: 12, Mem: tc.want}) || pl.Alloc.Mem != tc.mem {
				t.Fatalf("booked %+v with alloc %+v, want %s booked and the ask as alloc", book, pl.Alloc, fmtBytes(tc.want))
			}
		})
	}
}

// The same with b free to go anywhere: first placement picks there.
func TestLendFirstPlacementUnpinned(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	pl := placed(t, e.s.Submit(newJob("b", "y", 8, 24*gib, 600, rerunnable())))
	if pl.Node != "there" {
		t.Fatalf("b: %+v", pl)
	}
}

// What is lent, case by case (SPEC §6.3). Memory only where the node's
// lend list names it, for a job with a learned need; nothing for a firm
// job, a job of the node's hold class, a host short of memory (pressure,
// below its reserve) or without metrics, or an older node (no lend list).
// In each case b (8 CPUs, 24 GiB) still waits: either a's CPUs or its
// memory stay booked.
func TestLendOnlyWhereAndWhenAllowed(t *testing.T) {
	cpusOnly := proto.Resources{CPUs: 1.5, Mem: askA.Mem}
	for _, tc := range []struct {
		name string
		mut  func(n *proto.NodeState)
		opts []jobOpt
		want proto.Resources
	}{
		{"node lends nothing", func(n *proto.NodeState) { n.Lends = []string{} }, nil, askA},
		{"older node", func(n *proto.NodeState) { n.Lends, n.AskLimit = nil, nil }, nil, askA},
		{"node lends CPUs only", func(n *proto.NodeState) { n.Lends = []string{proto.LendCPUs} }, nil, cpusOnly},
		{"older node lending memory by its own rule", func(n *proto.NodeState) { n.MemByUse = false }, nil, cpusOnly},
		{"host short of memory", func(n *proto.NodeState) { n.Metrics.MemPressure = 30 }, nil, askA},
		{"below the reserve", func(n *proto.NodeState) {
			// A 10-GiB reserve, above a tenth of the machine: below it
			// though not under a tenth available (review P17).
			n.Reserve.Mem = 10 * gib
			if n.Metrics.Time.After(t0) {
				n.Metrics.MemAvailable = 8 * gib // after a was placed
			} else {
				// a may not be started again: it needs its 48 GiB ask
				// beside the reserve when it starts (review A delta, D2).
				n.Metrics.MemAvailable = 62 * gib
			}
		}, nil, askA},
		{"no metrics", func(n *proto.NodeState) { n.Metrics.Time = time.Time{} }, nil, askA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetup(t, tc.mut, tc.opts...)
			e.step(10*time.Minute, useA)
			if b := e.booked(); b != tc.want {
				t.Fatalf("a books %+v, want %+v", b, tc.want)
			}
			pending(t, e.s.Submit(bJob()))
		})
	}
}

// Memory is never lent by a job kran cannot rank in the kill order: a
// native job on macOS. A container job with the Docker socket lends (R4):
// what it starts beside itself is in the runtime's measured memory, which
// bounds every admission, and a borrower goes before it in the kill order.
func TestLendNoMemoryWhereKranDoesNotSeeIt(t *testing.T) {
	st := lender(t0)
	for _, tc := range []struct {
		name string
		os   string
		rt   proto.RuntimeKind
		want bool
	}{
		{"native on Linux", "linux", proto.RuntimeNative, false},
		{"native on macOS", "darwin", proto.RuntimeNative, true},
		{"container (Docker socket or not) on Linux", "linux", proto.RuntimeContainer, false},
		{"container in a Mac's Linux VM", "darwin", proto.RuntimeContainer, false},
	} {
		st.Info.OS = tc.os
		if got := noMemLendOn(st, tc.rt); got != tc.want {
			t.Errorf("%s: never lends memory %v, want %v", tc.name, got, tc.want)
		}
		if got := admissionMem(st, tc.rt, false, 48*gib, 5*gib, noMemLendOn(st, tc.rt)); (got == 48*gib) != tc.want {
			t.Errorf("%s: booked at %s from admission", tc.name, fmtBytes(got))
		}
	}
}

// A booking grows back at the next reading when the job uses more, never
// above its ask: memory books its use and its own growth within 30 s on
// top (4 to 20 GiB: 20 + 16), and both forget a peak after five minutes
// (SPEC §6.3, 2026-11-26: no floor at the run's earlier peak).
func TestLendGrowsBackAndFollowsUse(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	e.step(2*time.Second, proto.Resources{CPUs: 6, Mem: 20 * gib})
	if b := e.booked(); b != (proto.Resources{CPUs: 9, Mem: 36 * gib}) {
		t.Fatalf("after a reading of 6 CPUs and 20 GiB a books %+v, want 9 CPUs, 36 GiB (20 used, 16 grown)", b)
	}
	e.step(2*time.Second, proto.Resources{CPUs: 11, Mem: 40 * gib})
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v, want at most its ask", b)
	}
	// Back to little use: after their windows both drop back to what it
	// uses now.
	e.step(lendCPUWindow+2*lendCPUBucket, useA)
	if b := e.booked(); b.Mem != useA.Mem || b.CPUs != 1.5 {
		t.Fatalf("a books %+v, want the 4 GiB it uses (its 40 GiB peak forgotten) and 1.5 CPUs", b)
	}
}

// No margin (SPEC §6.3, 2026-11-26): a job using little and holding still
// books what it uses. After the warm-up its learned need is no floor any
// more (R4: what it shows decides, with or without a learned need); during
// the warm-up it is, and what it shows above it.
func TestLendMemoryFollowsUseWithoutMargin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		learned  int64
		inWarmup int64
	}{
		{"no learned need", 0, 48 * gib},
		{"a learned need below its use", gib / 2, gib},
		{"a learned need above its use", 10 * gib, 10 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			use := proto.Resources{CPUs: 0.5, Mem: gib}
			e := lendSetupUse(t, nil, use, learned(tc.learned))
			if b := e.booked(); b.Mem != tc.inWarmup {
				t.Fatalf("a books %s in its warm-up, want %s", fmtBytes(b.Mem), fmtBytes(tc.inWarmup))
			}
			e.step(lendWarmup, use)
			if b := e.booked(); b.Mem != gib {
				t.Fatalf("a books %s using 1 GiB after its warm-up, want 1 GiB", fmtBytes(b.Mem))
			}
		})
	}
}

// A job whose readings stop counts its ask again. Its CPUs are lent again
// only after a new warm-up; its memory with the next fresh reading, from
// its learned need and peak.
func TestLendStopsWhenReadingsStop(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a books %+v", b)
	}
	e.clk.Advance(lendStale + time.Second)
	e.s.UpdateNode(e.node(e.clk.Now()))
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v without a fresh reading, want its ask", b)
	}
	e.step(lendWarmup-2*time.Second, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: 12, Mem: 5 * gib}) {
		t.Fatalf("a books %+v before a new warm-up ended", b)
	}
	e.step(2*time.Second, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: 1.5, Mem: 4 * gib}) {
		t.Fatalf("a books %+v after the new warm-up", b)
	}
}

// The ask stays the job's alloc (its cap's source). The node reports the
// asks as allocated (review B4), and what is booked and in use beside them.
func TestLendKeepsAskAndReportsBooked(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	snap := e.s.Snapshot()
	if pl := snap.Placements["a"]; pl.Alloc != askA {
		t.Fatalf("a's placement %+v: the alloc must stay the ask", pl)
	}
	if got := snap.Allocated["there"]; got != askA {
		t.Errorf("allocated %+v, want the asks", got)
	}
	if got := snap.Booked["there"]; got != (proto.Resources{CPUs: 1.5, Mem: 4 * gib}) {
		t.Errorf("booked %+v", got)
	}
	if got := snap.InUse["there"]; got != useA {
		t.Errorf("in use %+v", got)
	}
}

// The sum of asks on a node stays within its ask limit (SPEC §6.3), though
// bookings leave room: CPUs (cpu_asks) and memory (mem_asks), each named.
func TestLendAskLimits(t *testing.T) {
	t.Run("cpus", func(t *testing.T) {
		// An ask limit of 20 CPUs; a asks 12 and books 2.
		e := lendSetup(t, func(n *proto.NodeState) { n.AskLimit = &proto.Resources{CPUs: 20, Mem: 75 * gib} })
		e.step(lendWarmup, useA)
		tk := e.s.Submit(newJob("d", "z", 9, 2*gib, 600, onNode("there")))
		pending(t, tk)
		if r := reason(e.s, "d"); !strings.Contains(r, "asked for 12 CPUs") || !strings.Contains(r, "cpu_asks") {
			t.Fatalf("reason %q", r)
		}
		placed(t, e.s.Submit(newJob("f", "z", 8, 2*gib, 600, onNode("there"))))
	})
	t.Run("memory", func(t *testing.T) {
		e := lendSetup(t, nil)
		e.step(lendWarmup, useA)
		// a asks 48 of the 75 GiB; bookings would leave 54.
		tk := e.s.Submit(newJob("c", "y", 1, 28*gib, 600, onNode("there")))
		pending(t, tk)
		if r := reason(e.s, "c"); !strings.Contains(r, "mem_asks") {
			t.Fatalf("reason %q", r)
		}
		placed(t, e.s.Submit(newJob("d", "y", 1, 27*gib, 600, onNode("there"), rerunnable())))
	})
}

// The hold (SPEC §6.12) stands above the asks, never above bookings: a
// 64-GiB node with 60 GiB capacity holds 4 CPUs and 8 GiB for class=ci. A
// ci job asks 48 GiB and uses 4; its memory is booked by its use like every
// job's (2026-11-26), its CPUs at its ask, and it keeps the kept place in
// the kill order. A job outside the class asking 24 GiB still waits (the
// hold counts the class's asks: 48 + 24 + 8 > 60), and the next ci job of
// 6 GiB starts at once.
func TestLendHoldClassCountsAsksInTheHold(t *testing.T) {
	e := lendSetup(t, func(n *proto.NodeState) { *n = holdOn(*n, 4, 8*gib) }, classJob())
	e.step(lendWarmup+time.Minute, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: askA.CPUs, Mem: useA.Mem}) {
		t.Fatalf("the ci job books %+v, want its CPU ask and the 4 GiB it uses", b)
	}
	if pl := e.s.Snapshot().Placements["a"]; !pl.Kept || pl.LendsMem || pl.Borrows {
		t.Fatalf("the ci job's placement %+v, want kept", pl)
	}
	pending(t, e.s.Submit(newJob("b", "y", 1, 24*gib, 600, onNode("there"))))
	placed(t, e.s.Submit(newJob("ci2", "y", 1, 6*gib, 600, onNode("there"), classJob())))
}

// Lent room never counts into the held room: a job outside the class
// lends, and another job outside it fits by bookings but not by asks
// beside the hold, so it waits.
func TestLendHeldRoomCountsAsks(t *testing.T) {
	// 62 GiB available: with a at its ask the live memory leaves 14 GiB
	// (review A, B1), so c (4 GiB beside the 8 held) fits by asks there too.
	e := lendSetup(t, func(n *proto.NodeState) { *n = holdOn(*n, 1, 8*gib); n.Metrics.MemAvailable = 62 * gib })
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a books %+v", b)
	}
	// Bookings: 4 + 10 + 8 held = 22 of 60. Asks: 48 + 10 + 8 = 66 > 60.
	tk := e.s.Submit(newJob("b", "y", 1, 10*gib, 600, onNode("there")))
	pending(t, tk)
	if r := reason(e.s, "b"); !strings.Contains(r, "the room it holds back would be lent") {
		t.Fatalf("reason %q", r)
	}
	placed(t, e.s.Submit(newJob("c", "y", 1, 4*gib, 600, onNode("there"))))
}

// The wait estimate counts what a running job gives back when it ends by
// its booking: with a lending, its end frees only 6 GiB, so a job that
// needs more than that waits for the job behind it (review P7, P9).
func TestLendWaitEstimateReadsBookings(t *testing.T) {
	e := lendSetup(t, nil)
	// d: another job there, 2 CPUs and 6 GiB, using all of it, ending
	// after a (a ends in an hour, d in two).
	placedOn(t, e, "d", 2, 6*gib, 7200)
	e.step(lendWarmup, useA)
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	v := e.s.view("there", e.clk.Now())
	rt := v.rts[0]
	dEnd := e.s.jobs["d"].alloc.end.Sub(e.clk.Now()).Seconds()
	// Memory: 60 GiB ledger, a books 6, d 6: 48 free; 55 GiB fits once d
	// ends too (were a counted by its ask, its end would free 48 and
	// d's end would not be needed). The live part: 56 − 4 − pending.
	if wait := v.waitFor(rt, 1, 55*gib, proto.Resources{}, ask{cpu: 1, mem: 55 * gib}, e.clk.Now()); math.IsInf(wait, 1) || math.Abs(wait-dEnd) > 1 {
		t.Fatalf("55 GiB waits %.0f s, want d's end in %.0f s (a's end frees only its booking)", wait, dEnd)
	}
	// CPUs: a books 2, d 2: 10 free (× 1.25). 16 CPUs fit once d ends
	// too (15 once a ends, 17.5 once d ends).
	if wait := v.waitFor(rt, 16, gib, proto.Resources{}, ask{cpu: 16, mem: gib}, e.clk.Now()); math.IsInf(wait, 1) || math.Abs(wait-dEnd) > 1 {
		t.Fatalf("16 CPUs wait %.0f s, want d's end in %.0f s", wait, dEnd)
	}
}

// The live part of the look-aheads (review P7, P8): with 40 GiB available
// the live bound binds (40 − 4 reserve − a's 2 GiB unused = 34 GiB), not
// the ledger (48 GiB). a's end gives back what it holds live, its booking
// (6 GiB: 40 GiB), so 41 GiB fit only once d ends too.
func TestLendLookAheadsReadLiveBookings(t *testing.T) {
	// 40 GiB available after a started (a may not be started again: it
	// started with its 48 GiB ask free, review A delta D2).
	e := lendSetup(t, func(n *proto.NodeState) {
		if n.Metrics.Time.After(t0) {
			n.Metrics.MemAvailable = 40 * gib
		}
	})
	placedOn(t, e, "d", 2, 6*gib, 7200)
	e.step(lendWarmup, useA)
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	v := e.s.view("there", e.clk.Now())
	dEnd := e.s.jobs["d"].alloc.end.Sub(e.clk.Now()).Seconds()
	need := proto.Resources{CPUs: 1, Mem: 41 * gib}
	if wait := v.waitFor(v.rts[0], need.CPUs, need.Mem, proto.Resources{}, ask{cpu: need.CPUs, mem: need.Mem}, e.clk.Now()); math.IsInf(wait, 1) || math.Abs(wait-dEnd) > 1 {
		t.Errorf("the wait estimate: %.0f s, want d's end in %.0f s", wait, dEnd)
	}
	if sh := v.shadowOf(hold{job: "h", res: need, ask: need}, e.clk.Now()); math.IsInf(sh.start, 1) || math.Abs(sh.start-dEnd) > 1 {
		t.Errorf("the backfill shadow: %.0f s, want d's end in %.0f s", sh.start, dEnd)
	}
}

// placedOn places a job of cpus and mem on there and reports it using all of it.
func placedOn(t *testing.T, e *lendEnv, id string, cpus float64, mem int64, dur float64) Placement {
	t.Helper()
	// It may be started again: it may sit on lent memory (review A, B1).
	pl := placed(t, e.s.Submit(newJob(id, "z", cpus, mem, dur, onNode("there"), rerunnable())))
	e.s.UpdateJobUsage(id, proto.Resources{CPUs: cpus, Mem: mem})
	return pl
}

// Backfill: the shadow of a held job counts what running jobs give back
// when they end by their bookings, in memory and CPUs (review P8, P10).
func TestLendBackfillShadowReadsBookings(t *testing.T) {
	e := lendSetup(t, nil)
	placedOn(t, e, "d", 2, 6*gib, 7200)
	e.step(lendWarmup, useA)
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	v := e.s.view("there", e.clk.Now())
	dEnd := e.s.jobs["d"].alloc.end.Sub(e.clk.Now()).Seconds()
	for _, need := range []proto.Resources{{CPUs: 1, Mem: 55 * gib}, {CPUs: 16, Mem: gib}} {
		sh := v.shadowOf(hold{job: "h", res: need, ask: need}, e.clk.Now())
		if math.IsInf(sh.start, 1) || math.Abs(sh.start-dEnd) > 1 {
			t.Fatalf("a held job of %+v starts in %.0f s, want at d's end in %.0f s", need, sh.start, dEnd)
		}
	}
}

// The short-job rule (a short job stays on the origin and needs only
// memory) reads the origin's bookings: a long job here booked at its
// learned need lets it start at once; where memory is not lent it waits.
func TestLendShortJobOnOrigin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lends  []string
		starts bool
	}{
		{"memory lent", []string{proto.LendCPUs, proto.LendMem}, true},
		{"CPUs only", []string{proto.LendCPUs}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			here := func(now time.Time) proto.NodeState {
				n := lender(now)
				n.Info.Name, n.Self, n.Link, n.Lends = "here", true, proto.LinkInfo{}, tc.lends
				return n
			}
			s := schedAt(t, clk, "here", here(t0))
			placed(t, s.Submit(newJob("long", "x", 12, 50*gib, 3600, learned(5*gib),
				withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
			clk.Advance(2 * time.Second)
			s.UpdateJobUsage("long", useA)
			s.UpdateNode(here(clk.Now()))
			// It needs 20 GiB; by asks the ledger leaves 10.
			short := s.Submit(newJob("short", "y", 1, 20*gib, 3, rerunnable()))
			if !tc.starts {
				pending(t, short)
				if r := reason(s, "short"); !strings.Contains(r, "needs 20.0 GiB") {
					t.Fatalf("reason %q", r)
				}
				return
			}
			if pl := placed(t, short); pl.Node != "here" {
				t.Fatalf("short: %+v", pl)
			}
		})
	}
}

// Relieving a busy origin sends a check where it keeps half the node
// spare; a lending job's unused booking is spare, by bookings and asks.
func TestLendOriginRelief(t *testing.T) {
	clk := &fakeClock{t0}
	busyHere := func(now time.Time) proto.NodeState {
		n := origin(now)
		n.Info.CPUs, n.Info.MemTotal, n.Info.SingleCoreScore = 16, 64*gib, 1000
		n.Reserve = proto.Resources{CPUs: 2, Mem: 4 * gib}
		n.Metrics.MemAvailable = 50 * gib
		n.Metrics.CPUBusy = 0.85 // 13.6 of 16 CPUs busy without kran: fully busy
		return n
	}
	slowLender := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.Info.SingleCoreScore = 900 // slightly slower than origin so relief decides
		return n
	}
	s := schedAt(t, clk, "here", busyHere(t0), slowLender(t0))
	placed(t, s.Submit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, onNode("there"), learned(5*gib))))
	clk.Advance(2 * time.Second)
	s.UpdateNode(slowLender(clk.Now()))
	check := func(id string) Placement {
		j := newJob(id, "y", 1, 2*gib, 600)
		j.Estimate.ResultOnly = true
		return placed(t, s.Submit(j))
	}
	s.UpdateJobUsage("a", useA)
	if pl := check("c1"); pl.Node != "here" {
		t.Fatalf("during a's warm-up there keeps no half spare, yet c1 went %+v", pl)
	}
	s.Release("c1", nil)
	for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", useA)
		s.UpdateNode(slowLender(clk.Now()))
		s.UpdateNode(busyHere(clk.Now()))
	}
	if pl := check("c2"); pl.Node != "there" || !strings.Contains(pl.Reason, "relieving it") {
		t.Fatalf("c2: %+v", pl)
	}
}

// The machine's own admission (a job another origin places here) reads
// its bookings, and keeps the guest's firm flag.
func TestLendAdmitOnTarget(t *testing.T) {
	clk := &fakeClock{t0}
	me := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.Self, n.Link = true, proto.LinkInfo{}
		return n
	}
	s := schedAt(t, clk, "there", me(t0))
	ja := newJob("a", "x", askA.CPUs, askA.Mem, 3600, learned(5*gib))
	if _, err := s.Admit(ja, proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	jb := newJob("b", "y", 8, 24*gib, 600, rerunnable())
	clk.Advance(2 * time.Second)
	s.UpdateJobUsage("a", useA)
	s.UpdateNode(me(clk.Now()))
	for d := 2 * time.Second; d < lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", useA)
		s.UpdateNode(me(clk.Now()))
	}
	if _, err := s.Admit(jb, proto.RuntimeNative); err == nil {
		t.Fatal("b admitted during a's warm-up")
	}
	clk.Advance(2 * time.Second)
	s.UpdateJobUsage("a", useA)
	s.UpdateNode(me(clk.Now()))
	pl, err := s.Admit(jb, proto.RuntimeNative)
	if err != nil {
		t.Fatalf("b refused once a lends: %v", err)
	}
	if pl.Alloc != (proto.Resources{CPUs: 8, Mem: 24 * gib}) || !pl.Borrows {
		t.Fatalf("b's placement %+v, want its ask as alloc, marked a borrower", pl)
	}
	// A firm guest is booked by its learned need too (no exception).
	s2 := schedAt(t, &fakeClock{t0}, "there", me(t0))
	if _, err := s2.Admit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, firmJob(), learned(5*gib)), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	s2.mu.Lock()
	a := s2.foreign["a"]
	s2.mu.Unlock()
	if !a.firm || a.book != (proto.Resources{CPUs: askA.CPUs, Mem: 5 * gib}) {
		t.Fatalf("the admitted firm allocation: firm %v, booked %+v, want its CPU ask and its learned 5 GiB", a.firm, a.book)
	}
}

// A job restored after a restart counts its ask until it is read again,
// keeps its firm flag (review P2) and is booked by the node's current
// rule: a firm job and one of the hold class keep their CPU ask, their
// memory follows use like every job's.
func TestLendRestoreKeepsFirmAndAsk(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []jobOpt
		want proto.Resources // after a warm-up of readings
	}{
		{"lends", nil, proto.Resources{CPUs: 1.5, Mem: 4 * gib}},
		{"firm", []jobOpt{firmJob()}, proto.Resources{CPUs: 12, Mem: 4 * gib}},
		{"hold class", []jobOpt{classJob()}, proto.Resources{CPUs: 12, Mem: 4 * gib}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			node := func(now time.Time) proto.NodeState {
				n := lender(now)
				if tc.name == "hold class" {
					n = holdOn(n, 1, gib)
				}
				return n
			}
			s := schedAt(t, clk, "here", smallOrigin(t0))
			j := newJob("a", "x", askA.CPUs, askA.Mem, 3600, append([]jobOpt{onNode("there"), learned(5 * gib)}, tc.opts...)...)
			// Restored before its node's state is known.
			s.Restore(j, Placement{JobID: "a", Node: "there", Runtime: proto.RuntimeNative, Alloc: askA})
			s.UpdateNode(node(clk.Now()))
			s.mu.Lock()
			a := s.foreign["a"]
			s.view("there", clk.Now())
			got := a.book
			s.mu.Unlock()
			if got != askA {
				t.Fatalf("restored, not read yet: booked %+v, want its ask", got)
			}
			for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
				clk.Advance(2 * time.Second)
				s.UpdateJobUsage("a", useA)
				s.UpdateNode(node(clk.Now()))
			}
			s.mu.Lock()
			s.view("there", clk.Now())
			got = a.book
			s.mu.Unlock()
			if got != tc.want {
				t.Fatalf("after its readings: booked %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A job in a VM runtime: the VM pool and the host memory it is charged
// with read bookings. The evidence case: a host with 12 GiB available and
// a 1-GiB reserve whose VM has touched all its memory, the host holding 17
// GiB of it compressed; one container job (without the Docker socket)
// asked 12 GiB, has a learned need of 1 GiB and uses 0.4 GiB. Where the
// node lends memory, an 8-GiB container job starts beside it at once
// (finding 1); where it lends CPUs only, the 8-GiB job waits, and the
// reason says that placed jobs would take the host below its reserve (not
// that the host is short of memory).
func TestLendVMJobAndHostCharge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		lends  []string
		starts bool
	}{
		{"memory lent", []string{proto.LendCPUs, proto.LendMem}, true},
		{"CPUs only", []string{proto.LendCPUs}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			avail := fgib(24) // when a is placed; then the host's own programs take more
			laptop := func(now time.Time) proto.NodeState {
				n := vmHost(now)
				n.Info.MemTotal = 48 * gib
				n.Info.Runtimes[0].Mem = 48 * gib
				n.Info.Runtimes[1].Mem, n.Info.Runtimes[1].CPUs = fgib(25.4), 10
				n.Reserve = proto.Resources{CPUs: 1, Mem: gib}
				n.Lends, n.MemByUse = tc.lends, true
				n.Metrics.MemAvailable = avail
				n.Metrics.MemPressure = 50
				comp := fgib(15.9)
				n.Metrics.MemCompressed = &comp
				n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.05, MemAvailable: fgib(22.4)}
				inside(&n, fgib(25.4), fgib(24), fgib(4.8))
				n.Metrics.MemCompressed = &comp
				in := n.Metrics.Runtimes[proto.RuntimeContainer].Inside
				in.VMTouched, in.VMCompressed = fgib(26), fgib(16.9)
				return n
			}
			noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
			s := schedAt(t, clk, "here", smallOrigin(t0), laptop(t0))
			// The origin is Linux: on the Mac "there" only its Linux VM matches.
			pl := placed(t, s.Submit(newJob("a", "x", 4, 12*gib, 3600, onNode("there"), learned(gib), noSock)))
			if pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("a: %+v", pl)
			}
			use := proto.Resources{CPUs: 0.1, Mem: fgib(0.4)}
			avail = fgib(12.2)
			clk.Advance(2 * time.Second)
			s.UpdateJobUsage("a", use)
			s.UpdateNode(laptop(clk.Now()))
			// b sits on what a lends (a may still grow 11.6 GiB into the host's
			// compressed pages): only as a job that may be started again, and
			// then as a borrower (review A, B1).
			tb := s.Submit(newJob("b", "y", 4, 8*gib, 600, onNode("there"), noSock, rerunnable()))
			if tc.starts {
				if pl := placed(t, tb); pl.Node != "there" || pl.Runtime != proto.RuntimeContainer || !pl.Borrows {
					t.Fatalf("b: %+v", pl)
				}
				return
			}
			for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
				clk.Advance(2 * time.Second)
				s.UpdateJobUsage("a", use)
				s.UpdateNode(laptop(clk.Now()))
				s.UpdateNode(smallOrigin(clk.Now()))
			}
			pending(t, tb)
			if r := reason(s, "b"); !strings.Contains(r, "below its reserve") || strings.Contains(r, "short of memory") {
				t.Fatalf("reason %q", r)
			}
		})
	}
}

// macVM is a Mac whose Linux VM (16 CPUs, 40 GiB) reads well inside.
func macVM(lends []string, vmAvail int64) func(time.Time) proto.NodeState {
	return func(now time.Time) proto.NodeState {
		n := vmHost(now)
		n.Lends, n.MemByUse = lends, true
		inside(&n, 40*gib, vmAvail, vmAvail)
		return n
	}
}

// The VM pool's own ledger reads bookings, in CPUs (review P13) and
// memory: a container job asks 12 of the VM's 16 CPUs and 30 of its 38
// schedulable GiB, has a learned need of 3 GiB and uses 1 CPU and 2 GiB. A
// second one of 8 CPUs and 20 GiB fits in the VM once the first lends its
// CPUs; its memory was lent from admission.
func TestLendVMPoolLedger(t *testing.T) {
	clk := &fakeClock{t0}
	mac := macVM([]string{proto.LendCPUs, proto.LendMem}, 38*gib)
	noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
	s := schedAt(t, clk, "here", smallOrigin(t0), mac(t0))
	if pl := placed(t, s.Submit(newJob("a", "x", 12, 30*gib, 3600, onNode("there"), learned(3*gib), noSock))); pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("a: %+v", pl)
	}
	use := proto.Resources{CPUs: 1, Mem: 2 * gib}
	clk.Advance(2 * time.Second)
	s.UpdateJobUsage("a", use)
	s.UpdateNode(mac(clk.Now()))
	tb := s.Submit(newJob("b", "y", 8, 20*gib, 600, onNode("there"), noSock, rerunnable()))
	pending(t, tb)
	if r := reason(s, "b"); !strings.Contains(r, "there's Linux VM has") {
		t.Fatalf("reason %q", r)
	}
	for d := time.Duration(0); d < lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", use)
		s.UpdateNode(mac(clk.Now()))
		s.UpdateNode(smallOrigin(clk.Now()))
	}
	if pl := placed(t, tb); pl.Runtime != proto.RuntimeContainer || pl.Alloc.Mem != 20*gib {
		t.Fatalf("b: %+v", pl)
	}
}

// Lending stops for a VM job when the VM itself is short, though the host
// is fine (review fix-next 2): under a tenth of its memory available
// inside, or no good reading from inside.
func TestLendStopsWhenTheVMIsShort(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(n *proto.NodeState)
	}{
		{"VM short", func(n *proto.NodeState) { inside(n, 40*gib, 3*gib, gib) }},
		{"no reading inside", func(n *proto.NodeState) {
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.Inside = nil
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			good := macVM([]string{proto.LendCPUs, proto.LendMem}, 38*gib)
			short := false
			mac := func(now time.Time) proto.NodeState {
				n := good(now)
				if short {
					tc.mut(&n)
				}
				return n
			}
			noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
			s := schedAt(t, clk, "here", smallOrigin(t0), mac(t0))
			placed(t, s.Submit(newJob("a", "x", 12, 30*gib, 3600, onNode("there"), learned(3*gib), noSock)))
			for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
				clk.Advance(2 * time.Second)
				s.UpdateJobUsage("a", proto.Resources{CPUs: 1, Mem: 2 * gib})
				s.UpdateNode(mac(clk.Now()))
			}
			book := func() proto.Resources {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.view("there", clk.Now())
				return s.jobs["a"].alloc.book
			}
			if b := book(); b != (proto.Resources{CPUs: 1.5, Mem: 2 * gib}) {
				t.Fatalf("a books %+v while the VM is fine", b)
			}
			short = true
			clk.Advance(2 * time.Second)
			s.UpdateJobUsage("a", proto.Resources{CPUs: 1, Mem: 2 * gib})
			s.UpdateNode(mac(clk.Now()))
			if b := book(); b != (proto.Resources{CPUs: 12, Mem: 30 * gib}) {
				t.Fatalf("a books %+v with the VM short, want its ask", b)
			}
		})
	}
}

// The runtime's other containers (SPEC §6.3, 2026-11-20): test
// database servers a job left running in a VM use memory nobody books.
// Counted at their peak since they started: the VM's ledger is that much
// smaller, and what they do not use now (their peak less their use) comes
// off its live memory as memory they may take again. Without them a job
// fits; with them it waits.
func TestVMOthersAreBooked(t *testing.T) {
	noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
	with := func(avail, booked, used int64) func(time.Time) proto.NodeState {
		return func(now time.Time) proto.NodeState {
			n := macVM([]string{proto.LendCPUs}, avail)(now)
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.OthersBooked, rm.OthersUsed = booked, used
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
			return n
		}
	}
	for _, tc := range []struct {
		name                string
		avail, booked, used int64
		first               int64 // a job already there (0: none)
		mem                 int64 // what the job asks
		fits                bool
	}{
		// The ledger: 40 GiB less 2 GiB overhead = 38, 10 of it booked by a
		// first job; with 10 GiB of others' peaks 18 are left, under 20.
		{"ledger, no others", 38 * gib, 0, 0, 10 * gib, 20 * gib, true},
		{"ledger, others at their peak", 38 * gib, 10 * gib, 10 * gib, 10 * gib, 20 * gib, false},
		// The live memory: 30 GiB available less 2 overhead = 28; others
		// at 2 GiB now with a 10 GiB peak may take 8 more: 20, under 25.
		{"live, others idle", 30 * gib, 10 * gib, 2 * gib, 0, 25 * gib, false},
		{"live, no others", 30 * gib, 0, 0, 0, 25 * gib, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			node := with(tc.avail, tc.booked, tc.used)
			s := schedAt(t, clk, "here", smallOrigin(t0), node(t0))
			if tc.first > 0 {
				placed(t, s.Submit(newJob("first", "w", 2, tc.first, 3600, onNode("there"), noSock)))
				clk.Advance(2 * time.Second)
				s.UpdateJobUsage("first", proto.Resources{CPUs: 1, Mem: tc.first})
				s.UpdateNode(node(clk.Now()))
			}
			tk := s.Submit(newJob("a", "x", 4, tc.mem, 600, onNode("there"), noSock))
			if !tc.fits {
				pending(t, tk)
				if r := reason(s, "a"); !strings.Contains(r, "there's Linux VM") {
					t.Fatalf("reason %q", r)
				}
				return
			}
			if pl := placed(t, tk); pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("a: %+v", pl)
			}
		})
	}
}

// SPEC §6.3, "a container at rest is booked by its use": test database
// servers in a 40 GiB VM (38 after its overhead) peaked at 20 GiB together
// and use 2 GiB now. At rest the node says they give back 14 GiB (each
// booked at its use and margin, the two largest wakes kept). With 26 GiB
// available in the VM a job of 16 GiB fits: ledger 38 - 6 = 32, live 26 -
// 2 - 4 = 20, where at their peaks the live memory leaves 6. That holds
// for every job, a firm one and one of the class a node holds room for
// too, as the owner decided for booking by use. Where the node reports
// nothing given back (an older node, a stale read), books by asks (lends
// no memory) or its VM is short, the peaks count and the job waits.
func TestVMOthersAtRestAreBookedByUse(t *testing.T) {
	noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
	node := func(lends []string, vmAvail, lent int64, hold bool) func(time.Time) proto.NodeState {
		return func(now time.Time) proto.NodeState {
			n := macVM(lends, vmAvail)(now)
			if hold {
				n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 4, Mem: 4 * gib, For: []string{"class=ci"}}}
			}
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.OthersBooked, rm.OthersUsed, rm.OthersLent = 20*gib, 2*gib, lent
			rm.Others = []proto.OtherContainer{{Name: "db-dev", Counted: 12 * gib, Used: gib, CreatedBy: "0hgone", Lends: 10 * gib},
				{Name: "db-gate1", Counted: 8 * gib, Used: gib, CreatedBy: "0hgone", Lends: lent}}
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
			return n
		}
	}
	mem := []string{proto.LendCPUs, proto.LendMem}
	for _, tc := range []struct {
		name string
		node func(time.Time) proto.NodeState
		opts []jobOpt
		fits bool
	}{
		{"at rest", node(mem, 26*gib, 14*gib, false), nil, true},
		{"at rest, a firm job", node(mem, 26*gib, 14*gib, false), []jobOpt{firmJob()}, true},
		{"at rest, a job of the held class", node(mem, 26*gib, 14*gib, true), []jobOpt{classJob()}, true},
		{"nothing given back (older node, stale read)", node(mem, 26*gib, 0, false), nil, false},
		{"the node books by asks", node([]string{proto.LendCPUs}, 26*gib, 14*gib, false), nil, false},
		{"the VM is short", node(mem, 3*gib, 14*gib, false), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := schedAt(t, clk, "here", smallOrigin(t0), tc.node(t0))
			tk := s.Submit(newJob("b", "x", 4, 16*gib, 600, append([]jobOpt{onNode("there"), noSock}, tc.opts...)...))
			if !tc.fits {
				pending(t, tk)
				if r := reason(s, "b"); !strings.Contains(r, "there's Linux VM") || strings.Contains(r, "recent use") {
					t.Fatalf("reason %q", r)
				}
				return
			}
			if pl := placed(t, tk); pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("b: %+v", pl)
			}
			// A second one does not fit: with the containers at rest booked
			// at 6 GiB the live memory leaves 20 - 16 = 4 GiB, and the reason
			// says how they are counted.
			pending(t, s.Submit(newJob("c", "y", 4, 8*gib, 600, append([]jobOpt{onNode("there"), noSock}, tc.opts...)...)))
			if r := reason(s, "c"); !strings.Contains(r, "containers jobs created, counted at their peak or, where they give room back, at their recent use and a margin (db-dev, db-gate1)") {
				t.Fatalf("reason %q", r)
			}
		})
	}
	// The room a node holds for a class never rests on what they give
	// back: with 34 GiB available (live 28) a job outside the class needs
	// its ask and the held 8 GiB beside the asks within 32 - 14 = 18 GiB,
	// as at their peaks, and waits; the class's own job fits.
	held := func(now time.Time) proto.NodeState {
		n := node(mem, 34*gib, 14*gib, false)(now)
		n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 4, Mem: 8 * gib, For: []string{"class=ci"}}}
		return n
	}
	s := schedAt(t, &fakeClock{t0}, "here", smallOrigin(t0), held(t0))
	pending(t, s.Submit(newJob("out", "x", 4, 16*gib, 600, onNode("there"), noSock)))
	placed(t, s.Submit(newJob("in", "y", 4, 16*gib, 600, onNode("there"), noSock, classJob())))
	// The ask bound counts what they give back as their asks: with
	// mem_asks at 1.0 of the room, asks may reach 32 - 14 = 18 GiB, so a
	// job of 20 waits though bookings and live memory leave room for it.
	bound := func(now time.Time) proto.NodeState {
		n := node(mem, 26*gib, 14*gib, false)(now)
		n.AskLimit = &proto.Resources{CPUs: 1000, Mem: n.Info.MemTotal - n.Reserve.Mem}
		return n
	}
	s = schedAt(t, &fakeClock{t0}, "here", smallOrigin(t0), bound(t0))
	pending(t, s.Submit(newJob("big", "x", 4, 20*gib, 600, onNode("there"), noSock)))
	if r := reason(s, "big"); !strings.Contains(r, "they may ask for together") {
		t.Fatalf("reason %q", r)
	}
	placed(t, s.Submit(newJob("small", "y", 4, 16*gib, 600, onNode("there"), noSock)))
	// The node's own admission judges the same way.
	for _, lent := range []int64{14 * gib, 0} {
		me := func(now time.Time) proto.NodeState {
			n := node(mem, 26*gib, lent, false)(now)
			n.Self, n.Link = true, proto.LinkInfo{}
			return n
		}
		s := schedAt(t, &fakeClock{t0}, "there", me(t0))
		_, err := s.Admit(newJob("f", "x", 4, 16*gib, 600, noSock, firmJob()), proto.RuntimeContainer)
		if (err == nil) != (lent > 0) {
			t.Fatalf("admission with %d GiB given back: %v", lent>>30, err)
		}
	}
}

// The reviewer's probe (OOM round 2): a 40 GiB VM that holds 24 GiB for a
// class, a 7 GiB job of the class pinned there. The machine's own services
// are not counted at their kept peaks (no kran job created them: the node
// reports none), only by what they use now, in the VM's live reading: the
// job is placed, however high their peaks. Containers kran jobs created
// are counted at theirs: with 30 GiB of them the job waits, and its reason
// names them instead of calling their room placed jobs'.
func TestHeldClassAndCountedContainers(t *testing.T) {
	noSock := withReq(func(r *proto.Requirements) { r.NoDocker = true })
	node := func(booked, used int64, names ...string) func(time.Time) proto.NodeState {
		return func(now time.Time) proto.NodeState {
			n := macVM([]string{proto.LendCPUs}, 33*gib)(now) // 38 less 5 GiB the containers use now
			n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 8, Mem: 24 * gib, For: []string{"class=ci"}}}
			rm := n.Metrics.Runtimes[proto.RuntimeContainer]
			rm.OthersBooked, rm.OthersUsed = booked, used
			for _, name := range names {
				rm.Others = append(rm.Others, proto.OtherContainer{Name: name, Counted: booked / int64(len(names)), CreatedBy: "j1"})
			}
			n.Metrics.Runtimes[proto.RuntimeContainer] = rm
			return n
		}
	}
	t.Run("the machine's own services", func(t *testing.T) {
		clk := &fakeClock{t0}
		s := schedAt(t, clk, "here", smallOrigin(t0), node(0, 0)(t0))
		if _, ok := isPlaced(s.Submit(newJob("g", "x", 4, 7*gib, 600, onNode("there"), noSock, classJob()))); !ok {
			t.Fatalf("the class job waits beside the machine's own services: %s", reason(s, "g"))
		}
	})
	t.Run("containers jobs created", func(t *testing.T) {
		clk := &fakeClock{t0}
		s := schedAt(t, clk, "here", smallOrigin(t0), node(30*gib, 5*gib, "db-a", "db-b")(t0))
		tk := s.Submit(newJob("g", "x", 4, 7*gib, 600, onNode("there"), noSock, classJob()))
		if _, ok := isPlaced(tk); ok {
			t.Fatal("placed although 30 GiB of containers jobs created are counted")
		}
		r := reason(s, "g")
		if !strings.Contains(r, "containers jobs created, counted at their peak (db-a, db-b)") || strings.Contains(r, "placed jobs have not used yet") {
			t.Fatalf("reason %q", r)
		}
	})
}

func TestMemoryWarmupForRestartableJobs(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []jobOpt
		want int64
	}{
		{"restartable", []jobOpt{rerunnable()}, 4 * gib},
		{"no retry", nil, 5 * gib},
		{"stdin", []jobOpt{rerunnable(), func(j *proto.Job) { j.Spec.Stdin = true }}, 5 * gib},
		{"firm", []jobOpt{rerunnable(), firmJob()}, 5 * gib},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetup(t, nil, tc.opts...)
			e.step(59*time.Second, useA)
			if got := e.booked().Mem; got != 5*gib {
				t.Fatalf("before 60s: %d", got)
			}
			e.step(time.Second, useA)
			if got := e.booked().Mem; got != tc.want {
				t.Fatalf("at 60s: %d, want %d", got, tc.want)
			}
			e.step(time.Minute, useA)
			if got := e.booked().Mem; got != 4*gib {
				t.Fatalf("at 120s: %d", got)
			}
		})
	}
}
