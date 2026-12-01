package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Bookings follow use (SPEC §6.3): a node says what it lends, the most its
// jobs may ask for together, how it books a job's CPUs by use (cpu_lend),
// and what they book and use, in its own state and across the link, so
// every scheduler lends on it (or not) by the node's own setting and
// figures.
func TestLendsTravelInStatus(t *testing.T) {
	none, both := []string{}, []string{proto.LendCPUs, proto.LendMem}
	defaults := proto.CPULend{AfterSeconds: 45, WindowSeconds: 90}
	for _, tc := range []struct {
		name          string
		cfg           *[]string
		realUse       bool
		want          []string
		after, window time.Duration // accept.cpu_lend_after and cpu_lend_window (0: unset)
		wantCPULend   proto.CPULend
	}{{"default without real use", nil, false, []string{proto.LendCPUs}, 0, 0, defaults}, {"cpus and mem", &both, false, both, 0, 0, defaults}, {"nothing", &none, false, nil, 0, 0, defaults},
		// accept.real_use_booking (on in every loaded config unless turned
		// off) lends memory whatever accept.lend says of it.
		{"real use", nil, true, both, 0, 0, defaults}, {"real use, no CPUs", &none, true, []string{proto.LendMem}, 0, 0, defaults},
		{"the old CPU figures set", nil, true, both, 2 * time.Minute, 5 * time.Minute, proto.CPULendOld}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, "a", "b")
			a, b := c.nodes["a"], c.nodes["b"]
			b.cfg.Accept.Lend = tc.cfg
			b.cfg.Accept.RealUse = tc.realUse
			b.cfg.Accept.CPULendAfter, b.cfg.Accept.CPULendWindow = tc.after, tc.window
			b.start()
			a.start()
			var ns proto.NodeState
			waitFor(t, 10*time.Second, "b's lend list at a", func() bool {
				ns = viewOf(a, "b")
				return ns.Status == proto.NodeOnline && ns.AskLimit != nil
			})
			check := func(who string, n proto.NodeState) {
				t.Helper()
				if !sameLends(n.Lends, tc.want) || n.Booked == nil || n.InUse == nil || n.AskLimit == nil || !n.MemByUse {
					t.Fatalf("%s: lends %q booked %v in_use %v ask_limit %v mem_by_use %v, want %q, the figures and mem_by_use (R4)", who, n.Lends, n.Booked, n.InUse, n.AskLimit, n.MemByUse, tc.want)
				}
				capacity := n.Capacity
				if n.AskLimit.CPUs != 3*capacity.CPUs || n.AskLimit.Mem != int64(1.25*float64(capacity.Mem)) {
					t.Fatalf("%s: ask limit %+v for capacity %+v, want 3 × CPUs and 1.25 × memory", who, *n.AskLimit, capacity)
				}
				if n.CPULend == nil || *n.CPULend != tc.wantCPULend {
					t.Fatalf("%s: cpu_lend %+v, want %+v", who, n.CPULend, tc.wantCPULend)
				}
			}
			check("b at a", ns)
			check("b's own view", viewOf(b, "b"))
		})
	}
}

func sameLends(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A job's memory cap comes from its ask (the placement's alloc, which
// lending never changes) and the memory measured when it starts, never
// from a booking or the scheduler's free figure, which counts lent room
// (SPEC §6.3, §6.8). Two jobs placed into lent room are each capped by
// what the machine really has then, not by what lending made look free.
func TestCapFromAskAndMeasuredMemory(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	ask := proto.Resources{CPUs: 2, Mem: 10 << 30}
	for _, tc := range []struct {
		name     string
		explicit bool
		avail    int64
		want     int64
	}{
		// --mem 10G: twice the ask, at most what is available.
		{"--mem, little available", true, 12 << 30, 12 << 30},
		{"--mem, much available", true, 40 << 30, 20 << 30},
		// The default cap (no kran.slice here): twice the estimate, at
		// least 8 GiB, at most what is available, never below the ask.
		{"estimate, little available", false, 12 << 30, 12 << 30},
		{"estimate, less than the ask available", false, 6 << 30, 10 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.prober.mu.Lock()
			a.prober.m.MemAvailable = tc.avail
			a.prober.mu.Unlock()
			e := &jobEntry{d: d, id: "j"}
			if tc.explicit {
				e.job.Spec.Req.Mem = ask.Mem
			}
			env := d.localEnvelope(e, scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: ask})
			if env.MemMax != tc.want {
				t.Fatalf("cap %d GiB, want %d GiB (ask %d GiB, %d GiB measured available)",
					env.MemMax>>30, tc.want>>30, ask.Mem>>30, tc.avail>>30)
			}
		})
	}
}

