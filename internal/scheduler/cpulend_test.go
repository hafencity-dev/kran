package scheduler

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job's CPU booking follows its use soon (SPEC §6.3): after the node's
// cpu_lend_after of fresh readings, min(ask, max(p × 1.5, p + 1)), p the most
// CPUs it used within the node's cpu_lend_window (by 30-s buckets: a bucket
// counts while it started at most window + 30 s ago). A node that does not
// say its figures (older) books by the old ones, 2 and 5 minutes, and so does
// every scheduler for its jobs there.
//
// a asks 12 CPUs, uses 6 for its first 28 s (a compile) and 0.5 after; at
// 334 s it uses 7 again. Times are seconds since its first reading.
func TestCPULendFollowsTheNodesFigures(t *testing.T) {
	type check struct {
		at   float64 // seconds since a's first reading
		want float64 // a's CPU booking then
	}
	figures := func(after, window float64) func(n *proto.NodeState) {
		return func(n *proto.NodeState) { n.CPULend = &proto.CPULend{AfterSeconds: after, WindowSeconds: window} }
	}
	// holdsFor2: the node also holds 2 CPUs and 1 GiB for class=ci.
	holdsFor2 := func(f func(n *proto.NodeState)) func(n *proto.NodeState) {
		return func(n *proto.NodeState) {
			f(n)
			n.AcceptRule = &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 2, Mem: gib, For: []string{"class=ci"}}}
		}
	}
	for _, tc := range []struct {
		name   string
		mut    func(n *proto.NodeState)
		opts   []jobOpt
		checks []check
	}{
		{"the default, 25 s and 60 s", figures(25, 60), nil, []check{
			{24, 12}, {26, 9}, {90, 9}, {92, 0.75}, {334, 10.5},
		}},
		{"explicit 45 s and 90 s", figures(45, 90), nil, []check{
			{44, 12},    // still its first measurement
			{46, 9},     // the compile's 6 × 1.5
			{118, 9},    // the compile's bucket (0-30 s) is within 90 s + 30 s
			{122, 0.75}, // then max(0.5*1.5, 0.5+0.25)
			{332, 0.75},
			{334, 10.5}, // grows back at the next reading: 7 × 1.5
		}},
		{"a node that does not say (older): 2 and 5 minutes", nil, nil, []check{
			{44, 12},
			{118, 12}, // its first measurement is 2 minutes
			{122, 9},
			{328, 9},    // the compile's bucket is within 5 minutes + 30 s
			{332, 0.75}, // then max(0.5*1.5, 0.5+0.25)
			{334, 10.5},
		}},
		{"the old figures said explicitly", figures(120, 300), nil, []check{
			{118, 12}, {122, 9}, {328, 9}, {332, 0.75}, {334, 10.5},
		}},
		{"a node's longer figures", figures(60, 600), nil, []check{
			{58, 12}, {62, 9}, {332, 9}, {334, 10.5},
		}},
		{"a firm job keeps its CPU ask", figures(45, 90), []jobOpt{firmJob()}, []check{
			{46, 12}, {122, 12}, {334, 12},
		}},
		// A job of the node's hold class keeps its CPU ask under the new
		// figures too; beside the same hold a job outside the class lends.
		{"a job of the hold class keeps its CPU ask", holdsFor2(figures(45, 90)), []jobOpt{classJob()}, []check{
			{44, 12}, {46, 12}, {122, 12}, {332, 12}, {334, 12},
		}},
		{"a job outside the class on the holding node lends", holdsFor2(figures(45, 90)), nil, []check{
			{44, 12}, {46, 9}, {122, 0.75}, {334, 10.5},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetupUse(t, tc.mut, proto.Resources{CPUs: 6, Mem: 4 * gib}, tc.opts...)
			start := e.clk.Now()
			use := func(rel float64) float64 {
				switch {
				case rel < 29:
					return 6
				case rel < 333:
					return 0.5
				}
				return 7
			}
			for _, c := range tc.checks {
				// Readings every 2 s up to c.at, each at its own use.
				for {
					rel := e.clk.Now().Sub(start).Seconds()
					e.s.UpdateJobUsage("a", proto.Resources{CPUs: use(rel), Mem: 4 * gib})
					e.s.UpdateNode(e.node(e.clk.Now()))
					if rel >= c.at {
						break
					}
					e.clk.Advance(time.Duration(min(2, c.at-rel) * float64(time.Second)))
				}
				if got := e.booked().CPUs; got != c.want {
					t.Fatalf("at %gs a books %g CPUs, want %g", c.at, got, c.want)
				}
			}
		})
	}
}

