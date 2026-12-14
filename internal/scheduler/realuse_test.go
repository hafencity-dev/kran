package scheduler

import (
	"math"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Memory booked by real use (SPEC §6.3, 2026-11-26): its warm-up books the
// learned need (or what it shows above it); its start-up ramp within the
// warm-up is no growth to expect again, so a job that climbed to 6 GiB and
// holds there books 6 GiB after it, not 6 plus its climb.
func TestLendStartupRampIsNoGrowth(t *testing.T) {
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib / 2})
	for _, m := range []int64{gib, 2 * gib, 4 * gib, 6 * gib} {
		e.step(20*time.Second, proto.Resources{CPUs: 1, Mem: m})
	}
	if b := e.booked(); b.Mem != 6*gib {
		t.Fatalf("a books %s in its warm-up at 6 GiB used (learned 5), want 6 GiB", fmtBytes(b.Mem))
	}
	e.step(lendWarmup, proto.Resources{CPUs: 1, Mem: 6 * gib})
	if b := e.booked(); b.Mem != 6*gib {
		t.Fatalf("a books %s after its warm-up holding 6 GiB, want 6 GiB (its ramp is no growth)", fmtBytes(b.Mem))
	}
}

// A job that grows late is booked by its growth at the next reading: held
// at 4 GiB for ten minutes it books 4; one reading at 12 GiB books 12 plus
// the 8 it grew, and a job that fitted beside the 4 waits; when it holds at
// 12 its rise leaves the window and it books 12.
func TestLendLateGrowthIsBookedAtOnce(t *testing.T) {
	e := lendSetup(t, nil)
	e.step(10*time.Minute, useA)
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a books %s held at 4 GiB, want 4 GiB", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 12 * gib})
	if b := e.booked(); b.Mem != 20*gib {
		t.Fatalf("a books %s after growing to 12 GiB, want 20 GiB (12 used, 8 grown)", fmtBytes(b.Mem))
	}
	// 56 GiB available, 4 reserve, a now uses 12: a job of 34 GiB that may
	// borrow would fit beside a booked at 12 (52 − 12 = 40 live, 60 − 12
	// ledger) but not beside its 20 GiB booking (60 − 20 = 40 ledger, live
	// 52 − 12 − 8 = 32).
	pending(t, e.s.Submit(newJob("g", "y", 1, 34*gib, 600, onNode("there"), rerunnable())))
	e.step(lendMemWindow+2*lendMemBucket, proto.Resources{CPUs: 1, Mem: 12 * gib})
	if b := e.booked(); b.Mem != 12*gib {
		t.Fatalf("a books %s held at 12 GiB, want 12 GiB once its rise left the window", fmtBytes(b.Mem))
	}
}

// Admission stops while the node is short of memory (SPEC §6.3, never
// lent): with memory pressure every job counts its ask again, so a job
// that fits beside a's use-based booking (20 GiB available, 4 reserved,
// a uses 4 of its 48) waits: beside a at its ask nothing is left.
func TestLendAdmissionStopsUnderMemoryPressure(t *testing.T) {
	press := false
	e := lendSetup(t, func(n *proto.NodeState) {
		if n.Metrics.Time.After(t0) {
			n.Metrics.MemAvailable = 20 * gib
		}
		if press {
			n.Metrics.MemPressure = shortMemPSI + 5
		}
	})
	e.step(lendWarmup, useA)
	press = true
	e.step(2*time.Second, useA)
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v under memory pressure, want its ask", b)
	}
	pending(t, e.s.Submit(newJob("h", "y", 1, 8*gib, 600, onNode("there"), rerunnable())))
	press = false
	e.step(2*time.Second, useA)
	placed(t, e.s.Submit(newJob("i", "y", 1, 8*gib, 600, onNode("there"), rerunnable())))
}

// The node's own scheduler says what of its bookings jobs book at their
// full ask (proto.NodeState.BookedByAsk): a job without a learned need in
// its warm-up, then nothing once it books by use.
func TestBookedByAskOnTheOwnNode(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "there", lender(t0))
	placed(t, s.Submit(newJob("a", "x", 2, 8*gib, 3600)))
	read := func(d time.Duration) {
		end := clk.Now().Add(d)
		for !clk.Now().After(end) {
			s.UpdateJobUsage("a", proto.Resources{CPUs: 1, Mem: 2 * gib})
			s.UpdateNode(lender(clk.Now()))
			clk.Advance(2 * time.Second)
		}
	}
	read(10 * time.Second)
	if got := s.Snapshot().BookedByAsk["there"]; got.Mem != 8*gib {
		t.Fatalf("booked by ask %+v in its warm-up, want its 8 GiB ask", got)
	}
	read(lendWarmup)
	snap := s.Snapshot()
	if got := snap.BookedByAsk["there"]; got.Mem != 0 || snap.Booked["there"].Mem != 2*gib {
		t.Fatalf("booked %+v, by ask %+v after its warm-up, want 2 GiB by use and nothing by ask", snap.Booked["there"], got)
	}
}

