package scheduler

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestFitPathsTable (SPEC §6.3, review B5) holds every path that decides
// whether a job fits a node against every dimension of that decision, in
// one table: bookings against asks, who may borrow, the hold, the reserve,
// workspace slots and --firm. Each path is a probe: does job b fit on "there" now, decided
// the way that path decides it? Each dimension is a scenario with the
// answer every path must give. A cell that does not apply says why.
//
// The census below fails when a function outside this table starts calling
// one of the fit primitives: a new fit path needs a row.

// fitScenario is one dimension's case. The node "there" is lender() (14
// CPUs and 60 GiB after its reserve, lends CPUs and memory, ask limit 28
// CPUs and 75 GiB) as mut leaves it; job a (12 CPUs, 48 GiB, learned need
// 5 GiB) runs there with aOpts, has used 1 CPU and 4 GiB for its warm-up and
// books 2 CPUs and 6 GiB where it lends. Job b (8 CPUs, 24 GiB, bOpts) is
// the one asked about.
type fitScenario struct {
	dim, name string
	mut       func(n *proto.NodeState)
	aOpts     []jobOpt
	bOpts     []jobOpt
	want      bool
	// after runs once a is placed and warmed up (self: there is the
	// scheduler's own node).
	after func(t *testing.T, e *fitEnv)
}

