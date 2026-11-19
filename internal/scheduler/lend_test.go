package scheduler

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Bookings follow use (SPEC §6.3, lend.go). The nodes are "here" (the
// origin) and "there", a Linux peer with 16 CPUs and 64 GiB that lends:
// capacity 14 CPUs and 60 GiB after its 2-CPU, 4-GiB reserve. Job "a" asks
// 12 CPUs and 48 GiB and uses 1 CPU and 4 GiB; "b" asks 8 CPUs and 24 GiB.
// Without lending b fits on no bound there: the ledger leaves 12 GiB, the
// live memory 56 − 4 − 44 = 8 GiB, the CPUs 2 (× 1.25). Once a lends,
// it books max(4 × 1.5, 4 + 1) = 6 GiB and max(1.5, 2) = 2 CPUs, and b fits
// on every bound: ledger 54 GiB, live 56 − 4 − 2 = 50 GiB, 12 CPUs.

func lender(now time.Time) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "linux", Arch: "arm64", CPUs: 16, PerfCPUs: 16, MemTotal: 64 * gib,
			DiskTotal: 1800 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 16, Mem: 64 * gib, Available: true}},
		},
		Status: proto.NodeOnline, Accepts: true, Bookings: proto.BookingsUse,
		Reserve: proto.Resources{CPUs: 2, Mem: 4 * gib},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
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

type lendEnv struct {
	t    *testing.T
	clk  *fakeClock
	s    *sched
	node func(time.Time) proto.NodeState
}

// lendSetup places a on there and returns the scheduler. mut changes how
// "there" reports itself.
func lendSetup(t *testing.T, mut func(n *proto.NodeState), aOpts ...jobOpt) *lendEnv {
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
	pl := placed(t, s.Submit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, append([]jobOpt{onNode("there")}, aOpts...)...)))
	if pl.Node != "there" || pl.Alloc != askA {
		t.Fatalf("a: %+v", pl)
	}
	e := &lendEnv{t: t, clk: clk, s: s, node: node}
	// The first reading comes after the placement.
	clk.Advance(2 * time.Second)
	e.step(0, useA)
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

func (e *lendEnv) booked() proto.Resources {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	e.s.view("there", e.clk.Now())
	return e.s.jobs["a"].alloc.book
}

func bJob(opts ...jobOpt) *proto.Job {
	return newJob("b", "y", 8, 24*gib, 600, append([]jobOpt{onNode("there")}, opts...)...)
}

// First placement and a pinned job: b waits while a books its ask (the
// warm-up), and starts beside a once a lends what it does not use.
func TestLendFirstPlacementOfPinnedJob(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup-2*time.Second, useA)
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v during its warm-up, want its ask", b)
	}
	tb := e.s.Submit(bJob())
	pending(t, tb)
	if r := reason(e.s, "b"); !strings.Contains(r, "there has") {
		t.Fatalf("reason %q", r)
	}
	e.step(2*time.Second, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: 2, Mem: 6 * gib}) {
		t.Fatalf("a books %+v after its warm-up, want 2 CPUs and 6 GiB", b)
	}
	pl := placed(t, tb)
	if pl.Node != "there" || pl.Alloc != (proto.Resources{CPUs: 8, Mem: 24 * gib}) {
		t.Fatalf("b: %+v (its alloc must stay its ask)", pl)
	}
}

// The same with b free to go anywhere: first placement picks there.
func TestLendFirstPlacementUnpinned(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	pl := placed(t, e.s.Submit(newJob("b", "y", 8, 24*gib, 600)))
	if pl.Node != "there" {
		t.Fatalf("b: %+v", pl)
	}
}