// An ask below the job's need (SPEC §6.3, 2026-11-26: a walls shard at
// --mem 7G used 11 GiB): where memory is booked by use the job books what
// it uses above its ask, also while it is firm or the node is short, and a
// job that fitted beside its ask waits.
func TestLendBookingNeverBelowUse(t *testing.T) {
	press := false
	e := lendSetup(t, func(n *proto.NodeState) {
		if press {
			n.Metrics.MemPressure = shortMemPSI + 5
		}
	}, firmJob())
	e.step(lendWarmup, proto.Resources{CPUs: 1, Mem: 52 * gib}) // above its 48 GiB ask
	if b := e.booked(); b.Mem != 52*gib {
		t.Fatalf("a (firm) books %s using 52 GiB of a 48 GiB ask, want 52 GiB", fmtBytes(b.Mem))
	}
	press = true
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 52 * gib})
	if b := e.booked(); b.Mem != 52*gib {
		t.Fatalf("a books %s with the node short, want what it uses, 52 GiB", fmtBytes(b.Mem))
	}
	press = false
	// 60 GiB kran may book: beside its 48 GiB ask 12 would fit, beside the
	// 52 it uses only 8.
	pending(t, e.s.Submit(newJob("k", "y", 1, 10*gib, 600, onNode("there"), rerunnable())))
}

// idleEnv is a node as one stood on 2026-12-01 at 13:20Z: a job of 4
// CPUs and 13.5 GiB ("a", no learned need, its work in a server out of
// its reading) on a node of 64 GiB with a 4 GiB reserve, whose measured
// available memory is base less what a and b use now (b: a job placed
// beside a later) and less outside, what the node's other processes use
// (a's server among them), set after a's admission. Its jobs run in its
// container runtime (containerOnly): no native kran job is booked there.
type idleEnv struct {
	t          *testing.T
	clk        *fakeClock
	s          *sched
	base       int64
	useA, useB proto.Resources
	bPlaced    bool
	outside    int64
	mut        func(n *proto.NodeState)
}

const idleAsk = 27 * gib / 2 // 13.5 GiB

var idleUse = proto.Resources{CPUs: 0.01, Mem: 2 * gib / 5} // 0.4 GiB

func newIdleEnv(t *testing.T, base, outside int64, mut func(n *proto.NodeState), aOpts ...jobOpt) *idleEnv {
	t.Helper()
	e := &idleEnv{t: t, clk: &fakeClock{t0}, base: base, useA: idleUse, mut: mut}
	e.s = schedAt(t, e.clk, "here", smallOrigin(t0), e.node(t0))
	pl := placed(t, e.s.Submit(newJob("a", "x", 4, idleAsk, 3600, append([]jobOpt{onNode("there")}, aOpts...)...)))
	if pl.Node != "there" {
		t.Fatalf("a: %+v", pl)
	}
	e.outside = outside
	e.clk.Advance(2 * time.Second)
	e.step(0)
	return e
}

func (e *idleEnv) node(now time.Time) proto.NodeState {
	n := lender(now)
	containerOnly(&n)
	n.Metrics.MemAvailable = e.base - e.outside - e.useA.Mem - e.useB.Mem
	if e.mut != nil {
		e.mut(&n)
	}
	return n
}

// step advances the clock by d in readings every 2 s.
func (e *idleEnv) step(d time.Duration) {
	end := e.clk.Now().Add(d)
	for {
		e.s.UpdateJobUsage("a", e.useA)
		if e.bPlaced {
			e.s.UpdateJobUsage("b", e.useB)
		}
		e.s.UpdateNode(e.node(e.clk.Now()))
		e.s.UpdateNode(smallOrigin(e.clk.Now()))
		if !e.clk.Now().Before(end) {
			return
		}
		e.clk.Advance(min(2*time.Second, end.Sub(e.clk.Now())))
	}
}

func (e *idleEnv) booked(id string) proto.Resources {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	e.s.view("there", e.clk.Now())
	return e.s.jobs[id].alloc.book
}

// containerOnly makes the node offer only its container runtime, on its own
// kernel (no memory of its own): every job placed there runs in Docker's
// cgroups, outside kran.slice.
func containerOnly(n *proto.NodeState) {
	rt := n.Info.Runtimes[0]
	rt.Kind, rt.Docker = proto.RuntimeContainer, true
	n.Info.Runtimes = []proto.Runtime{rt}
}

