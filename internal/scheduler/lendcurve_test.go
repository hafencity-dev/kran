package scheduler

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Memory by age (SPEC §6.3, lend.go): a job whose family has a use curve
// is booked at the curve's entry for its age. The curve here is a build
// followed by tests: its runs still reached 8 GiB from any age under 2
// minutes, 3 GiB from 2 minutes on and 2 GiB from 4 minutes on.
var buildThenTests = []int64{8 * gib, 8 * gib, 8 * gib, 8 * gib, 3 * gib, 2 * gib}

func curve(c []int64) jobOpt { return func(j *proto.Job) { j.Estimate.MemCurve = c } }

// The booking follows the curve: from admission its first entry (not the
// learned need), then its entry at the job's age, never below the run's own
// recent use and growth, and past the curve's last entry (an age too few
// runs lived to) today's rule.
func TestLendBooksByTheCurveAtTheJobsAge(t *testing.T) {
	c := []int64{8 * gib, 8 * gib, 8 * gib, 8 * gib, 3 * gib, gib * 3 / 2} // to 8 minutes
	one := proto.Resources{CPUs: 1, Mem: gib}
	e := lendSetupUse(t, nil, one, curve(c))
	if b := e.booked(); b.Mem != 8*gib {
		t.Fatalf("a books %s at its start, want the curve's first entry, 8 GiB", fmtBytes(b.Mem))
	}
	e.step(150*time.Second, one)
	if b := e.booked(); b.Mem != 3*gib {
		t.Fatalf("a books %s at %s using 1 GiB, want the curve's 3 GiB", fmtBytes(b.Mem), e.age())
	}
	e.step(2*time.Minute, one)
	if b := e.booked(); b.Mem != gib*3/2 {
		t.Fatalf("a books %s at %s, want the curve's 1.5 GiB", fmtBytes(b.Mem), e.age())
	}
	// Past 8 minutes no entry: today's rule, its use (1 GiB, no growth).
	e.step(4*time.Minute, one)
	if b := e.booked(); b.Mem != gib {
		t.Fatalf("a books %s at %s, past its curve, want today's rule (1 GiB)", fmtBytes(b.Mem), e.age())
	}
}

// The run's own recent use is the floor (review fix 1, SPEC §6.3 since
// 2026-11-26): a build of 4 GiB at 20 s keeps 4 GiB booked over the
// curve's 3 while it is within the last five minutes, then the curve's 2
// GiB books it.
func TestLendCurveNeverBelowTheRunsRecentUse(t *testing.T) {
	c := []int64{8 * gib, 8 * gib, 8 * gib, 8 * gib, 3 * gib, 2 * gib}
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(c))
	e.step(20*time.Second, proto.Resources{CPUs: 4, Mem: 4 * gib})
	e.step(130*time.Second, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a books %s at %s after a 4 GiB peak, want 4 GiB (its recent use over the curve's 3)", fmtBytes(b.Mem), e.age())
	}
	e.step(5*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s at %s, want the curve's 2 GiB once its peak left the window", fmtBytes(b.Mem), e.age())
	}
}