// Nothing is lent on a node that keeps every ask (bookings = "ask"), on
// one that does not say (older than lending), for a firm job, or while the
// host is short of memory.
func TestLendOnlyWhereAndWhenAllowed(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(n *proto.NodeState)
		opts []jobOpt
	}{
		{"node keeps asks", func(n *proto.NodeState) { n.Bookings = proto.BookingsAsk }, nil},
		{"older node", func(n *proto.NodeState) { n.Bookings = "" }, nil},
		{"firm job", nil, []jobOpt{withReq(func(r *proto.Requirements) { r.Firm = true })}},
		{"host short of memory", func(n *proto.NodeState) { n.Metrics.MemPressure = 30 }, nil},
		{"no metrics", func(n *proto.NodeState) { n.Metrics.Time = time.Time{} }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetup(t, tc.mut, tc.opts...)
			e.step(10*time.Minute, useA)
			if b := e.booked(); b != askA {
				t.Fatalf("a books %+v, want its ask", b)
			}
			if tc.mut != nil {
				// Pending on every bound only where the node's figures stand.
				pending(t, e.s.Submit(bJob()))
			}
		})
	}
}

// A booking grows back at the next reading when the job uses more, never
// above its ask; memory keeps its peak, CPU forgets it after five minutes.
func TestLendGrowsBackAndKeepsMemoryPeak(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	e.step(2*time.Second, proto.Resources{CPUs: 6, Mem: 20 * gib})
	if b := e.booked(); b != (proto.Resources{CPUs: 9, Mem: 30 * gib}) {
		t.Fatalf("after a reading of 6 CPUs and 20 GiB a books %+v, want 9 CPUs, 30 GiB", b)
	}
	e.step(2*time.Second, proto.Resources{CPUs: 11, Mem: 40 * gib})
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v, want at most its ask", b)
	}
	// Back to little use: memory stays at its peak's booking, CPU after
	// its window drops back.
	e.step(lendCPUWindow+2*lendCPUBucket, useA)
	if b := e.booked(); b.Mem != askA.Mem || b.CPUs != 2 {
		t.Fatalf("a books %+v, want its memory ask (peak 40 GiB) and 2 CPUs", b)
	}
}

// A job whose readings stop counts its ask again, and lends again only
// after a new warm-up.
func TestLendStopsWhenReadingsStop(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 6*gib {
		t.Fatalf("a books %+v", b)
	}
	e.clk.Advance(lendStale + time.Second)
	e.s.UpdateNode(e.node(e.clk.Now()))
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v without a fresh reading, want its ask", b)
	}
	e.step(lendWarmup-2*time.Second, useA)
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v before a new warm-up ended", b)
	}
	e.step(2*time.Second, useA)
	if b := e.booked(); b.Mem != 6*gib {
		t.Fatalf("a books %+v after the new warm-up", b)
	}
}

// The ask stays the job's alloc (its cap's source) and the node reports
// what is booked, lent and in use.
func TestLendKeepsAskAndReportsLent(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(lendWarmup, useA)
	snap := e.s.Snapshot()
	if pl := snap.Placements["a"]; pl.Alloc != askA {
		t.Fatalf("a's placement %+v: the alloc must stay the ask", pl)
	}
	if got := snap.Allocated["there"]; got != (proto.Resources{CPUs: 2, Mem: 6 * gib}) {
		t.Errorf("allocated %+v", got)
	}
	if got := snap.Lent["there"]; got != (proto.Resources{CPUs: 10, Mem: 42 * gib}) {
		t.Errorf("lent %+v", got)
	}
	if got := snap.InUse["there"]; got != useA {
		t.Errorf("in use %+v", got)
	}
}

// The wait estimate counts what a running job gives back when it ends by
// its booking: with a lending, its end frees only 6 GiB, so a job that
// needs more than that waits for the job behind it.
func TestLendWaitEstimateReadsBookings(t *testing.T) {
	e := lendSetup(t, nil)
	// d: another job there, 2 CPUs and 40 GiB, using all of it, ending
	// after a (a ends in an hour, d in two).
	d := placedOn(t, e, "d", 2, 6*gib, 7200)
	_ = d
	e.step(lendWarmup, useA)
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	v := e.s.view("there", e.clk.Now())
	rt := v.rts[0]
	// 60 GiB ledger: a books 6, d 6: 48 free. 55 GiB need: fits once d
	// ends too (54 free once a ends, 60 once d ends; were a counted by its
	// ask, its end would free 48).
	wait := v.waitFor(rt, 1, 55*gib, e.clk.Now())
	if math.IsInf(wait, 1) {
		t.Fatalf("wait %v", wait)
	}
	dEnd := e.s.jobs["d"].alloc.end.Sub(e.clk.Now()).Seconds()
	if math.Abs(wait-dEnd) > 1 {
		t.Fatalf("waits %.0f s, want d's end in %.0f s (a's end frees only its booking)", wait, dEnd)
	}
}