// An idle reading is a measurement (SPEC §6.3): the job of
// 2026-12-01 that read 0.01 CPUs and 0.4 GiB for 43 minutes of a 13.5 GiB
// ask (its database tests ran in a Postgres container out of its reading)
// is booked at the 0.4 GiB it uses. The node offers the rest only to a job
// that may be started again, and only within what it measures as free:
// 12 GiB available less the 4 GiB reserve is 8, so a 7 GiB borrower starts
// and then a 2 GiB one waits, though the ledger has 50 GiB left. A job
// that may not be started again still needs a's whole ask beside it.
func TestLendIdleJobIsBookedByItsUse(t *testing.T) {
	e := newIdleEnv(t, 56*gib, 44*gib-idleUse.Mem, nil)
	e.step(43 * time.Minute)
	if b := e.booked("a"); b.Mem != idleUse.Mem || math.Abs(b.CPUs-0.26) > 1e-9 {
		t.Fatalf("a job reading 0.01 CPUs and 0.4 GiB for 43 minutes books %s and %g CPUs, want the 0.4 GiB it uses and 0.26 CPUs", fmtBytes(b.Mem), b.CPUs)
	}
	pl := placed(t, e.s.Submit(newJob("b", "y", 1, 7*gib, 600, onNode("there"), rerunnable())))
	if !pl.Borrows {
		t.Fatalf("b starts on room a booked and does not use, so it borrows: %+v", pl)
	}
	pending(t, e.s.Submit(newJob("c", "y", 1, 2*gib, 600, onNode("there"), rerunnable())))
	pending(t, e.s.Submit(newJob("d", "z", 1, 1*gib, 600, onNode("there"))))
}

// An idle job that wakes and allocates (SPEC §6.3): a, idle at 0.4 GiB for
// ten minutes, lends; b (7 GiB, may be started again) starts beside it
// within the node's measured free memory (24 − 4 reserve = 20 GiB). At the
// first reading of a at 4 GiB it books 4 plus the 3.6 it grew, 7.6 GiB, and
// what is left live (13.4 available − 4 − 3.6 not used yet) keeps a 6 GiB
// borrower out. When a grows to 12 GiB the node is short (available below
// its reserve): every job counts its ask again and nothing more starts.
// Who the kernel would end is not the scheduler's to show: both run in
// containers here (a borrower scores 1000 under rootful Docker, nothing
// under rootless), outside kran.slice.
func TestLendIdleJobThatWakesIsBookedAtItsFirstReading(t *testing.T) {
	e := newIdleEnv(t, 56*gib, 32*gib-idleUse.Mem, nil)
	e.step(10 * time.Minute)
	pl := placed(t, e.s.Submit(newJob("b", "y", 1, 7*gib, 3600, onNode("there"), rerunnable())))
	if !pl.Borrows {
		t.Fatalf("b starts on room a booked and does not use, so it borrows: %+v", pl)
	}
	e.bPlaced, e.useB = true, proto.Resources{CPUs: 1, Mem: 7 * gib}
	e.step(lendWarmup)
	e.useA = proto.Resources{CPUs: 2, Mem: 4 * gib}
	e.step(0)
	if b := e.booked("a"); b.Mem != 4*gib+(4*gib-idleUse.Mem) {
		t.Fatalf("a books %s at its first reading of 4 GiB after 0.4, want 7.6 GiB (4 used, 3.6 grown)", fmtBytes(b.Mem))
	}
	pending(t, e.s.Submit(newJob("c", "y", 1, 6*gib, 600, onNode("there"), rerunnable())))
	e.useA = proto.Resources{CPUs: 2, Mem: 12 * gib}
	e.step(2 * time.Second)
	if b := e.booked("a"); b.Mem != idleAsk {
		t.Fatalf("a books %s with the node short, want its 13.5 GiB ask", fmtBytes(b.Mem))
	}
	pending(t, e.s.Submit(newJob("d", "y", 1, gib/2, 600, onNode("there"), rerunnable())))
}