var fitScenarios = []fitScenario{
	// b runs on lent memory here (72 GiB asked on 60): only as a job that
	// may be started again (R4). The scenarios that test another bound let
	// it be started again, so that bound is what decides.
	{dim: "booking", name: "lent room counts as free", bOpts: []jobOpt{rerunnable()}, want: true},
	{dim: "booking", name: "the asks stay within the ask limit", bOpts: []jobOpt{rerunnable()},
		mut: func(n *proto.NodeState) { n.AskLimit = &proto.Resources{CPUs: 28, Mem: 60 * gib} }},
	{dim: "borrow", name: "only a job that may be started again runs on lent memory"},
	{dim: "borrow", name: "a firm job never borrows", bOpts: []jobOpt{rerunnable(), firmJob()}},
	{dim: "borrow", name: "the hold class never borrows",
		mut: func(n *proto.NodeState) { *n = holdOn(*n, 1, 8*gib); n.Metrics.MemAvailable = 62 * gib }, bOpts: []jobOpt{classJob(), rerunnable()}},
	// A ci job of 6 GiB fits beside a's 48 GiB ask on 60 and in the live
	// memory with a at its ask (56 - 4 - 44 = 8 GiB): the held room is its
	// class's, and it needs no lent memory.
	{dim: "hold", name: "a job of the class may use the held room",
		mut:   func(n *proto.NodeState) { *n = holdOn(*n, 1, 8*gib); n.Metrics.MemAvailable = 62 * gib },
		bOpts: []jobOpt{classJob(), func(j *proto.Job) { j.Estimate.Mem = 6 * gib }}, want: true},
	// Review A, B1: a job that may not be started again does not fit live
	// memory that only a's lending frees (8 GiB with a at its ask).
	{dim: "borrow", name: "lent live memory is lent room too",
		bOpts: []jobOpt{func(j *proto.Job) { j.Estimate.Mem = 12 * gib }}},
	{dim: "hold", name: "lent room never counts into the held room", bOpts: []jobOpt{rerunnable()},
		mut: func(n *proto.NodeState) { *n = holdOn(*n, 1, 8*gib); n.Metrics.MemAvailable = 62 * gib }},
	// A CPU hold (review round 2 L2b): 4 of 14 CPUs held. b (1 CPU) fits by
	// bookings (1 ≤ (12 − 4) × 1.25), but not by asks: a asked 12, and
	// 12 + 1 > (14 − 4) × 1.25. Overcommitting the held CPUs too would let
	// it in (12 + 1 + 4 ≤ 14 × 1.25).
	{dim: "hold", name: "the held CPUs count exactly by asks",
		mut:   func(n *proto.NodeState) { *n = holdOn(*n, 4, 0) },
		bOpts: []jobOpt{func(j *proto.Job) { j.Estimate.CPUs, j.Estimate.Mem = 1, gib }}},
	{dim: "reserve", name: "the live bound keeps the reserve", bOpts: []jobOpt{rerunnable()},
		// 27 GiB available: 27 − 4 (reserve) − 0 (a books the 4 GiB it
		// uses) = 23 GiB live, b needs 24.
		// (after a was placed: a may not be started again, so it needs its
		// 48 GiB ask in the live memory when it starts, review A delta D2).
		mut: func(n *proto.NodeState) {
			if n.Metrics.Time.After(t0) {
				n.Metrics.MemAvailable = 27 * gib
			}
		}},
	{dim: "slots", name: "no free workspace slot", bOpts: []jobOpt{rerunnable()},
		mut: func(n *proto.NodeState) {
			for i := range n.Info.Runtimes {
				n.Info.Runtimes[i].SlotLoc = proto.SlotLocHost
			}
			n.Slots = &proto.SlotState{PerRepo: 4, Repos: []proto.RepoSlots{{Repo: "repo-y", Loc: proto.SlotLocHost, Slots: 4, Busy: 4, Max: 4}}}
		}},
	// A firm job's memory is booked by its real use like every job's (the
	// owner's decision of 2026-11-26): b (1 CPU, 24 GiB, may be started
	// again) borrows the 44 GiB it does not use. Its CPUs stay booked at
	// its ask: b of 8 CPUs, 4 GiB (beside the asks, needing no lent memory)
	// does not fit the 2 CPUs left.
	{dim: "firm", name: "a firm job's memory is booked by use", aOpts: []jobOpt{firmJob()},
		bOpts: []jobOpt{rerunnable(), func(j *proto.Job) { j.Estimate.CPUs = 1 }}, want: true},
	{dim: "firm-cpus", name: "a firm job keeps its CPU ask", aOpts: []jobOpt{firmJob()},
		bOpts: []jobOpt{rerunnable(), func(j *proto.Job) { j.Estimate.Mem = 4 * gib }}},
	// Held room lent (SPEC §6.12): 8 of the 14 CPUs held, lent while the
	// class is away. b (6 CPUs, 4 GiB) does not fit beside the hold ((12 −
	// 8) × 1.25 = 5) but fits inside the held room on loan (a loan never
	// takes more than it: 6 ≤ 8); its memory needs no lent memory (48 + 4
	// ≤ 60 by asks, 4 ≤ 8 live with a at its ask).
	{dim: "hold", name: "a job that may be started again borrows the held room while the class is away",
		// The hold is set once a runs (a, outside the class, would not fit
		// beside it).
		mut: func(n *proto.NodeState) {
			if !n.Metrics.Time.After(t0) {
				return
			}
			*n = holdOn(*n, 8, 0)
			n.AcceptRule.Hold.Lend = &proto.HoldLend{MaxRun: 3600}
			n.HoldLoans, n.KnowsHoldLoans = &proto.HoldLoans{Open: true}, true
		},
		bOpts: []jobOpt{rerunnable(), func(j *proto.Job) { j.Estimate.CPUs, j.Estimate.Mem = 6, 4*gib; j.Spec.Req.HoldLoan = true }}, want: true},
	// Review R1 (live 2026-11-20 17:01Z): a loan x (6 of the 8 held CPUs)
	// holds the only workspace slot of b's repository there; b, of the
	// class, sees it as free, and the node's admission ends x for it.
	{dim: "hold", name: "a job of the class gets the workspace slot a loan holds",
		mut: func(n *proto.NodeState) {
			if !n.Metrics.Time.After(t0) {
				return
			}
			*n = holdOn(*n, 8, 0)
			n.AcceptRule.Hold.Lend = &proto.HoldLend{MaxRun: 3600}
			n.HoldLoans, n.KnowsHoldLoans = &proto.HoldLoans{Open: true}, true
			for i := range n.Info.Runtimes {
				n.Info.Runtimes[i].SlotLoc = proto.SlotLocHost
			}
			// The node's own scheduler counts x by its admission; a peer's
			// report says the slot is busy.
			busy := 1
			if n.Self {
				busy = 0
			}
			n.Slots = &proto.SlotState{PerRepo: 1, Repos: []proto.RepoSlots{{Repo: "repo-y", Loc: proto.SlotLocHost, Slots: 1, Busy: busy, Max: 1}}}
			if !n.Self {
				x := proto.Resources{CPUs: 6, Mem: gib}
				n.HoldLoans.Jobs = []proto.HoldLoan{{Job: "x", Booked: x, Asked: x, Repo: "repo-y", Runtime: proto.RuntimeNative}}
			}
		},
		after: func(t *testing.T, e *fitEnv) {
			if !e.self {
				return
			}
			x := newJob("x", "y", 6, gib, 600, rerunnable(), withReq(func(r *proto.Requirements) { r.HoldLoan = true }))
			if pl, err := e.s.Admit(x, proto.RuntimeNative); err != nil || !pl.HoldLoan {
				t.Fatalf("the loan x: %+v %v", pl, err)
			}
		},
		bOpts: []jobOpt{classJob(), func(j *proto.Job) { j.Estimate.CPUs, j.Estimate.Mem = 1, gib }}, want: true},
	{dim: "hold", name: "a hold that does not lend keeps its room",
		mut: func(n *proto.NodeState) {
			if n.Metrics.Time.After(t0) {
				*n = holdOn(*n, 8, 0)
			}
		},
		bOpts: []jobOpt{rerunnable(), func(j *proto.Job) { j.Estimate.CPUs, j.Estimate.Mem = 6, 4*gib; j.Spec.Req.HoldLoan = true }}},
}

