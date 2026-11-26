package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// R4 (SPEC §6.3): on a machine that lends memory every job that is not
// firm and not of the hold class is booked by what it shows after its
// warm-up, with or without a learned need; only a job that may be started
// again is placed on lent memory; the machine's measured memory and its
// reserve stay the bound. The fixtures are lend_test.go's: "there" has 60
// GiB kran may book, 56 GiB available, a 4-GiB reserve and an ask limit of
// 75 GiB; "a" asks 12 CPUs and 48 GiB.

// A wrapped script (no learned need, booked at its flag) shrinks to what
// it shows once warmed up, grows back at the next reading that shows more
// (plus what it grew, SPEC §6.3 since 2026-11-26), keeps that while it is
// within the last five minutes, and counts its ask again when its readings
// stop.
func TestBookByUseShrinksAndGrowsBack(t *testing.T) {
	use := proto.Resources{CPUs: 1, Mem: 2 * gib}
	e := lendSetupUse(t, nil, use, learned(0))
	if b := e.booked(); b != askA {
		t.Fatalf("in its warm-up a job without a learned need books %+v, want its ask", b)
	}
	e.step(lendWarmup, use)
	if b := e.booked(); b.Mem != 2*gib {
		t.Fatalf("after its warm-up, using 2 GiB: booked %s, want 2 GiB (no margin)", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 10 * gib})
	if b := e.booked(); b.Mem != 18*gib {
		t.Fatalf("the next reading shows 10 GiB: booked %s, want 18 GiB (10 used, 8 grown)", fmtBytes(b.Mem))
	}
	e.step(time.Minute, use)
	if b := e.booked(); b.Mem != 18*gib {
		t.Fatalf("back at 2 GiB a minute later: booked %s, want 18 GiB (its 10 GiB and its rise are within five minutes)", fmtBytes(b.Mem))
	}
	e.step(2*time.Second, proto.Resources{CPUs: 1, Mem: 40 * gib})
	if b := e.booked(); b.Mem != askA.Mem {
		t.Fatalf("at 40 GiB: booked %s, want at most its ask", fmtBytes(b.Mem))
	}
	e.clk.Advance(lendStale + time.Second)
	e.s.UpdateNode(e.node(e.clk.Now()))
	if b := e.booked(); b != askA {
		t.Fatalf("without a fresh reading: booked %+v, want its ask", b)
	}
}

// The machine's real memory stays the bound (SPEC §6.3): a restartable job
// that fits every booking still waits while the measured available memory,
// less the reserve and less what placed jobs have not used yet, cannot
// hold it, and starts when the reading allows it.
func TestBookByUseReserveIsNeverCrossedInvariant(t *testing.T) {
	avail := int64(56 * gib)
	e := lendSetup(t, func(n *proto.NodeState) { n.Metrics.MemAvailable = avail }, learned(0))
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a books %+v", b)
	}
	// Bookings leave 56 GiB; the machine's own programs take memory: 10
	// GiB available, less the 4-GiB reserve (a books what it uses): 6 GiB.
	avail = 10 * gib
	e.step(2*time.Second, useA)
	tb := e.s.Submit(newJob("b", "y", 1, 7*gib, 600, onNode("there"), rerunnable()))
	pending(t, tb)
	if r := reason(e.s, "b"); !strings.Contains(r, "of its live memory") || !strings.Contains(r, "reserve") {
		t.Fatalf("reason %q", r)
	}
	// 6 GiB fit the live memory only because a lends (at its ask a may
	// still take 44 GiB of it): a job that may not be started again waits
	// (review A, B1); one that may is placed as a borrower, first in the
	// kill order.
	pending(t, e.s.Submit(newJob("d", "y", 1, 6*gib, 600, onNode("there"))))
	if r := reason(e.s, "d"); !strings.Contains(r, "that room is lent") || !strings.Contains(r, "rerun-evicted") {
		t.Fatalf("reason %q", r)
	}
	if pl := placed(t, e.s.Submit(newJob("c", "y", 1, 6*gib, 600, onNode("there"), rerunnable()))); !pl.Borrows {
		t.Fatalf("c sits on lent live memory, yet is no borrower: %+v", pl)
	}
	avail = 40 * gib
	e.step(2*time.Second, useA)
	placed(t, tb)
}