// placedOn places a job of cpus and mem on there and reports it using all of it.
func placedOn(t *testing.T, e *lendEnv, id string, cpus float64, mem int64, dur float64) Placement {
	t.Helper()
	pl := placed(t, e.s.Submit(newJob(id, "z", cpus, mem, dur, onNode("there"))))
	e.s.UpdateJobUsage(id, proto.Resources{CPUs: cpus, Mem: mem})
	return pl
}

// Backfill: the shadow of a held job counts what running jobs give back
// when they end by their bookings.
func TestLendBackfillShadowReadsBookings(t *testing.T) {
	e := lendSetup(t, nil)
	placedOn(t, e, "d", 2, 6*gib, 7200)
	e.step(lendWarmup, useA)
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	v := e.s.view("there", e.clk.Now())
	sh := v.shadowOf(hold{job: "h", res: proto.Resources{CPUs: 1, Mem: 55 * gib}}, e.clk.Now())
	dEnd := e.s.jobs["d"].alloc.end.Sub(e.clk.Now()).Seconds()
	if math.IsInf(sh.start, 1) || math.Abs(sh.start-dEnd) > 1 {
		t.Fatalf("the held job starts in %.0f s, want at d's end in %.0f s", sh.start, dEnd)
	}
}

// The short-job rule (a short job stays on the origin and needs only
// memory) reads the origin's bookings: a long job here that lends lets it
// start at once.
func TestLendShortJobOnOrigin(t *testing.T) {
	clk := &fakeClock{t0}
	here := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.Info.Name, n.Self, n.Link = "here", true, proto.LinkInfo{}
		return n
	}
	s := schedAt(t, clk, "here", here(t0))
	placed(t, s.Submit(newJob("long", "x", 12, 50*gib, 3600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
	s.UpdateJobUsage("long", useA)
	// During the warm-up the short job waits: it needs 20 GiB, the ledger
	// leaves 10.
	short := s.Submit(newJob("short", "y", 1, 20*gib, 3))
	pending(t, short)
	if r := reason(s, "short"); !strings.Contains(r, "too short to send elsewhere") {
		t.Fatalf("reason %q", r)
	}
	for d := time.Duration(0); d < lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("long", useA)
		s.UpdateNode(here(clk.Now()))
	}
	if pl := placed(t, short); pl.Node != "here" {
		t.Fatalf("short: %+v", pl)
	}
}

// Relieving a busy origin sends a check where it keeps half the node
// spare; a lending job's unused booking is spare.
func TestLendOriginRelief(t *testing.T) {
	clk := &fakeClock{t0}
	busyHere := func(now time.Time) proto.NodeState {
		n := origin(now)
		n.Info.CPUs, n.Info.MemTotal = 16, 64*gib
		n.Reserve = proto.Resources{CPUs: 2, Mem: 4 * gib}
		n.Metrics.MemAvailable = 50 * gib
		n.Metrics.CPUBusy = 0.85 // 13.6 of 16 CPUs busy without kran: fully busy
		return n
	}
	s := schedAt(t, clk, "here", busyHere(t0), lender(t0))
	placed(t, s.Submit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, onNode("there"))))
	clk.Advance(2 * time.Second)
	s.UpdateNode(lender(clk.Now()))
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
		s.UpdateNode(lender(clk.Now()))
		s.UpdateNode(busyHere(clk.Now()))
	}
	if pl := check("c2"); pl.Node != "there" || !strings.Contains(pl.Reason, "relieving it") {
		t.Fatalf("c2: %+v", pl)
	}
}

