package estimate

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The use curve by age (SPEC §6.3, proto.Estimate.MemCurve): per age
// bucket, over the curve family's last 24 runs that lived into it, p90 of
// the most each used from there to its end, × 1.25; it ends where fewer
// than 20 runs lived.

const mibB = int64(1) << 20

func goTestSpec(repo string, i int, flags ...string) proto.JobSpec {
	argv := append([]string{"go", "test", fmt.Sprintf("./internal/c%d/", i), fmt.Sprintf("-count=%d", 1+i%3)}, flags...)
	return proto.JobSpec{Argv: argv, Workspace: proto.Workspace{RepoID: repo}, Req: proto.Requirements{CPUs: 2}}
}

// observeCurve records a finished run of spec with the memory by age given,
// allocated the CPUs its estimate gave it (as a placement does).
func observeCurve(e Estimator, spec proto.JobSpec, state proto.JobState, at time.Time, byAge ...int64) {
	fp := e.Fingerprint(&spec)
	j := finished(spec, fp, "devmac", state, 300, 300, 0, at)
	j.Usage.MemByAge = byAge
	j.Alloc.CPUs = e.Estimate(&spec, fp, 20).CPUs
	for _, m := range byAge {
		j.Usage.PeakMem = max(j.Usage.PeakMem, m)
	}
	e.Observe(j)
}

// Twenty runs that build (4 GiB in their second bucket) and then test (1
// GiB, then 500 MiB), and four that ended in their first bucket: a new
// command of the family gets the curve from the runs alive at each age.
// Canceled runs teach nothing; the curve is kept across a reload.
func TestFamilyCurveFromRunsByAge(t *testing.T) {
	st := newTestStore(t)
	e := NewWithOptions(st, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 20; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, int64(i+1)*100*mibB, 4*gib, gib, 500*mibB, 500*mibB)
	}
	for i := 20; i < 24; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobFailed, at, 200*mibB)
	}
	for i := 30; i < 35; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobCanceled, at, 20*gib, 20*gib)
	}
	fresh := goTestSpec("app", 99)
	est := e.Estimate(&fresh, "", 20)
	want := []int64{5 * gib, 5 * gib, gib * 5 / 4, 625 * mibB, 625 * mibB}
	if !reflect.DeepEqual(est.MemCurve, want) {
		t.Fatalf("curve %v, want %v (estimate %+v)", est.MemCurve, want, est)
	}
	e2 := NewWithOptions(st, Options{Self: "gx10"})
	if got := e2.Estimate(&fresh, "", 20).MemCurve; !reflect.DeepEqual(got, want) {
		t.Fatalf("after a reload: %v, want %v", got, want)
	}
	other := goTestSpec("elsewhere", 1)
	if c := e.Estimate(&other, "", 20).MemCurve; c != nil {
		t.Fatalf("another repository's curve %v", c)
	}
}

// Fewer than MemCurveMinRuns runs with a curve: none. Runs from an older
// target (no curve) do not count.
func TestFamilyCurveNeedsMinRuns(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < MemCurveMinRuns-1; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, gib, gib)
	}
	for i := 50; i < 60; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at)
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

// The reviewer's case (REVIEW-AGE-CURVE T1): a family whose window holds
// short runs (3 GiB build, 1.5 GiB tests, done in the 4–8 minute bucket)
// and k whole-package runs (1 GiB until 16 minutes, then a 6 GiB spike).
// Whatever k, the curve ends where fewer than 20 of the 24 runs lived: from
// 8 minutes on no entry, so a whole-package run is booked by today's rule
// there, not at the short runs' 1.9 GiB carried forward.
func TestLateSpikeRunsAreNotBookedByTheShortRunsCurve(t *testing.T) {
	short := []int32{3072, 3072, 3072, 1536, 1536, 1536}
	long := []int32{1024, 1024, 1024, 1024, 1024, 1024, 1024, 6144}
	for k := 0; k <= 4; k++ {
		var runs [][]int32
		for i := 0; i < curveWindow-k; i++ {
			runs = append(runs, short)
		}
		for i := 0; i < k; i++ {
			runs = append(runs, long)
		}
		c := curveOf(runs)
		if len(c) != 6 {
			t.Fatalf("%d long runs of 24: curve %v, want 6 entries (to 8 minutes)", k, c)
		}
		for _, age := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
			if v, ok := proto.MemCurveAt(c, age); ok {
				t.Fatalf("%d long runs of 24: the curve books %d MiB at %s, an age 20 runs did not reach", k, v>>20, age)
			}
		}
	}
}

