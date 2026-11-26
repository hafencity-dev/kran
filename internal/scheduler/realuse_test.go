package scheduler

import (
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

// A job whose readings show it doing nothing after its warm-up is not
// measured by them (2026-11-26, mariuspc: a job read 0 CPUs and 40 MiB for
// 30 minutes while the container it had started did its work): it keeps
// its memory ask (its CPUs are lent as ever, at least one CPU over what it
// shows), and no job needing that memory borrows it; a job that shows a
// little CPU is booked by its use, and one idle reading among busy ones
// changes nothing.
func TestLendIdleReadingIsNotAMeasurement(t *testing.T) {
	idle := proto.Resources{CPUs: 0.09, Mem: 40 << 20} // its peaks; mostly 0.004
	e := lendSetupUse(t, nil, idle)
	e.step(10*time.Minute, idle)
	if b := e.booked(); b.Mem != askA.Mem || b.CPUs != 1.09 {
		t.Fatalf("a job reading 0.09 CPUs at most for 10 minutes books %+v, want its memory ask and 1.09 CPUs", b)
	}
	pending(t, e.s.Submit(bJob(rerunnable())))

	busy := proto.Resources{CPUs: 0.3, Mem: 4 * gib}
	f := lendSetupUse(t, nil, busy)
	f.step(lendWarmup, busy)
	f.step(2*time.Second, proto.Resources{CPUs: 0, Mem: 4 * gib})
	if b := f.booked(); b.Mem != 4*gib || b.CPUs >= askA.CPUs {
		t.Fatalf("a busy job with one idle reading books %+v, want its use", b)
	}
}