// fitEnv is a scheduler with a placed on there and warmed up.
type fitEnv struct {
	t    *testing.T
	s    *sched
	clk  *fakeClock
	self bool // there is the scheduler's own node
}

// fitSetup builds the scenario. self: there is this scheduler's node and a
// was admitted by it; restored: a was restored after a restart instead of
// placed; unreported: there's report does not list a yet (the view adds
// this scheduler's own placements to it).
func fitSetup(t *testing.T, sc fitScenario, self, restored, unreported bool) *fitEnv {
	t.Helper()
	clk := &fakeClock{t0}
	node := func(now time.Time) proto.NodeState {
		n := lender(now)
		if self {
			n.Self, n.Link = true, proto.LinkInfo{}
		}
		if unreported {
			n.AllocatedJobs = []string{}
		}
		if sc.mut != nil {
			sc.mut(&n)
		}
		return n
	}
	var s *sched
	if self {
		s = schedAt(t, clk, "there", node(t0))
	} else {
		s = schedAt(t, clk, "here", smallOrigin(t0), node(t0))
	}
	a := newJob("a", "x", askA.CPUs, askA.Mem, 3600, append([]jobOpt{onNode("there"), learned(5 * gib)}, sc.aOpts...)...)
	switch {
	case restored:
		s.Restore(a, Placement{JobID: "a", Node: "there", Runtime: proto.RuntimeNative, Alloc: askA})
	case self:
		if _, err := s.Admit(a, proto.RuntimeNative); err != nil {
			t.Fatal(err)
		}
	default:
		placed(t, s.Submit(a))
	}
	for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", useA)
		s.UpdateNode(node(clk.Now()))
		if !self {
			s.UpdateNode(smallOrigin(clk.Now()))
		}
	}
	e := &fitEnv{t: t, s: s, clk: clk, self: self}
	if sc.after != nil {
		sc.after(t, e)
	}
	return e
}

func (e *fitEnv) job(sc fitScenario) *proto.Job {
	return newJob("b", "y", 8, 24*gib, 600, append([]jobOpt{onNode("there")}, sc.bOpts...)...)
}

// cand is b as a candidate for there, as dispatch builds it. Call with
// e.s.mu held.
func (e *fitEnv) cand(sc fitScenario) (*sjob, *cand) {
	j := e.job(sc)
	est := j.Estimate
	normalizeEstimate(&est)
	sj := &sjob{id: j.Spec.ID, est: est, repo: j.Spec.Workspace.RepoID, req: j.Spec.Req, mayBorrow: j.Spec.MayBorrow(),
		accept: proto.AcceptJob{Node: j.Spec.Req.Node, Labels: j.Spec.Labels, Owner: j.Spec.Owner}}
	v := e.s.view("there", e.clk.Now())
	if inHoldClass(v.e.st, sj.accept) {
		v = v.forClass() // as tryPlace judges a job of the hold class
	}
	return sj, e.s.candidate(sj, v, v.rts[0], e.clk.Now())
}