// Review A, B1: lending shrinks the live bound too, not only the asks
// against what kran may book. On a machine whose own programs use more
// than its reserve the live bound decides; a job that fits it only because
// another job lends is a borrower: one that may not be started again
// waits there exactly as without memory lending, and one that may is
// placed marked as a borrower. a asks 48 GiB and uses 4; 62 GiB are
// available while it is placed, 30 GiB afterwards; c asks 12 GiB.
func TestNoLenderSitsOnLentLiveMemoryInvariant(t *testing.T) {
	for _, mem := range []bool{false, true} {
		for _, rerun := range []bool{false, true} {
			avail := int64(62 * gib)
			e := lendSetup(t, func(n *proto.NodeState) {
				n.Metrics.MemAvailable = avail
				if !mem {
					n.Lends = []string{proto.LendCPUs}
				}
			}, learned(0))
			avail = 30 * gib
			e.step(lendWarmup, useA)
			opts := []jobOpt{onNode("there")}
			if rerun {
				opts = append(opts, rerunnable())
			}
			tk := e.s.Submit(newJob("c", "y", 1, 12*gib, 600, opts...))
			pl, ok := isPlaced(tk)
			if want := mem && rerun; ok != want || (ok && !pl.Borrows) {
				t.Fatalf("memory lent %v, restartable %v: placed %v (%+v), want placed %v and then as a borrower; reason %q",
					mem, rerun, ok, pl, want, reason(e.s, "c"))
			}
		}
	}
}

// Review A, B2: on a machine that holds room for a class and lends memory,
// no job borrows, so the class gets its held room back exactly as without
// memory lending: a (outside the class) asks 48 GiB of 60; ci1 (class, 8
// GiB) fills the 8-GiB hold; b (outside, restartable, 12 GiB) waits; ci1
// ends; ci2 (class, 8 GiB) starts.
func TestHoldClassGetsItsRoomAsWithoutLendingInvariant(t *testing.T) {
	for _, mem := range []bool{false, true} {
		e := lendSetup(t, func(n *proto.NodeState) {
			*n = holdOn(*n, 1, 8*gib)
			n.Metrics.MemAvailable = 62 * gib
			if !mem {
				n.Lends = []string{proto.LendCPUs}
			}
		}, learned(0))
		placed(t, e.s.Submit(newJob("ci1", "y", 1, 8*gib, 600, onNode("there"), classJob())))
		e.step(lendWarmup, useA)
		pending(t, e.s.Submit(newJob("b", "z", 1, 12*gib, 600, onNode("there"), rerunnable())))
		// b may be started again; its line says why it still may not
		// borrow there (review A delta, B2 note).
		if r := reason(e.s, "b"); mem && (strings.Contains(r, "rerun-evicted") || !strings.Contains(r, "holds room for a class")) {
			t.Fatalf("b's reason %q", r)
		}
		e.s.Release("ci1", nil)
		if _, ok := isPlaced(e.s.Submit(newJob("ci2", "y", 1, 8*gib, 600, onNode("there"), classJob()))); !ok {
			t.Fatalf("memory lent %v: ci2 (class, within its hold) waits: %q", mem, reason(e.s, "ci2"))
		}
	}
}