// TestGuestLendingFactsReachTheTargetAndSurviveARestart (SPEC §6.3, review
// P2): a guest job's --firm and its Docker-socket choice reach the target's
// admission, are kept in the record of its started jobs, and are the
// target's again after its daemon restarted while the job ran, so a
// restored firm job keeps its CPU ask and kept place there. Its family's use curve by age does
// the same, and the run's own memory by age comes back to the origin.
func TestGuestLendingFactsReachTheTargetAndSurviveARestart(t *testing.T) {
	_, a, b := twoNodes(t)
	curve := []int64{3 << 30, 2 << 30, 1 << 30}
	a.est.mu.Lock()
	a.est.curve = curve
	a.est.mu.Unlock()
	b.exec.mu.Lock()
	b.exec.memByAge = []int64{1 << 30, 512 << 20}
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo x; sleep 3; echo y")
	spec.Req.Node, spec.Req.Firm, spec.Req.NoDocker = "b", true, true
	facts := func(j *tjob) bool {
		return j != nil && j.Firm && j.NoDocker && j.Node == "b" && j.asJob().Spec.Req.Firm &&
			reflect.DeepEqual(j.MemCurve, curve) && reflect.DeepEqual(j.asJob().Estimate.MemCurve, curve)
	}
	guest := func() *tjob {
		tg := b.daemon().target
		tg.mu.Lock()
		defer tg.mu.Unlock()
		for _, j := range tg.jobs {
			return j
		}
		return nil
	}
	var once sync.Once
	checked := make(chan string, 1)
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft != proto.FrameStdout {
				return nil
			}
			once.Do(func() {
				go func() {
					why := ""
					defer func() { checked <- why }()
					if j := guest(); !facts(j) {
						why = fmt.Sprintf("at admission: %+v", j)
						return
					}
					var recs map[string]tjobRecord
					waitFor(t, 5*time.Second, "the record of b's started jobs", func() bool {
						v, ok, _ := b.store.Get(context.Background(), targetJobsKey)
						recs = nil
						return ok && json.Unmarshal([]byte(v), &recs) == nil && len(recs) == 1
					})
					for _, r := range recs {
						if !r.Firm || !r.NoDocker || r.Node != "b" || !reflect.DeepEqual(r.MemCurve, curve) {
							why = fmt.Sprintf("record: %+v", r)
							return
						}
					}
					b.stop()
					b.start()
					if j := guest(); !facts(j) {
						why = fmt.Sprintf("after b's restart: %+v", j)
					}
				}()
			})
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if why := <-checked; why != "" {
		t.Fatal(why)
	}
	if res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("exit %+v", res.exit)
	}
	// The run's memory by age, from b's readings, is what a's estimator
	// learns the curve from.
	waitFor(t, 10*time.Second, "the run's memory by age at the origin", func() bool {
		a.est.mu.Lock()
		defer a.est.mu.Unlock()
		for _, j := range a.est.observed {
			if reflect.DeepEqual(j.Usage.MemByAge, []int64{1 << 30, 512 << 20}) {
				return true
			}
		}
		return false
	})
}

