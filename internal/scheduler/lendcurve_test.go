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
// learned need), the build's 7 GiB inside it, and once the job is past the
// age its family's runs built at, the tests' entry; the old rule kept 1.5
// × the 7 GiB peak for the whole run.
func TestLendBooksByTheCurveAtTheJobsAge(t *testing.T) {
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests))
	if b := e.booked(); b.Mem != 8*gib {
		t.Fatalf("a books %s at its start, want the curve's first entry, 8 GiB", fmtBytes(b.Mem))
	}
	e.step(20*time.Second, proto.Resources{CPUs: 4, Mem: 7 * gib})
	if b := e.booked(); b.Mem != 8*gib {
		t.Fatalf("a books %s building with 7 GiB, want 8 GiB", fmtBytes(b.Mem))
	}
	e.step(90*time.Second, useA) // 4 GiB, still under 2 minutes
	if b := e.booked(); b.Mem != 8*gib {
		t.Fatalf("a books %s at %s, want 8 GiB", fmtBytes(b.Mem), e.age())
	}
	e.step(time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 3*gib {
		t.Fatalf("a books %s at %s using 1 GiB, want the curve's 3 GiB (its 7 GiB peak no longer holds it)", fmtBytes(b.Mem), e.age())
	}
	e.step(2*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s at %s, want 2 GiB", fmtBytes(b.Mem), e.age())
	}
	// Older than its curve's last bucket: the last entry stays.
	e.step(time.Hour, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("a books %s at %s, want the curve's last entry", fmtBytes(b.Mem), e.age())
	}
}

// A reading above the curve at the job's age shows a run unlike its family:
// from then on it is booked by its own peak, as without a curve, also when
// its use falls back below the curve.
func TestLendOffTheCurveBooksByTheRunsOwnPeak(t *testing.T) {
	e := lendSetupUse(t, nil, proto.Resources{CPUs: 1, Mem: gib}, curve(buildThenTests))
	e.step(3*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 3*gib {
		t.Fatalf("a books %s, want 3 GiB", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 5 * gib}) // above the 3 GiB
	if b := e.booked(); b.Mem != 7*gib+gib/2 {
		t.Fatalf("a books %s after 5 GiB above its curve, want 1.5 × 5 GiB", fmtBytes(b.Mem))
	}
	e.step(5*time.Minute, proto.Resources{CPUs: 1, Mem: gib})
	if b := e.booked(); b.Mem != 7*gib+gib/2 {
		t.Fatalf("a books %s, want its own peak's booking kept", fmtBytes(b.Mem))
	}
}

// The curve lends only where and when memory is lent: readings that stop
// give the ask back, and a firm job keeps its ask.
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
	if b := f.booked(); b.Mem != askA.Mem {
		t.Fatalf("a firm job books %s, want its ask", fmtBytes(b.Mem))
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