// Review A, N1 and B2: who may be placed on lent memory. A native job on
// macOS never (macOS has no kill order to put it first in), a container
// job in a Mac's Linux VM may; no job on a machine that holds room for a
// class; never one that may not be started again.
func TestWhoMayBorrow(t *testing.T) {
	mac := lender(t0)
	mac.Info.OS = "darwin"
	held := holdOn(lender(t0), 1, 8*gib)
	for _, tc := range []struct {
		name      string
		st        proto.NodeState
		rt        proto.RuntimeKind
		mayBorrow bool
		want      bool
	}{
		{"Linux native, restartable", lender(t0), proto.RuntimeNative, true, true},
		{"Linux native, not restartable", lender(t0), proto.RuntimeNative, false, false},
		{"macOS native, restartable", mac, proto.RuntimeNative, true, false},
		{"Mac's Linux VM, restartable", mac, proto.RuntimeContainer, true, true},
		{"a machine that holds room, restartable", held, proto.RuntimeNative, true, false},
	} {
		if got := mayBorrowOn(tc.st, tc.mayBorrow, false, noMemLendOn(tc.st, tc.rt)); got != tc.want {
			t.Errorf("%s: may borrow %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Only a job that may be started again runs on lent memory (SPEC §6.3): the
// same job without --rerun-evicted, with forwarded input, or firm waits,
// and its reason says why; with it, it is placed and marked a borrower. A
// job whose ask fits beside the others' asks needs no restart permission.
func TestOnlyRestartableJobsBorrow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opts   []jobOpt
		borrow bool
	}{
		{"may not be started again", nil, false},
		{"forwards its input", []jobOpt{rerunnable(), func(j *proto.Job) { j.Spec.Stdin = true }}, false},
		{"firm", []jobOpt{rerunnable(), firmJob()}, false},
		{"may be started again", []jobOpt{rerunnable()}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := lendSetup(t, nil)
			e.step(lendWarmup, useA)
			tb := e.s.Submit(bJob(tc.opts...)) // 24 GiB beside a's 48 asked: 72 of 60
			if !tc.borrow {
				pending(t, tb)
				if r := reason(e.s, "b"); !strings.Contains(r, "rerun-evicted") {
					t.Fatalf("reason %q", r)
				}
				// Beside the asks it fits, in the ledger and in the live memory
				// with a at its ask (8 GiB): no permission needed.
				if pl := placed(t, e.s.Submit(newJob("c", "y", 1, 6*gib, 600, append([]jobOpt{onNode("there")}, tc.opts...)...))); pl.Borrows {
					t.Fatalf("c fits beside the asks, yet borrows: %+v", pl)
				}
				return
			}
			if pl := placed(t, tb); !pl.Borrows || pl.Alloc.Mem != 24*gib {
				t.Fatalf("b: %+v", pl)
			}
		})
	}
}

// A firm job's memory is booked by its real use like every job's (SPEC
// §6.3, the owner's decision of 2026-11-26: no exception), its CPUs at its
// ask; it never borrows, keeps the kept place in the kill order, and a
// second firm job that would need lent room waits.
func TestFirmJobNeverBorrows(t *testing.T) {
	e := lendSetup(t, nil, firmJob(), rerunnable())
	e.step(10*time.Minute, useA)
	if b := e.booked(); b != (proto.Resources{CPUs: askA.CPUs, Mem: useA.Mem}) {
		t.Fatalf("the firm job books %+v, want its CPU ask and the 4 GiB it uses", b)
	}
	// On a machine that lends memory it is the last of kran's jobs the
	// kernel ends, after the lenders (review A, N2).
	if pl := e.s.Snapshot().Placements["a"]; !pl.Kept || pl.Borrows || pl.LendsMem {
		t.Fatalf("the firm job's placement %+v, want kept", pl)
	}
	// A second firm job that would need lent room (48 + 13 asked > 60): it
	// may not borrow.
	pending(t, e.s.Submit(newJob("f", "y", 1, 13*gib, 600, onNode("there"), firmJob(), rerunnable())))
}

// The hold class (SPEC §6.12) never borrows: a ci job that may be started
// again, whose ask would sit on room another job lent, waits; one that fits
// beside the asks starts at once, as without lending. (Its memory is booked
// by its use like every job's once it is read; ci2 is never read here.)
func TestHoldClassNeverBorrows(t *testing.T) {
	// 62 GiB available: with a at its ask the live memory leaves 14 GiB.
	e := lendSetup(t, func(n *proto.NodeState) { *n = holdOn(*n, 1, 8*gib); n.Metrics.MemAvailable = 62 * gib })
	e.step(lendWarmup, useA)
	if b := e.booked(); b.Mem != 4*gib {
		t.Fatalf("a (outside the class) books %+v", b)
	}
	pending(t, e.s.Submit(newJob("ci1", "y", 1, 16*gib, 600, onNode("there"), classJob(), rerunnable())))
	if r := reason(e.s, "ci1"); !strings.Contains(r, "rerun-evicted") {
		t.Fatalf("reason %q", r)
	}
	pl := placed(t, e.s.Submit(newJob("ci2", "y", 1, 12*gib, 600, onNode("there"), classJob(), rerunnable())))
	if pl.Borrows || pl.LendsMem || !pl.Kept {
		t.Fatalf("ci2: %+v (the class never borrows, has no lender's place, and is kept last in the kill order)", pl)
	}
	e.step(lendWarmup, useA)
	if b := e.bookedOf("ci2"); b.Mem != 12*gib {
		t.Fatalf("ci2 books %+v, want its ask (not read yet)", b)
	}
}

// A node that lends memory by an older rule (it does not say mem_by_use)
// gets no memory lent by this scheduler: its jobs count at their asks, also
// where its report says they are booked at less.
func TestOldRuleNodeLendsNoMemory(t *testing.T) {
	clk := &fakeClock{t0}
	old := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.MemByUse = false
		// Another origin's job there, asked 48 GiB, booked at 6 by the node.
		n.Allocated = proto.Resources{CPUs: 12, Mem: 48 * gib}
		n.Booked = &proto.Resources{CPUs: 2, Mem: 6 * gib}
		n.AllocatedJobs = []string{"other"}
		n.Running = 1
		return n
	}
	s := schedAt(t, clk, "here", smallOrigin(t0), old(t0))
	tk := s.Submit(newJob("b", "y", 1, 20*gib, 600, onNode("there"), rerunnable()))
	pending(t, tk)
	if r := reason(s, "b"); !strings.Contains(r, "of what kran may book there") {
		t.Fatalf("reason %q", r)
	}
	// What fits beside the asks still goes there.
	placed(t, s.Submit(newJob("c", "y", 1, 12*gib, 600, onNode("there"))))
}