// A job the target's admission placed on lent memory starts there as a
// borrower (first in the kernel's kill order, SPEC §6.3); one it did not,
// as before. A local job's envelope says the same to the CLI.
func TestBorrowerReachesTheStart(t *testing.T) {
	for _, borrows := range []bool{true, false} {
		t.Run(fmt.Sprint("borrows=", borrows), func(t *testing.T) {
			_, a, b := twoNodes(t)
			b.sched.mu.Lock()
			b.sched.admitBorrowsAll = borrows
			b.sched.mu.Unlock()
			ws := workspaceDir(t, map[string]string{"f": "x"})
			ctx, cancel := testContext(30 * time.Second)
			defer cancel()
			res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo x"), cliOpts{})
			if err != nil || res.exit == nil || res.exit.Node != "b" {
				t.Fatalf("%v %+v", err, res)
			}
			b.exec.mu.Lock()
			got := b.exec.startBorrower
			b.exec.mu.Unlock()
			if got != borrows {
				t.Fatalf("started as a borrower: %v, want %v", got, borrows)
			}
		})
	}
	c := newCluster(t, "a")
	d := c.nodes["a"].start()
	for _, borrows := range []bool{true, false} {
		env := d.localEnvelope(&jobEntry{d: d, id: "j"}, scheduler.Placement{JobID: "j", Node: "a", Local: true,
			Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}, Borrows: borrows})
		if env.Borrower != borrows {
			t.Fatalf("local envelope: borrower %v, want %v", env.Borrower, borrows)
		}
		lender := d.localEnvelope(&jobEntry{d: d, id: "j"}, scheduler.Placement{JobID: "j", Node: "a", Local: true,
			Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}, LendsMem: borrows})
		if lender.LendsMem != borrows {
			t.Fatalf("local envelope: lends memory %v, want %v", lender.LendsMem, borrows)
		}
	}
}

// The job list says what a placed job is booked at now (SPEC §6.3), from
// the scheduler's placements: here half its alloc.
func TestJobsShowTheirBookingNow(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	a.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	seen := make(chan string, 1)
	_, err := runCLI(ctx, a.sock(), shSpec(ws, "echo x"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft != proto.FrameDecision {
				return nil
			}
			once.Do(func() {
				rec := httptest.NewRecorder()
				a.daemon().handleJobs(rec, httptest.NewRequest("GET", "/api/v1/jobs", nil))
				var jobs []proto.Job
				json.Unmarshal(rec.Body.Bytes(), &jobs)
				why := fmt.Sprintf("no running job with its booking: %s", rec.Body.String())
				for _, j := range jobs {
					if !j.State.Terminal() && j.Booked != nil && j.Alloc.Mem > 0 && j.Booked.Mem == j.Alloc.Mem/2 {
						why = ""
					}
				}
				// kran status reads State(): the same booking, not the
				// admission (2026-11-29: an e2e job's line said "booked 6
				// cpus, 14.0 GiB", its ask, while it was booked at 5.3 GiB).
				inState := false
				for _, j := range a.daemon().State().Jobs {
					if !j.State.Terminal() && j.Booked != nil && j.Alloc.Mem > 0 && j.Booked.Mem == j.Alloc.Mem/2 {
						inState = true
					}
				}
				if why == "" && !inState {
					why = fmt.Sprintf("State() (kran status) does not carry the booking: %+v", a.daemon().State().Jobs)
				}
				seen <- why
			})
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case why := <-seen:
		if why != "" {
			t.Fatal(why)
		}
	default:
		t.Fatal("the CLI saw no decision")
	}
}

// Where a machine lends memory, its native jobs that neither borrow nor
// lend get a kill-order score above a lender's (SPEC §6.3): the machine's
// lend setting reaches the local envelope and a target's start.
func TestNodeLendsMemReachesTheStart(t *testing.T) {
	both := []string{proto.LendCPUs, proto.LendMem}
	for _, lend := range []*[]string{nil, &both} {
		want := lend != nil
		_, a, b := twoNodes(t)
		b.stop()
		b.cfg.Accept.Lend = lend
		b.start()
		ws := workspaceDir(t, map[string]string{"f": "x"})
		ctx, cancel := testContext(30 * time.Second)
		res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo x"), cliOpts{})
		cancel()
		if err != nil || res.exit == nil || res.exit.Node != "b" {
			t.Fatalf("%v %+v", err, res)
		}
		b.exec.mu.Lock()
		got := b.exec.startNodeLendsMem
		b.exec.mu.Unlock()
		if got != want {
			t.Fatalf("lend %v: the target's start says node_lends_mem %v", lend, got)
		}
		d := b.daemon()
		env := d.localEnvelope(&jobEntry{d: d, id: "j"}, scheduler.Placement{JobID: "j", Node: "b", Local: true, Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}})
		if env.NodeLendsMem != want {
			t.Fatalf("lend %v: the local envelope says node_lends_mem %v", lend, env.NodeLendsMem)
		}
	}
}
