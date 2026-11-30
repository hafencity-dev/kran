package execenv

import (
	"context"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Lending: a known, mostly idle job lends what lies above its use plus a
// margin, never below its ask; the others get it in proportion to their
// asks; the ceilings still sum to the pool.
func TestShareLend(t *testing.T) {
	// Case (ii) beside an idle foreign job: the busy job gets what the
	// idle one does not use above its ask.
	out, lenders := shareLend(map[string]lendIn{
		"busy": {ask: 4, base: 9, cur: 9, known: true, peak: 9, last: 9},
		"idle": {ask: 4, base: 9, cur: 9, known: true, peak: 0.5, last: 0.2},
	}, 18)
	if !lenders["idle"] || lenders["busy"] || out["idle"] != 4 || out["busy"] != 14 {
		t.Fatalf("%v %v: idle lends down to its ask 4, busy gets 14", out, lenders)
	}
	// An idle job with a big share keeps its use plus the margin.
	out, _ = shareLend(map[string]lendIn{
		"a": {ask: 2, base: 12, cur: 12, known: true, peak: 3, last: 3},
		"b": {ask: 1, base: 6, cur: 6, known: true, peak: 6, last: 6},
	}, 18)
	if out["a"] != 4 || out["b"] != 14 { // 3 + max(1, 0.75) = 4
		t.Fatalf("%v", out)
	}
	// Pressing on a lent ceiling: the whole share back at once.
	out, lenders = shareLend(map[string]lendIn{
		"busy": {ask: 4, base: 9, cur: 14, known: true, peak: 14, last: 14},
		"idle": {ask: 4, base: 9, cur: 4, known: true, peak: 0.5, last: 3.9},
	}, 18)
	if len(lenders) != 0 || out["idle"] != 9 || out["busy"] != 9 {
		t.Fatalf("%v %v: the lender pressing on its ceiling takes its share back", out, lenders)
	}
	// Its own ceiling not known (an update failed): it lends nothing.
	out, lenders = shareLend(map[string]lendIn{
		"busy": {ask: 4, base: 9, cur: 9, known: true, peak: 9, last: 9},
		"idle": {ask: 4, base: 9, cur: shareUnknown, known: true, peak: 0.5, last: 0.2},
	}, 18)
	if len(lenders) != 0 || out["busy"] != 9 {
		t.Fatalf("%v %v: a lender whose ceiling is unknown must not lend", out, lenders)
	}
	// A lender's ceiling at its ask is on docker's 1/100 grid, rounded up.
	out, _ = shareLend(map[string]lendIn{
		"busy": {ask: 4, base: 9, cur: 9, known: true, peak: 9, last: 9},
		"idle": {ask: 3.333, base: 9, cur: 9, known: true, peak: 0.2, last: 0.1},
	}, 18)
	if out["idle"] != 3.34 {
		t.Fatalf("%v: the lender's ceiling must round up to 3.34", out)
	}
	// Not known (young, or readings stale): no lending.
	out, lenders = shareLend(map[string]lendIn{
		"busy": {ask: 4, base: 9, cur: 9, known: true, peak: 9, last: 9},
		"new":  {ask: 4, base: 9, cur: 9},
	}, 18)
	if len(lenders) != 0 || out["new"] != 9 {
		t.Fatalf("%v %v", out, lenders)
	}
	// Everyone idle: nobody to lend to, every job keeps its base.
	out, lenders = shareLend(map[string]lendIn{
		"a": {ask: 4, base: 9, cur: 9, known: true, peak: 0.1, last: 0},
		"b": {ask: 4, base: 9, cur: 9, known: true, peak: 0.1, last: 0},
	}, 18)
	if len(lenders) != 0 || out["a"] != 9 || out["b"] != 9 {
		t.Fatalf("%v %v", out, lenders)
	}
	// The invariant over random mixes: never below the ask (where the base
	// is at least the ask), never above the pool, the sum within the pool.
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 20000; n++ {
		pool := float64(2 + rng.Intn(30))
		k := 1 + rng.Intn(6)
		asks := map[string]float64{}
		for i := 0; i < k; i++ {
			asks[string(rune('a'+i))] = []float64{0, 0.5, 1, 2, 4, 8, 16}[rng.Intn(7)]
		}
		base := shareCeilings(asks, pool)
		in := map[string]lendIn{}
		for id, a := range asks {
			p := rng.Float64() * base[id] * 1.2
			in[id] = lendIn{ask: a, base: base[id], cur: base[id], known: rng.Intn(4) > 0, peak: p, last: p * rng.Float64()}
		}
		out, _ := shareLend(in, pool)
		var sumB, sumO float64
		for id := range asks {
			sumB += base[id]
			sumO += out[id]
			floor := math.Min(math.Min(math.Max(asks[id], shareMinAsk), pool), base[id])
			if out[id] < floor-shareUnit || out[id] > pool+1e-9 {
				t.Fatalf("pool %v asks %v: %s gets %v (base %v, floor %v)", pool, asks, id, out[id], base[id], floor)
			}
		}
		if sumO > math.Max(sumB, pool)+1e-6 {
			t.Fatalf("pool %v asks %v: lent ceilings sum to %v (base %v)", pool, asks, sumO, sumB)
		}
	}
}

// Through the passes: readings from the jobs' live.json, a window of low
// use before lending, and the share back at the next pass once the lender
// presses on its lowered ceiling; lowered ceilings go first.
func TestShareLendThroughPasses(t *testing.T) {
	r := newShareRig("share")
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r.m.now = func() time.Time { return clock }
	r.m.tun.lendWindow = 5 * time.Second
	dirs := map[string]string{"busy": t.TempDir(), "idle": t.TempDir()}
	r.start("busy", 4, 18)
	r.start("idle", 4, 18)
	for id, d := range dirs {
		r.m.jobs[id].dir = d
		r.m.jobs[id].runningAt = clock // both run their commands from here
	}
	use := map[string]float64{"busy": 9, "idle": 0.3}
	step := func(n int) {
		for i := 0; i < n; i++ {
			clock = clock.Add(time.Second)
			for id, d := range dirs {
				writeJSONAtomic(filepath.Join(d, fileLive), liveSample{Time: clock, CPUs: use[id]})
			}
			r.m.shareSample(clock)
			r.m.shareRebalance(context.Background())
		}
	}
	step(3)
	if got := r.ceilings(); got["busy"] != 9 || got["idle"] != 9 {
		t.Fatalf("before a whole window: %v", got)
	}
	step(4)
	if got := r.ceilings(); got["busy"] != 14 || got["idle"] != 4 {
		t.Fatalf("after the window: %v, want busy 14, idle lending down to its ask 4", got)
	}
	r.mu.Lock()
	r.order = nil
	r.mu.Unlock()
	use["idle"] = 4 // it wants more: it presses on its ceiling of 4
	step(1)
	if got := r.ceilings(); got["busy"] != 9 || got["idle"] != 9 {
		t.Fatalf("one pass after the lender pressed: %v", got)
	}
	if len(r.order) < 2 || r.order[0] != "busy" {
		t.Fatalf("update order %v: the borrower comes down first", r.order)
	}
	// Having taken its share back, it needs a whole fresh window before it
	// lends again (its throttled readings would lend it again at once).
	step(3)
	if got := r.ceilings(); got["busy"] != 9 || got["idle"] != 9 {
		t.Fatalf("lent again within a window of taking its share back: %v", got)
	}
	// Lending off: nothing is lent.
	r2 := newShareRig("share")
	r2.m.opts.ShareNoLend = true
	if r2.m.lendOn() {
		t.Fatal("cpu_share_lend = false still lends")
	}
}

// Without lending, every change of the share is logged, also two in the
// same pass with the same number of jobs.
func TestShareLogsEveryChangeWithoutLending(t *testing.T) {
	r := newShareRig("share")
	r.m.opts.ShareNoLend = true
	var lines []string
	r.m.logf = func(f string, a ...any) { lines = append(lines, f) }
	r.start("a", 4, 18)
	r.start("b", 4, 18)
	n := len(lines)
	// b ends and c starts before the next pass: same number of jobs.
	r.m.jobsMu.Lock()
	close(r.m.jobs["b"].done)
	r.m.jobsMu.Unlock()
	r.m.shareJoin("c", 8, 18)
	r.m.jobsMu.Lock()
	r.m.jobs["c"] = &jobState{id: "c", done: make(chan struct{}), spec: superSpec{JobID: "c", CPUs: 8, CPUShare: true, CPUSharePool: 18}}
	r.m.jobsMu.Unlock()
	r.m.share.mu.Lock()
	delete(r.m.share.starting, "c")
	r.m.share.mu.Unlock()
	r.m.shareRebalance(context.Background())
	if len(lines) == n {
		t.Fatalf("a change with the same number of jobs was not logged (%d lines)", len(lines))
	}
}

// A job still in its sync or setup (its command not running yet) never
// lends: its readings miss its setup container, and it would lend just
// before its work begins; nor in its first window of running.
func TestShareNoLendBeforeAWindowOfRunning(t *testing.T) {
	r := newShareRig("share")
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	r.m.now = func() time.Time { return clock }
	r.m.tun.lendWindow = 5 * time.Second
	d := map[string]string{"busy": t.TempDir(), "setup": t.TempDir()}
	r.start("busy", 4, 18)
	r.start("setup", 4, 18)
	r.m.jobs["busy"].dir, r.m.jobs["busy"].runningAt = d["busy"], clock
	r.m.jobs["setup"].dir = d["setup"] // not running yet
	use := map[string]float64{"busy": 9, "setup": 0}
	for i := 0; i < 8; i++ {
		clock = clock.Add(time.Second)
		for id, dd := range d {
			writeJSONAtomic(filepath.Join(dd, fileLive), liveSample{Time: clock, CPUs: use[id]})
		}
		r.m.shareSample(clock)
		r.m.shareRebalance(context.Background())
	}
	if got := r.ceilings(); got["setup"] != 9 || got["busy"] != 9 {
		t.Fatalf("a job in its setup lent: %v", got)
	}
	r.m.jobs["setup"].runningAt = clock // its command starts now
	for i := 0; i < 3; i++ {
		clock = clock.Add(time.Second)
		for id, dd := range d {
			writeJSONAtomic(filepath.Join(dd, fileLive), liveSample{Time: clock, CPUs: use[id]})
		}
		r.m.shareSample(clock)
		r.m.shareRebalance(context.Background())
	}
	if got := r.ceilings(); got["setup"] != 9 {
		t.Fatalf("lent within its first window of running: %v", got)
	}
}

// readEvents sets runningAt when it first reads the running phase, and a
// replay (a daemon restart reads the file from its start) keeps it.
func TestRunningAtSetOnceFromEvents(t *testing.T) {
	dir := t.TempDir()
	js := &jobState{m: &manager{logf: func(string, ...any) {}}, id: "j", dir: dir, done: make(chan struct{})}
	writeEvents := func(lines string) {
		if err := os.WriteFile(filepath.Join(dir, fileEvents), []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeEvents(`{"ev":"phase","state":"setup"}` + "\n")
	js.readEvents()
	if !js.runningAt.IsZero() {
		t.Fatal("runningAt set before the running phase")
	}
	writeEvents(`{"ev":"phase","state":"setup"}` + "\n" + `{"ev":"phase","state":"running"}` + "\n")
	js.readEvents()
	first := js.runningAt
	if first.IsZero() {
		t.Fatal("runningAt not set by the running phase")
	}
	js.evOff = 0 // a replay
	js.readEvents()
	if !js.runningAt.Equal(first) {
		t.Fatal("a replay moved runningAt")
	}
}