// fitPath is one way of deciding whether b fits. callers are the functions
// (outside tests) that decide this way: the census holds them to the code.
type fitPath struct {
	name    string
	callers []string
	setup   func(t *testing.T, sc fitScenario) *fitEnv
	probe   func(e *fitEnv, sc fitScenario) bool
	na      map[string]string // dimension, or "dimension: scenario", → why it does not apply
}

func peerEnv(t *testing.T, sc fitScenario) *fitEnv { return fitSetup(t, sc, false, false, false) }
func selfEnv(t *testing.T, sc fitScenario) *fitEnv { return fitSetup(t, sc, true, false, false) }

var fitPaths = []fitPath{
	{name: "first placement (pinned)", callers: []string{"candidate", "tryPlace"}, setup: peerEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			_, ok := isPlaced(e.s.Submit(e.job(sc)))
			return ok
		}},
	{name: "first placement, the peer's report not yet listing a", setup: func(t *testing.T, sc fitScenario) *fitEnv {
		return fitSetup(t, sc, false, false, true)
	}, probe: func(e *fitEnv, sc fitScenario) bool {
		_, ok := isPlaced(e.s.Submit(e.job(sc)))
		return ok
	}},
	{name: "a job restored after a restart", setup: func(t *testing.T, sc fitScenario) *fitEnv {
		return fitSetup(t, sc, false, true, false)
	}, callers: []string{"Restore"}, probe: func(e *fitEnv, sc fitScenario) bool {
		_, ok := isPlaced(e.s.Submit(e.job(sc)))
		return ok
	}},
	{name: "the node's own admission", callers: []string{"Admit", "classVictims"}, setup: selfEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			_, err := e.s.Admit(e.job(sc), proto.RuntimeNative)
			return err == nil
		}},
	{name: "the wait estimate", callers: []string{"candidate"}, setup: peerEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			sj, c := e.cand(sc)
			w := c.v.waitFor(c.rt, c.cpu, c.mem, c.hold, c.ak, e.clk.Now())
			if c.noSlot != "" {
				w = max(w, c.v.slotWait(sj.repo, c.rt, e.clk.Now()))
			}
			return w == 0
		}},
	{name: "backfill: passing a held job", callers: []string{"mayPass"}, setup: peerEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			sj, c := e.cand(sc)
			// A small job is held there. b, shorter than the held job's
			// wait, may go first when it fits with the hold not counted
			// (the call site's fitsIgnoringHold). How long the held job
			// waits is the shadow's look-ahead, which is held by
			// TestLendBackfillShadowReadsBookings: "fits now" is not its
			// question.
			small := proto.Resources{CPUs: 0.1, Mem: gib / 4}
			holds := map[string]hold{"there": {job: "h", res: small, ask: small}}
			c.v.hold(c.rt, small)
			return e.s.mayPass(sj, c, holds, e.clk.Now(), c.fitsNoHold)
		}},
	{name: "the short-job rule on the origin", callers: []string{"tryPlace"}, setup: selfEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			_, c := e.cand(sc)
			return c.fits || c.v.fitsShort(c.rt, c.needCPU, c.needMem, c.ak, false)
		}, na: map[string]string{"slots": "a short job stays on the origin, whose workspace is the caller's own",
			"hold":      "a loan of held room is for other machines' jobs; a short job stays on the origin as its own (the hold rows are held by the other paths and hold_test.go)",
			"firm-cpus": "a short job needs only memory on the origin: its CPUs may be overcommitted"}},
	{name: "a small origin-only job under the origin's reserve", callers: []string{"fitUnderReserve"}, setup: selfEnv,
		// The path itself, judged for b on the machine it runs on; whether
		// a job is small and origin-only (smallHere) and the reserve line
		// are held by underreserve_test.go.
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			_, c := e.cand(sc)
			fits, _, _ := c.v.fitUnderReserve(c.rt, c.needCPU, c.needMem, c.ak)
			return fits
		}, na: map[string]string{"reserve": "it gives a small origin-only job half the memory reserve on purpose (TestUnderTheReserveEdges holds the line)",
			"slots": "the job runs in the caller's own workspace on its origin",
			"hold: the held CPUs count exactly by asks": "the held CPUs still count exactly; the job gets the reserve's CPUs beside them, " +
				"the CPUs the caller's own shell would have (the other hold rows hold that the held room stays held)",
			"hold: a job that may be started again borrows the held room while the class is away": "a loan of held room is for other machines' jobs " +
				"(candidate's loan path); this path is the origin's own job beside the held room"}},
	{name: "relieving a busy origin", callers: []string{"relieveOrigin"}, setup: peerEnv,
		// Among the candidates that fit (relieveOrigin's fits), the one
		// that keeps a share spare. The share is 0 here so that the probe
		// asks only whether b fits; the share is held by
		// TestLendOriginRelief.
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			_, c := e.cand(sc)
			return c.fits && c.v.keepsSpare(c.rt, c.needCPU, c.needMem, 0)
		}},
	{name: "why it waits (the reason's shortage)", callers: []string{"resourceReason", "Admit"}, setup: peerEnv,
		probe: func(e *fitEnv, sc fitScenario) bool {
			e.s.mu.Lock()
			defer e.s.mu.Unlock()
			_, c := e.cand(sc)
			return c.v.shortage(c.rt, c.needCPU, c.needMem, c.ak, true).p == nil
		}, na: map[string]string{"slots": "names a pool's shortage; noSlotReason names the slots"}},
}