// The node's own admission refuses a job that would run on lent memory and
// may not be started again (busy), whatever its origin computed: an older
// origin sends no restart permission, so its jobs are never borrowers.
func TestAdmitRefusesBorrowerThatMayNotRestart(t *testing.T) {
	clk := &fakeClock{t0}
	me := func(now time.Time) proto.NodeState {
		n := lender(now)
		n.Self, n.Link = true, proto.LinkInfo{}
		return n
	}
	s := schedAt(t, clk, "there", me(t0))
	if _, err := s.Admit(newJob("a", "x", askA.CPUs, askA.Mem, 3600, learned(5*gib)), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	for d := time.Duration(0); d <= lendWarmup; d += 2 * time.Second {
		clk.Advance(2 * time.Second)
		s.UpdateJobUsage("a", useA)
		s.UpdateNode(me(clk.Now()))
	}
	_, err := s.Admit(newJob("b", "y", 8, 24*gib, 600), proto.RuntimeNative)
	var ae *AdmitError
	if err == nil || !asAdmit(err, &ae) || ae.Code != "busy" || !strings.Contains(ae.Reason, "rerun-evicted") {
		t.Fatalf("an old origin's borrower: %v", err)
	}
	if pl, err := s.Admit(newJob("b2", "y", 8, 24*gib, 600, rerunnable()), proto.RuntimeNative); err != nil || !pl.Borrows {
		t.Fatalf("a restartable borrower: %+v, %v", pl, err)
	}
}

func asAdmit(err error, ae **AdmitError) bool {
	e, ok := err.(*AdmitError)
	if ok {
		*ae = e
	}
	return ok
}

// A job started again after kran's lending ended it (Job.Attempt 2) goes
// first in the queue, and its node lists it by its attempt's ID: the
// scheduler counts it once.
func TestRestartedAttemptGoesFirstAndIsCountedOnce(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), lender(t0))
	// Fill there: a asks 48 of its 60 GiB, firm (nothing lent).
	placed(t, s.Submit(newJob("a", "x", 12, 48*gib, 3600, onNode("there"), firmJob())))
	first := s.Submit(newJob("q1", "y", 1, 45*gib, 600, onNode("there")))
	again := newJob("q2", "z", 1, 20*gib, 600, onNode("there"), firmJob(), rerunnable())
	again.Attempt = 2
	second := s.Submit(again)
	pending(t, first)
	pending(t, second)
	if q := s.Snapshot().Queue; len(q) != 2 || q[0] != "q2" {
		t.Fatalf("queue %v, want the restarted attempt first", q)
	}
	s.Release("a", nil)
	pl := placed(t, second)
	pending(t, first)
	// The node now reports the attempt by its own ID: counted once.
	n := lender(clk.Now())
	n.Allocated = proto.Resources{CPUs: 1, Mem: 20 * gib}
	n.Booked = &proto.Resources{CPUs: 1, Mem: 20 * gib}
	n.AllocatedJobs = []string{proto.AttemptJobID("q2", 2)}
	n.Running = 1
	s.UpdateNode(n)
	s.mu.Lock()
	v := s.view("there", clk.Now())
	s.mu.Unlock()
	if v.host.allocMem != 20*gib || v.running != 1 {
		t.Fatalf("there counts %s booked and %d running for %+v, want 20 GiB and 1", fmtBytes(v.host.allocMem), v.running, pl)
	}
}