// The machine's own admission (a job another origin places here) reads
// its bookings.
func TestLendAdmitOnTarget(t *testing.T) {
	clk := &fakeClock{t0}
	me := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.Self, n.Link = true, proto.LinkInfo{}
		return n
	}
	s := schedAt(t, clk, "there", me(t0))
	ja := newJob("a", "x", askA.CPUs, askA.Mem, 3600)
	if _, err := s.Admit(ja, proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	jb := newJob("b", "y", 8, 24*gib, 600)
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
	if pl.Alloc != (proto.Resources{CPUs: 8, Mem: 24 * gib}) {
		t.Fatalf("b's alloc %+v, want its ask", pl.Alloc)
	}
	// A firm guest lends nothing.
	s2 := schedAt(t, &fakeClock{t0}, "there", me(t0))
	firm := newJob("a", "x", askA.CPUs, askA.Mem, 3600, withReq(func(r *proto.Requirements) { r.Firm = true }))
	if _, err := s2.Admit(firm, proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	s2.mu.Lock()
	a := s2.foreign["a"]
	s2.mu.Unlock()
	if !a.firm {
		t.Fatal("the admitted allocation does not keep the job's firm flag")
	}
}

// A job in a VM runtime: the VM pool and the host memory it is charged
// with read bookings. The evidence case: a host with 12 GiB available and
// a 1-GiB reserve whose VM has touched all its memory, the host holding 17
// GiB of it compressed; one container job booked 12 GiB and uses 0.4 GiB.
// Before it lends, an 8-GiB container job waits, and the reason says that
// placed jobs would take the host below its reserve (not that the host is
// short of memory); once it lends the job starts.
func TestLendVMJobAndHostCharge(t *testing.T) {
	clk := &fakeClock{t0}
	avail := fgib(24) // when a is placed; then the host's own programs take more
	laptop := func(now time.Time) proto.NodeState {
		n := vmHost(now)
		n.Info.MemTotal = 48 * gib
		n.Info.Runtimes[0].Mem = 48 * gib
		n.Info.Runtimes[1].Mem, n.Info.Runtimes[1].CPUs = fgib(25.4), 10
		n.Reserve = proto.Resources{CPUs: 1, Mem: gib}
		n.Bookings = proto.BookingsUse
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
	s := schedAt(t, clk, "here", smallOrigin(t0), laptop(t0))
	// The origin is Linux: on the Mac "there" only its Linux VM matches.
	pl := placed(t, s.Submit(newJob("a", "x", 4, 12*gib, 3600, onNode("there"))))
	if pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("a: %+v", pl)
	}
	use := proto.Resources{CPUs: 0.1, Mem: fgib(0.4)}
	avail = fgib(12.2)
	clk.Advance(2 * time.Second)
	s.UpdateJobUsage("a", use)
	s.UpdateNode(laptop(clk.Now()))
	tb := s.Submit(newJob("b", "y", 4, 8*gib, 600, onNode("there")))
	clk.Advance(time.Minute)
	s.UpdateJobUsage("a", use)
	s.UpdateNode(laptop(clk.Now()))
	pending(t, tb)
	for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", use)
		s.UpdateNode(laptop(clk.Now()))
		s.UpdateNode(smallOrigin(clk.Now()))
	}
	if pl := placed(t, tb); pl.Node != "there" || pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("b: %+v", pl)
	}
}

// The VM pool's own ledger reads bookings: a container job asks 30 of the
// VM's 38 schedulable GiB and uses 2; a second one of 20 GiB fits in the
// VM only once the first lends.
func TestLendVMPoolLedger(t *testing.T) {
	clk := &fakeClock{t0}
	mac := func(now time.Time) proto.NodeState {
		n := vmHost(now)
		n.Bookings = proto.BookingsUse
		n.Metrics.MemPressureMeasured = true
		return n
	}
	s := schedAt(t, clk, "here", smallOrigin(t0), mac(t0))
	if pl := placed(t, s.Submit(newJob("a", "x", 4, 30*gib, 3600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("a: %+v", pl)
	}
	use := proto.Resources{CPUs: 1, Mem: 2 * gib}
	clk.Advance(2 * time.Second)
	s.UpdateJobUsage("a", use)
	s.UpdateNode(mac(clk.Now()))
	tb := s.Submit(newJob("b", "y", 4, 20*gib, 600, onNode("there")))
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