// fitPrimitives decide room; their callers are the fit paths. Primitives
// that call each other are not paths of their own (shadowOf, the
// look-ahead of mayPass, is held by TestLendBackfillShadowReadsBookings;
// waitFor's look-ahead by TestLendWaitEstimateReadsBookings).
var fitPrimitives = map[string]bool{
	"fits": true, "fitsShort": true, "waitFor": true, "shadowOf": true, "mayPass": true,
	"keepsSpare": true, "shortage": true, "asksFit": true, "booking": true, "admissionMem": true,
}

// reportsOnly call a primitive for figures shown, not to decide.
var reportsOnly = map[string]string{
	"couldStart":   "whether a starving job may hold the machine (holdfit_test.go), not whether it fits",
	"noFit":        "structural oversize guard for transiently busy peers (adversarial_test.go), not a live placement fit",
	"Snapshot":     "the free figures in status (room)",
	"room":         "the largest job a runtime would admit, for status and the guard's words",
	"hostBoundsVM": "whether the guard's words apply",
	"view":         "computes each allocation's booking for every path above",
}

func TestFitPathsTable(t *testing.T) {
	for _, p := range fitPaths {
		for _, sc := range fitScenarios {
			t.Run(p.name+"/"+sc.dim+": "+sc.name, func(t *testing.T) {
				why, ok := p.na[sc.dim]
				if !ok {
					why, ok = p.na[sc.dim+": "+sc.name]
				}
				if ok {
					t.Skip("does not apply: " + why)
				}
				e := p.setup(t, sc)
				if got := p.probe(e, sc); got != sc.want {
					t.Fatalf("b fits: %v, want %v", got, sc.want)
				}
			})
		}
	}
}

// TestFitPathsCensus: every function outside tests that calls a fit
// primitive is a row of TestFitPathsTable, a primitive itself, or one that
// reports figures only. A new fit path fails here until it has a row.
func TestFitPathsCensus(t *testing.T) {
	known := map[string]bool{}
	for _, p := range fitPaths {
		for _, c := range p.callers {
			known[c] = true
		}
	}
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	callers := map[string][]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				name := ""
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					name = fn.Name
				case *ast.SelectorExpr:
					name = fn.Sel.Name
				}
				if fitPrimitives[name] {
					callers[fd.Name.Name] = append(callers[fd.Name.Name], name+" ("+fset.Position(call.Pos()).String()+")")
				}
				return true
			})
		}
	}
	var missing []string
	for c, at := range callers {
		if !known[c] && !fitPrimitives[c] && reportsOnly[c] == "" {
			missing = append(missing, c+": "+strings.Join(at, ", "))
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("fit paths without a row in TestFitPathsTable:\n%s", strings.Join(missing, "\n"))
	}
	for c := range known {
		if _, ok := callers[c]; !ok && c != "Restore" {
			t.Errorf("TestFitPathsTable names %s, which no longer calls a fit primitive", c)
		}
	}
}