// A command line's flags name what kind of work it does: "a whole
// package" and "tests by name" are two curve families, the values of the
// flags are not; a run's CPU class is part of the family too (a 2-CPU
// curve says nothing about a 4-CPU run).
func TestCurveFamiliesByArgumentShapeAndCPUs(t *testing.T) {
	wrap := func(pkg, extra string) proto.JobSpec {
		return proto.JobSpec{Shell: "cd sub && ./bin/tool testdb run -- go test " + pkg + " -count=1 -timeout 20m" + extra,
			Workspace: proto.Workspace{RepoID: "app"}, Req: proto.Requirements{CPUs: 2}}
	}
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 20; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, wrap(fmt.Sprintf("./internal/p%d/", i), " -run 'TestA|TestB'"), proto.JobSucceeded, at, gib, gib)
	}
	byName := wrap("./internal/q/", " -run TestC")
	whole := wrap("./internal/q/", "")
	if c := e.Estimate(&byName, "", 20).MemCurve; len(c) != 2 {
		t.Fatalf("tests by name: curve %v, want the family's", c)
	}
	if c := e.Estimate(&whole, "", 20).MemCurve; c != nil {
		t.Fatalf("a whole package got the curve of tests by name: %v", c)
	}
	if a, b := argShape([]string{"go", "test", "./a/", "-count=1", "-timeout", "5m"}), argShape([]string{"go", "test", "./b/", "-timeout=20m", "-count=3"}); a != b {
		t.Fatalf("one shape with other values: %q vs %q", a, b)
	}
	if curveIDOf(&byName, 2) == curveIDOf(&byName, 4) || curveIDOf(&byName, 1) != curveIDOf(&byName, 2) || curveIDOf(&byName, 4) == curveIDOf(&byName, 8) {
		t.Fatal("CPU classes: up to 2 one, 4 and 8 others")
	}
}

// A run ended for lent memory makes its curve family careful: for 24 hours
// its runs get no curve (they are booked by their own peak), also after a
// restart of the origin; then the curve is back.
func TestLendingEndMakesTheFamilyCareful(t *testing.T) {
	st := newTestStore(t)
	now := t0
	clock := func() time.Time { return now }
	e := NewWithOptions(st, Options{Self: "gx10", Now: clock})
	at := t0
	for i := 0; i < 20; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, gib, gib)
	}
	next := goTestSpec("app", 77)
	if c := e.Estimate(&next, "", 20).MemCurve; len(c) == 0 {
		t.Fatal("no curve before the end")
	}
	ended := finished(goTestSpec("app", 5), "", "macbook", proto.JobRunning, 0, 0, 0, at)
	ended.Alloc.CPUs = e.Estimate(&ended.Spec, "", 20).CPUs
	e.MemoryEvicted(ended)
	if c := e.Estimate(&next, "", 20).MemCurve; c != nil {
		t.Fatalf("curve %v right after a lending end", c)
	}
	now = now.Add(23 * time.Hour)
	if c := NewWithOptions(st, Options{Self: "gx10", Now: clock}).Estimate(&next, "", 20).MemCurve; c != nil {
		t.Fatalf("curve %v 23 h after a lending end, after a restart", c)
	}
	// Runs finished meanwhile are learned; the curve stays off.
	at = at.Add(time.Minute)
	observeCurve(e, goTestSpec("app", 40), proto.JobSucceeded, at, gib, gib)
	if c := e.Estimate(&next, "", 20).MemCurve; c != nil {
		t.Fatalf("curve %v while careful", c)
	}
	now = now.Add(2 * time.Hour)
	if c := e.Estimate(&next, "", 20).MemCurve; len(c) == 0 {
		t.Fatal("no curve 25 h after the end")
	}
	// Another family is not touched.
	other := goTestSpec("app", 3, "-race")
	if id := curveIDOf(&other, 2); id == curveIDOf(&next, 2) {
		t.Fatal("-race is the same curve family")
	}
}