// cpuLendOf reads the node's figures as they came over the link: each held
// within the bounds the config enforces (10 s to 10 min; 30 s to 30 min),
// the old ones (2 and 5 minutes) for a node that says none and for a figure
// that is zero, negative or not a number, never "no warm-up"; a huge figure
// does not overflow into a negative duration.
func TestCPULendOf(t *testing.T) {
	for _, tc := range []struct {
		name          string
		say           *proto.CPULend
		after, window time.Duration
	}{
		{"older node", nil, 2 * time.Minute, 5 * time.Minute},
		{"the defaults", &proto.CPULend{AfterSeconds: 25, WindowSeconds: 60}, 25 * time.Second, 60 * time.Second},
		{"zero figures", &proto.CPULend{}, 2 * time.Minute, 5 * time.Minute},
		{"a window above the peaks kept", &proto.CPULend{AfterSeconds: 30, WindowSeconds: 7200}, 30 * time.Second, cpuPeakKeep},
		{"the bounds themselves", &proto.CPULend{AfterSeconds: 10, WindowSeconds: 1800}, 10 * time.Second, 30 * time.Minute},
		{"below the bounds", &proto.CPULend{AfterSeconds: 0.001, WindowSeconds: 5}, 10 * time.Second, 30 * time.Second},
		{"a huge figure", &proto.CPULend{AfterSeconds: 1e12, WindowSeconds: 1e300}, 10 * time.Minute, 30 * time.Minute},
		{"negative", &proto.CPULend{AfterSeconds: -45, WindowSeconds: -90}, 2 * time.Minute, 5 * time.Minute},
		{"zero after, a good window", &proto.CPULend{WindowSeconds: 90}, 2 * time.Minute, 90 * time.Second},
		{"not a number", &proto.CPULend{AfterSeconds: math.NaN(), WindowSeconds: math.Inf(1)}, 2 * time.Minute, 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			after, window := cpuLendOf(proto.NodeState{CPULend: tc.say})
			if after != tc.after || window != tc.window {
				t.Fatalf("%s, %s; want %s, %s", after, window, tc.after, tc.window)
			}
		})
	}
}

// The idle test (unmeasuredUse), a rule of memory, keeps reading 5 minutes
// of CPU peaks whatever the node's CPU figures: a job that worked 4 minutes
// ago is not idle, so it does not keep its memory ask for that.
func TestCPULendLeavesTheIdleTestAtFiveMinutes(t *testing.T) {
	e := lendSetupUse(t, func(n *proto.NodeState) { n.CPULend = &proto.CPULend{AfterSeconds: 45, WindowSeconds: 90} },
		proto.Resources{CPUs: 2, Mem: 4 * gib})
	e.step(28*time.Second, proto.Resources{CPUs: 2, Mem: 4 * gib})
	e.step(4*time.Minute, proto.Resources{CPUs: 0.1, Mem: 4 * gib})
	e.s.mu.Lock()
	a := e.s.jobs["a"].alloc
	idle := a.unmeasuredUse(e.clk.Now())
	e.s.mu.Unlock()
	if idle {
		t.Fatal("a used 2 CPUs within the last 5 minutes but reads idle")
	}
	if b := e.booked(); math.Abs(b.CPUs-0.35) > 1e-9 {
		t.Fatalf("a books %g CPUs, want 0.1 + 0.25 (its CPU booking follows the 90-s window)", b.CPUs)
	}
}