// A firm job and one of the node's hold class that read idle (SPEC §6.3):
// changed, their memory is booked by their use like every job's (they kept
// their ask under the old idle rule); unchanged, their CPUs stay at their
// ask, and a job inside its warm-up books its learned need as before.
func TestLendIdleFirmAndHoldClassJobsBookTheirUse(t *testing.T) {
	idle := proto.Resources{CPUs: 0.01, Mem: 40 << 20}
	for _, tc := range []struct {
		name string
		mut  func(n *proto.NodeState)
		opt  jobOpt
	}{
		{"firm", nil, firmJob()},
		{"hold class", func(n *proto.NodeState) { *n = holdOn(*n, 4, 8*gib) }, classJob()},
		{"plain", nil, func(*proto.Job) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetupUse(t, func(n *proto.NodeState) {
				containerOnly(n)
				if tc.mut != nil {
					tc.mut(n)
				}
			}, idle, tc.opt)
			e.step(time.Minute, idle)
			if b := e.booked(); b.Mem != 5*gib {
				t.Fatalf("a books %s idle in its warm-up, want its learned 5 GiB (no change)", fmtBytes(b.Mem))
			}
			e.step(10*time.Minute, idle)
			b := e.booked()
			if b.Mem != idle.Mem {
				t.Fatalf("a (%s) books %s reading 40 MiB idle for 10 minutes, want the 40 MiB it uses", tc.name, fmtBytes(b.Mem))
			}
			if tc.name != "plain" && b.CPUs != askA.CPUs {
				t.Fatalf("a (%s) books %g CPUs, want its CPU ask (no change)", tc.name, b.CPUs)
			}
		})
	}
}

// Where an idle job keeps its memory ask (SPEC §6.3, idleKeepsAskOn): on a
// Linux node while a native kran job is booked there, every idle job does:
// a native one (it runs in kran.slice), and a container one beside a
// native job (when it wakes on room a borrower took, the machine falls
// below its reserve and kran.slice's limit with it, and the kernel ends a
// native job, not the borrower). A container job on a Linux node without
// native kran jobs is booked by its use (TestLendIdleJobIsBookedByItsUse).
func TestLendIdleJobKeepsItsAskBesideNativeJobsOnLinux(t *testing.T) {
	idle := proto.Resources{CPUs: 0.01, Mem: 40 << 20}
	t.Run("native", func(t *testing.T) {
		e := lendSetupUse(t, nil, idle)
		e.step(10*time.Minute, idle)
		if b := e.booked(); b.Mem != askA.Mem {
			t.Fatalf("a native job reading 40 MiB idle for 10 minutes on Linux books %s, want its 48 GiB ask", fmtBytes(b.Mem))
		}
		pending(t, e.s.Submit(bJob(rerunnable())))
	})
	t.Run("container beside a native job", func(t *testing.T) {
		both := func(n *proto.NodeState) {
			rt := n.Info.Runtimes[0]
			rt.Kind, rt.Docker = proto.RuntimeContainer, true
			n.Info.Runtimes = append(n.Info.Runtimes, rt)
		}
		e := lendSetupUse(t, func(n *proto.NodeState) { containerOnly(n) }, idle)
		e.step(10*time.Minute, idle)
		if b := e.booked(); b.Mem != idle.Mem {
			t.Fatalf("a container job reading 40 MiB idle on Linux without native jobs books %s, want the 40 MiB it uses", fmtBytes(b.Mem))
		}
		// The node offers its native runtime again and a native job starts
		// there: from then on a books its ask.
		e.node = func(now time.Time) proto.NodeState { n := lender(now); both(&n); return n }
		e.step(2*time.Second, idle)
		pl := placed(t, e.s.Submit(newJob("n", "z", 1, 1*gib, 600, onNode("there"))))
		if pl.Runtime != proto.RuntimeNative {
			t.Fatalf("n: %+v", pl)
		}
		e.step(2*time.Second, idle)
		if b := e.booked(); b.Mem != askA.Mem {
			t.Fatalf("a container job reading idle beside a native job on Linux books %s, want its 48 GiB ask", fmtBytes(b.Mem))
		}
	})
}

// A node whose container runtime gives borrowers no kill score (SPEC §6.3,
// proto.Runtime.NoKillScore; none in this version, where rootless Docker
// takes the borrower's raise too): an idle container job keeps its memory
// ask there, and a borrower waits; on a node whose runtime sets the score
// the same job is booked by its use.
func TestLendIdleJobKeepsItsAskWhereBorrowersHaveNoKillScore(t *testing.T) {
	idle := proto.Resources{CPUs: 0.01, Mem: 40 << 20}
	for _, tc := range []struct {
		name    string
		noScore bool
		want    int64
	}{
		{"no kill score", true, askA.Mem},
		{"scored", false, idle.Mem},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetupUse(t, func(n *proto.NodeState) {
				containerOnly(n)
				n.Info.Runtimes[0].NoKillScore = tc.noScore
			}, idle)
			e.step(10*time.Minute, idle)
			if b := e.booked(); b.Mem != tc.want {
				t.Fatalf("an idle container job on a node whose borrowers get %s books %s, want %s", tc.name, fmtBytes(b.Mem), fmtBytes(tc.want))
			}
			if tc.noScore {
				pending(t, e.s.Submit(bJob(rerunnable())))
			}
		})
	}
}
