package estimate

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The use curve by age (SPEC §6.3, proto.Estimate.MemCurve): per age
// bucket, over the family's runs in the repository that lived into it, p90
// of the most each used from there to its end, × 1.25.

const mibB = int64(1) << 20

func goTestSpec(repo string, i int) proto.JobSpec {
	return proto.JobSpec{Argv: []string{"go", "test", "-count=1", fmt.Sprintf("./internal/c%d/", i)},
		Workspace: proto.Workspace{RepoID: repo}}
}

func observeCurve(e Estimator, spec proto.JobSpec, state proto.JobState, at time.Time, byAge ...int64) {
	j := finished(spec, e.Fingerprint(&spec), "devmac", state, 300, 300, 0, at)
	j.Usage.MemByAge = byAge
	for _, m := range byAge {
		j.Usage.PeakMem = max(j.Usage.PeakMem, m)
	}
	e.Observe(j)
}

// Ten runs that build (4 GiB in their second bucket) and then test (1 GiB,
// then 500 MiB), and two that ended in their first bucket: a new command
// of the family gets the curve, from the runs alive at each age.
func TestFamilyCurveFromRunsByAge(t *testing.T) {
	st := newTestStore(t)
	e := NewWithOptions(st, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 10; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, int64(i+1)*100*mibB, 4*gib, gib, 500*mibB, 500*mibB)
	}
	for i := 10; i < 12; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobFailed, at, 200*mibB)
	}
	// Canceled runs stop early: their curves teach nothing.
	for i := 12; i < 17; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobCanceled, at, 20*gib, 20*gib)
	}
	fresh := goTestSpec("app", 99)
	est := e.Estimate(&fresh, "", 20)
	want := []int64{5 * gib, 5 * gib, gib * 5 / 4, 625 * mibB, 625 * mibB}
	if !reflect.DeepEqual(est.MemCurve, want) {
		t.Fatalf("curve %v, want %v", est.MemCurve, want)
	}
	// It is kept with the family's runs: a new estimator reads it back.
	e2 := NewWithOptions(st, Options{Self: "gx10"})
	if got := e2.Estimate(&fresh, "", 20).MemCurve; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a reload: %v, want %v", got, want)
	}
	// Another repository has none.
	other := goTestSpec("elsewhere", 1)
	if c := e.Estimate(&other, "", 20).MemCurve; c != nil {
		t.Fatalf("another repository's curve %v", c)
	}
}

// Fewer than MemCurveMinRuns runs with a curve: none. An older target sends
// no curve: its runs teach peaks only.
func TestFamilyCurveNeedsTenRuns(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < MemCurveMinRuns-1; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, gib, gib)
	}
	for i := 50; i < 60; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at) // no curve
	}
	fresh := goTestSpec("app", 99)
	if c := e.Estimate(&fresh, "", 20).MemCurve; c != nil {
		t.Fatalf("curve %v from %d runs with one", c, MemCurveMinRuns-1)
	}
	at = at.Add(time.Minute)
	observeCurve(e, goTestSpec("app", 98), proto.JobSucceeded, at, gib, gib)
	if c := e.Estimate(&fresh, "", 20).MemCurve; len(c) != 2 {
		t.Fatalf("curve %v from %d runs, want two entries", c, MemCurveMinRuns)
	}
}

// A command whose own runs needed more than its family's start starts from
// its own need (the curve scaled up to it); one that needed less keeps the
// family's curve.
func TestFamilyCurveScaledToTheCommandsOwnNeed(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 10; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, 4*gib, gib)
	}
	heavy := goTestSpec("app", 3)
	for k := 0; k < 2; k++ {
		at = at.Add(time.Minute)
		observeCurve(e, heavy, proto.JobSucceeded, at, 8*gib, 2*gib)
	}
	// Own peaks 4, 8, 8 GiB: its own need 8 × 1.25 = 10 GiB; the family's
	// start, from 12 runs (p90: 8 GiB) × 1.25 = 10 GiB too, so the family's
	// curve already holds it.
	if c := e.Estimate(&heavy, "", 20).MemCurve; len(c) != 2 || c[0] != 10*gib {
		t.Fatalf("heavy command's curve %v", c)
	}
	at = at.Add(time.Minute)
	observeCurve(e, heavy, proto.JobSucceeded, at, 16*gib, 2*gib)
	// Own peaks 4, 8, 8, 16: 16 × 1.25 = 20 GiB, twice the family's start.
	c := e.Estimate(&heavy, "", 20).MemCurve
	fam := e.Estimate(&proto.JobSpec{Argv: []string{"go", "test", "./internal/new/"}, Workspace: proto.Workspace{RepoID: "app"}}, "", 20).MemCurve
	if len(c) != 2 || len(fam) != 2 || c[0] != 20*gib || c[1] != fam[1]*2 {
		t.Fatalf("heavy command's curve %v, family's %v: want the family's scaled to 20 GiB", c, fam)
	}
}

// A wrapper without runs of its own falls back to the repository's other
// wrappers for its first estimate, but they are no word about its use
// (SPEC §6.6): no curve.
func TestNoCurveFromTheRepositorysOtherWrappers(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 12; i++ {
		at = at.Add(time.Minute)
		spec := proto.JobSpec{Shell: fmt.Sprintf("bash scripts/s%d.sh", i), Workspace: proto.Workspace{RepoID: "app"}}
		observeCurve(e, spec, proto.JobSucceeded, at, gib, gib)
	}
	newOne := proto.JobSpec{Shell: "bash scripts/never.sh", Workspace: proto.Workspace{RepoID: "app"}}
	if c := e.Estimate(&newOne, "", 20).MemCurve; c != nil {
		t.Fatalf("a new wrapper got the other wrappers' curve %v", c)
	}
}