// A recorded mix replayed (2026-12-01, a node with 22 usable cores: five jobs
// that asked 21 of them and used 3.6): a walls job running for 51 minutes
// (asks 4, uses 1), then a queue of jobs of the four shapes seen there,
// pinned to the machine, each running well past the five minutes:
//
//	go test -run of two tests: asks 8, uses 2 for 30 s (its compile), then 0
//	go test of a package:      asks 8, uses 6 for 60 s, then 0.8
//	web job:                   asks 4, uses 3 for 40 s, then 1.8
//	web job:                   asks 4, uses 2 for 30 s, then 0.3
//
// Memory never bounds here (each job asks 4 GiB of a machine with 256 GiB)
// and its rules are not touched: every job placed at the start in both runs
// has the same memory booking at every reading under either rule.
//
// Counted: the jobs started within the first five minutes, under the old rule
// (2 and 5 minutes, asks at most 2 × the cores), the new figures with the old
// ask bound, and the new figures with the new bound (3 ×).
func TestCPULendSimulatedMix(t *testing.T) {
	type shape struct {
		ask        float64
		peak, rest float64
		peakFor    float64 // seconds
	}
	shapes := []shape{{8, 2, 0, 30}, {8, 6, 0.8, 60}, {4, 3, 1.8, 40}, {4, 2, 0.3, 30}}
	walls := shape{4, 1, 1, 0}
	node := func(cpuLend *proto.CPULend, asks float64) func(time.Time) proto.NodeState {
		return func(now time.Time) proto.NodeState {
			n := lender(now)
			n.Info.Name, n.Info.CPUs, n.Info.PerfCPUs, n.Info.MemTotal = "there", 24, 24, 256*gib
			n.Info.Runtimes[0].CPUs, n.Info.Runtimes[0].Mem = 24, 256*gib
			n.Reserve = proto.Resources{CPUs: 2, Mem: 8 * gib}
			n.Metrics.MemAvailable = 240 * gib
			n.AskLimit = &proto.Resources{CPUs: 22 * asks, Mem: 1 << 50}
			n.CPULend = cpuLend
			return n
		}
	}
	type run struct {
		started int
		mem     map[string][]int64 // per job placed at 0: its memory booking at each reading
		at0     []string
	}
	simulate := func(t *testing.T, st func(time.Time) proto.NodeState) run {
		t.Helper()
		clk := &fakeClock{t0}
		s := schedAt(t, clk, "here", smallOrigin(t0), st(t0))
		type live struct {
			sh    shape
			start time.Time
		}
		jobs := map[string]live{}
		// The walls job has run for 51 minutes: measured long since.
		placed(t, s.Submit(newJob("walls", "w", walls.ask, 4*gib, 3600, onNode("there"), learned(gib))))
		jobs["walls"] = live{walls, clk.Now().Add(-51 * time.Minute)}
		for range 90 { // 3 minutes of readings every 2 s
			clk.Advance(2 * time.Second)
			s.UpdateJobUsage("walls", proto.Resources{CPUs: 1, Mem: gib})
			s.UpdateNode(st(clk.Now()))
		}
		var tickets []Ticket
		for i := range 16 {
			sh := shapes[i%len(shapes)]
			id := fmt.Sprintf("j%02d", i)
			tickets = append(tickets, s.Submit(newJob(id, fmt.Sprintf("o%d", i%4), sh.ask, 4*gib, 1800, onNode("there"), learned(gib))))
		}
		r := run{mem: map[string][]int64{}}
		begin := clk.Now()
		seen := map[string]bool{}
		for {
			now := clk.Now()
			for i, tk := range tickets {
				id := fmt.Sprintf("j%02d", i)
				if seen[id] {
					continue
				}
				if _, ok := isPlaced(tk); ok {
					seen[id] = true
					jobs[id] = live{shapes[i%len(shapes)], now}
					if now.Equal(begin) {
						r.at0 = append(r.at0, id)
					}
				}
			}
			if now.Sub(begin) >= 5*time.Minute {
				break
			}
			clk.Advance(2 * time.Second)
			now = clk.Now()
			for id, j := range jobs {
				use := j.sh.rest
				if now.Sub(j.start).Seconds() < j.sh.peakFor {
					use = j.sh.peak
				}
				s.UpdateJobUsage(id, proto.Resources{CPUs: use, Mem: gib})
			}
			s.UpdateNode(st(now))
			s.UpdateNode(smallOrigin(now))
			s.Tick(now)
			s.mu.Lock()
			s.view("there", now)
			for _, id := range r.at0 {
				r.mem[id] = append(r.mem[id], s.jobs[id].alloc.book.Mem)
			}
			s.mu.Unlock()
		}
		r.started = len(seen)
		return r
	}
	newRule := &proto.CPULend{AfterSeconds: 45, WindowSeconds: 90}
	old := simulate(t, node(nil, 2))
	newOldBound := simulate(t, node(newRule, 2))
	newer := simulate(t, node(newRule, 3))
	t.Logf("jobs started in the first five minutes beside the walls job: old rule %d, new figures with cpu_asks 2: %d, new figures with cpu_asks 3: %d",
		old.started, newOldBound.started, newer.started)
	if newOldBound.started <= old.started {
		t.Fatalf("the new figures started %d jobs, the old rule %d: no gain", newOldBound.started, old.started)
	}
	if newer.started < newOldBound.started {
		t.Fatalf("a higher ask bound started fewer jobs: %d < %d", newer.started, newOldBound.started)
	}
	// Memory: the jobs placed at the start in every run are booked alike.
	if len(old.at0) == 0 || fmt.Sprint(old.at0) != fmt.Sprint(newer.at0) {
		t.Fatalf("the jobs placed at the start differ: %v, %v", old.at0, newer.at0)
	}
	for _, id := range old.at0 {
		if fmt.Sprint(old.mem[id]) != fmt.Sprint(newer.mem[id]) {
			t.Fatalf("%s's memory bookings differ between the rules:\nold %v\nnew %v", id, old.mem[id], newer.mem[id])
		}
	}
}