// What a queued job waits for, as a closed word (proto.Job.WaitFor): CPUs
// while a job beside it still books its CPUs, memory when its pool's
// bookings, live memory or asks keep it out, the hold where a machine keeps
// the room for a class.
func TestWaitForIsAClosedWord(t *testing.T) {
	e := lendSetup(t, nil)
	tb := e.s.Submit(bJob(rerunnable()))
	pending(t, tb)
	if w := e.s.Snapshot().WaitFor["b"]; w != proto.WaitCPUs {
		t.Fatalf("b during a's warm-up waits for %q, want cpus", w)
	}
	e.step(lendWarmup, useA)
	placed(t, tb)
	pending(t, e.s.Submit(newJob("m", "y", 1, 30*gib, 600, onNode("there"))))
	if w := e.s.Snapshot().WaitFor["m"]; w != proto.WaitMemory {
		t.Fatalf("m waits for %q, want memory", w)
	}
	h := lendSetup(t, func(n *proto.NodeState) { *n = holdOn(*n, 1, 10*gib); n.Metrics.MemAvailable = 62 * gib })
	pending(t, h.s.Submit(newJob("o", "y", 1, 8*gib, 600, onNode("there"))))
	if w := h.s.Snapshot().WaitFor["o"]; w != proto.WaitHold {
		t.Fatalf("o waits for %q, want hold (%s)", w, reason(h.s, "o"))
	}
}

// A restarted attempt restored after the origin's restart is matched to its
// node's report by its attempt's ID, so it is counted once.
func TestRestoredAttemptIsCountedOnce(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0))
	j := newJob("q", "x", 1, 20*gib, 600, onNode("there"), firmJob())
	j.Attempt = 2
	s.Restore(j, Placement{JobID: "q", Node: "there", Runtime: proto.RuntimeNative, Alloc: proto.Resources{CPUs: 1, Mem: 20 * gib}})
	n := lender(clk.Now())
	n.Allocated = proto.Resources{CPUs: 1, Mem: 20 * gib}
	n.Booked = &proto.Resources{CPUs: 1, Mem: 20 * gib}
	n.AllocatedJobs = []string{proto.AttemptJobID("q", 2)}
	n.Running = 1
	s.UpdateNode(n)
	s.mu.Lock()
	v := s.view("there", clk.Now())
	s.mu.Unlock()
	if v.host.allocMem != 20*gib || v.running != 1 {
		t.Fatalf("there counts %s and %d running, want 20 GiB and 1", fmtBytes(v.host.allocMem), v.running)
	}
}

// Review A delta, D2 (probe P3): a job that may not be started again is
// checked at its ask, not at its own learned need, so it waits exactly as
// with memory lending off: a is firm at 48 GiB and uses 4; 58 GiB are
// available, so 10 GiB remain with a at its ask; n asks 12 GiB, has a
// learned need of 5 GiB and may not be restarted. Restartable, it is
// placed at its learned need: no other job lends it room (a counts at its
// ask), so it is no borrower; its own growth beyond its need is its own.
func TestNonRestartableJobCountsAtItsAskInvariant(t *testing.T) {
	for _, mem := range []bool{false, true} {
		for _, rerun := range []bool{false, true} {
			e := lendSetup(t, func(n *proto.NodeState) {
				n.Metrics.MemAvailable = 58 * gib
				if !mem {
					n.Lends = []string{proto.LendCPUs}
				}
			}, firmJob())
			e.step(lendWarmup, useA)
			opts := []jobOpt{onNode("there"), learned(5 * gib)}
			if rerun {
				opts = append(opts, rerunnable())
			}
			pl, ok := isPlaced(e.s.Submit(newJob("n", "y", 1, 12*gib, 600, opts...)))
			if want := mem && rerun; ok != want || (ok && pl.Borrows) {
				t.Fatalf("memory lent %v, restartable %v: placed %v (%+v), want placed %v (as no borrower); reason %q",
					mem, rerun, ok, pl, want, reason(e.s, "n"))
			}
		}
	}
}