// A reading above the curve at the job's age shows a run unlike its family:
// from then on it is booked by its own recent use and growth, as without a
// curve, also when its use falls back below the curve.
func TestLendOffTheCurveBooksByItsOwnRecentUse(t *testing.T) {
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests))
	e.step(3*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 3*gib {
		t.Fatalf("a books %s, want 3 GiB", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 5 * gib}) // above the 3 GiB
	if b := e.booked(); b.Mem != 9*gib {
		t.Fatalf("a books %s after 5 GiB above its curve, want 9 GiB (5 used, 4 grown)", fmtBytes(b.Mem))
	}
	e.step(6*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != gib {
		t.Fatalf("a books %s, want the 1 GiB it uses: off its curve, its own use books it", fmtBytes(b.Mem))
	}
}

// The curve lends only where and when memory is lent: readings that stop
// give the ask back; a firm job's memory follows the curve too.
func TestLendCurveOnlyWhereMemoryIsLent(t *testing.T) {
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests))
	e.step(5*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s, want 2 GiB", fmtBytes(b.Mem))
	}
	e.clk.Advance(lendStale + time.Second)
	e.s.UpdateNode(e.node(e.clk.Now()))
	if b := e.booked(); b != askA {
		t.Fatalf("a books %+v without a fresh reading, want its ask", b)
	}
	e.step(0, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s with fresh readings again, want the curve at its age", fmtBytes(b.Mem))
	}

	f := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests), firmJob())
	f.step(5*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := f.booked(); b.Mem != 2*gib || b.CPUs != askA.CPUs {
		t.Fatalf("a firm job books %+v, want the curve's 2 GiB (no exception for firm jobs) and its CPU ask", b)
	}

	n := lendSetupUse(t, func(n *proto.NodeState) { n.Lends = []string{proto.LendCPUs} }, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests))
	n.step(5*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := n.booked(); b.Mem != askA.Mem {
		t.Fatalf("on a node that lends no memory a books %s, want its ask", fmtBytes(b.Mem))
	}
}

// The next job goes in as soon as the curve leaves room: "there" has 30
// GiB available, so the live memory bounds it (30 − 4 reserve − what a
// booked and does not use; a may be started again, so it is admitted by
// its booking). b (24 GiB) waits while a's curve books 20 GiB
// and fits once a is past the age its family's runs needed that at.
func TestLendCurveLetsTheNextJobIn(t *testing.T) {
	tight := func(n *proto.NodeState) { n.Metrics.MemAvailable = 30 * gib }
	e := lendSetupUse(t, tight, proto.Resources{CPUs: 1, Mem: gib}, curve([]int64{20 * gib, 20 * gib, 20 * gib, 20 * gib, 2 * gib}), rerunnable())
	tb := e.s.Submit(bJob(rerunnable()))
	pending(t, tb)
	e.step(2*time.Minute+10*time.Second, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s, want 2 GiB", fmtBytes(b.Mem))
	}
	if pl := placed(t, tb); pl.Node != "there" || !pl.Borrows {
		t.Fatalf("b: %+v, want there, on lent memory", pl)
	}
}

func (e *lendEnv) age() time.Duration {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	return e.clk.Now().Sub(e.s.jobs["a"].alloc.curveStart)
}

// The reviewer's late spike (REVIEW-AGE-CURVE T1): a whole-package run in a
// family whose window is mostly short runs. Its curve ends where fewer than
// 20 of the 24 runs lived (8 minutes; estimate's
// TestLateSpikeRunsAreNotBookedByTheShortRunsCurve), so from there on the
// run is booked as today, not at the short runs' 1.9 GiB, until and through
// its 6 GiB spike at 17 minutes.
func TestLendLateSpikeBookedAsTodayPastTheCurve(t *testing.T) {
	shortRuns := []int64{3840 << 20, 3840 << 20, 3840 << 20, 1920 << 20, 1920 << 20, 1920 << 20}
	quiet := proto.Resources{CPUs: 1, Mem: gib}
	onCurve := lendSetupUse(t, nil, quiet, curve(shortRuns))
	today := lendSetupUse(t, nil, quiet)
	for _, s := range []struct {
		to  time.Duration
		use proto.Resources
	}{
		{10 * time.Minute, quiet}, {16 * time.Minute, quiet}, {17 * time.Minute, proto.Resources{CPUs: 1, Mem: 6 * gib}},
	} {
		onCurve.step(s.to-onCurve.age(), s.use)
		today.step(s.to-today.age(), s.use)
		if c, w := onCurve.booked().Mem, today.booked().Mem; c < w {
			t.Fatalf("at %s using %s the curve books %s, today's rule %s", s.to, fmtBytes(s.use.Mem), fmtBytes(c), fmtBytes(w))
		}
	}
}