// Mixed versions (SPEC §6.3): an origin that books a node's jobs by the old
// figures (it does not read cpu_lend) books every job there at least as
// high as the node does by its defaults, at every reading: it sees less room
// than there is, never more, and the node admits by its own rule. Series of
// use with bursts and pauses, drawn from a fixed seed.
func TestCPULendOldFiguresNeverBookLess(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	newer := lender(t0)
	newer.CPULend = &proto.CPULend{AfterSeconds: 45, WindowSeconds: 90}
	older := lender(t0)
	older.CPULend = nil
	for run := range 200 {
		ask := float64(1 + rng.IntN(16))
		a := &allocation{res: proto.Resources{CPUs: ask, Mem: 4 * gib}}
		now := t0
		use := 0.0
		for i := range 300 { // 10 minutes of readings every 2 s
			if rng.IntN(15) == 0 { // a phase changes about every 30 s
				use = []float64{0, 0.1, ask / 4, ask, ask * 1.5}[rng.IntN(5)]
			}
			a.observe(proto.Resources{CPUs: use, Mem: gib}, now)
			nb, ob := a.bookingBelowUse(newer, now).CPUs, a.bookingBelowUse(older, now).CPUs
			if nb > ob {
				t.Fatalf("run %d, reading %d (ask %g, use %g): the node's figures book %g CPUs, the old ones %g", run, i, ask, use, nb, ob)
			}
			now = now.Add(2 * time.Second)
		}
	}
}