// A command whose own runs needed more than its family's start starts from
// its own need (the curve scaled up to it).
func TestFamilyCurveScaledToTheCommandsOwnNeed(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 20; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i), proto.JobSucceeded, at, 4*gib, gib)
	}
	heavy := goTestSpec("app", 3)
	for k := 0; k < 3; k++ {
		at = at.Add(time.Minute)
		observeCurve(e, heavy, proto.JobSucceeded, at, 16*gib, 2*gib)
	}
	// Own peaks 4, 16, 16, 16: 16 × 1.25 = 20 GiB. The family's window
	// (the last 24 runs: 17 at 4 GiB, 3 at 16) has p90 16 GiB × 1.25 = 20
	// GiB at its start too: no scaling needed.
	c := e.Estimate(&heavy, "", 20).MemCurve
	if len(c) != 2 || c[0] != 20*gib {
		t.Fatalf("heavy command's curve %v", c)
	}
	// A family that knows the command less: a new estimator with 20 light
	// runs and the heavy command's own runs counted twice as heavy.
	e = NewWithOptions(nil, Options{Self: "gx10"})
	for i := 0; i < 20; i++ {
		at = at.Add(time.Minute)
		observeCurve(e, goTestSpec("app", i+100), proto.JobSucceeded, at, 4*gib, gib)
	}
	for k := 0; k < 3; k++ {
		at = at.Add(time.Minute)
		j := finished(heavy, e.Fingerprint(&heavy), "devmac", proto.JobSucceeded, 300, 300, 16*gib, at)
		j.Alloc.CPUs = e.Estimate(&heavy, "", 20).CPUs // no curve: from an older target
		e.Observe(j)
	}
	c = e.Estimate(&heavy, "", 20).MemCurve
	fam := e.Estimate(&proto.JobSpec{Argv: []string{"go", "test", "./internal/new/", "-count=1"}, Workspace: proto.Workspace{RepoID: "app"},
		Req: proto.Requirements{CPUs: 2}}, "", 20).MemCurve
	if len(c) != 2 || len(fam) != 2 || c[0] != 20*gib || c[1] != fam[1]*4 {
		t.Fatalf("heavy command's curve %v, family's %v: want the family's scaled to 20 GiB", c, fam)
	}
}

// A wrapper without runs of its own falls back to the repository's other
// wrappers for its first estimate, but they are no word about its use
// (SPEC §6.6): no curve.
func TestNoCurveFromTheRepositorysOtherWrappers(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	at := t0
	for i := 0; i < 24; i++ {
		at = at.Add(time.Minute)
		spec := proto.JobSpec{Shell: fmt.Sprintf("bash scripts/s%d.sh", i), Workspace: proto.Workspace{RepoID: "app"}}
		observeCurve(e, spec, proto.JobSucceeded, at, gib, gib)
	}
	newOne := proto.JobSpec{Shell: "bash scripts/never.sh", Workspace: proto.Workspace{RepoID: "app"}}
	if c := e.Estimate(&newOne, "", 20).MemCurve; c != nil {
		t.Fatalf("a new wrapper got the other wrappers' curve %v", c)
	}
}
