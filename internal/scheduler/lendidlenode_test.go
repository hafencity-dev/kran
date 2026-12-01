package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// An idle job and native jobs on one node, judged by the node's own
// admission (Admit, the self view with every job booked there), on a Linux
// node of 64 GiB with a 4 GiB reserve that offers its native and its
// container runtime. Available memory is base - outside - every job's use.
type idleNodeEnv struct {
	t       *testing.T
	clk     *fakeClock
	s       *sched
	base    int64
	outside int64
	use     map[string]proto.Resources
}

func newIdleNode(t *testing.T, base, outside int64) *idleNodeEnv {
	e := &idleNodeEnv{t: t, clk: &fakeClock{t0}, base: base, outside: outside, use: map[string]proto.Resources{}}
	e.s = schedAt(t, e.clk, "there", e.node(t0))
	return e
}

func (e *idleNodeEnv) node(now time.Time) proto.NodeState {
	n := lender(now)
	n.Self, n.Link = true, proto.LinkInfo{}
	rt := n.Info.Runtimes[0]
	rt.Kind, rt.Docker = proto.RuntimeContainer, true
	n.Info.Runtimes = append(n.Info.Runtimes, rt)
	n.Metrics.MemAvailable = e.avail()
	return n
}

func (e *idleNodeEnv) avail() int64 {
	a := e.base - e.outside
	for _, u := range e.use {
		a -= u.Mem
	}
	return a
}

func (e *idleNodeEnv) step(d time.Duration) {
	end := e.clk.Now().Add(d)
	for {
		for id, u := range e.use {
			e.s.UpdateJobUsage(id, u)
		}
		e.s.UpdateNode(e.node(e.clk.Now()))
		if !e.clk.Now().Before(end) {
			return
		}
		e.clk.Advance(min(2*time.Second, end.Sub(e.clk.Now())))
	}
}

func (e *idleNodeEnv) admit(j *proto.Job, kind proto.RuntimeKind) (Placement, error) {
	pl, err := e.s.Admit(j, kind)
	if err == nil {
		e.use[j.Spec.ID] = proto.Resources{CPUs: 1, Mem: pl.Alloc.Mem}
	}
	return pl, err
}

func (e *idleNodeEnv) booked(id string) proto.Resources {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	e.s.view("there", e.clk.Now())
	return e.s.foreign[id].book
}

// The hard case: room is lent while no native job is booked (an idle
// container lender, a container borrower on its room), THEN native jobs
// come. A native job that may not be started again is refused while the
// borrower sits on the lender's room; one that may is admitted only as a
// borrower (score 1000 in kran.slice); once the room comes back, the one
// that may not is admitted by asks, and the lender waking to its whole ask
// leaves the machine at or above its reserve: kran.slice's limit does not
// fall below what it holds.
func TestLendIdleRoomLentFirstThenNativeArrives(t *testing.T) {
	e := newIdleNode(t, 56*gib, 32*gib)
	if _, err := e.admit(newJob("L", "x", 4, idleAsk, 3600), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	e.use["L"] = idleUse
	e.step(10 * time.Minute)
	if b := e.booked("L"); b.Mem != idleUse.Mem {
		t.Fatalf("L idle, no native job: books %s, want its use", fmtBytes(b.Mem))
	}
	pl, err := e.admit(newJob("B", "y", 1, 7*gib, 3600, rerunnable()), proto.RuntimeContainer)
	if err != nil || !pl.Borrows {
		t.Fatalf("B: %+v %v", pl, err)
	}
	e.step(lendWarmup)
	// A native job that may not be started again: busy (it would sit on L's room).
	_, err = e.s.Admit(newJob("N", "z", 1, 1*gib, 600), proto.RuntimeNative)
	var ae *AdmitError
	if err == nil || !asAdmit(err, &ae) || ae.Code != "busy" {
		t.Fatalf("N (native, not restartable) admitted on lent room: %v", err)
	}
	// A native job that may be started again: a borrower (first in kran.slice's kill order).
	pl, err = e.admit(newJob("R", "z", 1, 1*gib, 600, rerunnable()), proto.RuntimeNative)
	if err != nil || !pl.Borrows {
		t.Fatalf("R (native, restartable) on lent room must be a borrower: %+v %v", pl, err)
	}
	e.step(2 * time.Second)
	if b := e.booked("L"); b.Mem != idleAsk {
		t.Fatalf("a native job is booked now: L books %s, want its ask from now on", fmtBytes(b.Mem))
	}
	if b := e.booked("B"); b.Mem > 7*gib {
		t.Fatalf("B %s", fmtBytes(b.Mem))
	}
	// The machine's own programs give 20 GiB back: N fits by every ask.
	e.outside -= 20 * gib
	e.step(2 * time.Second)
	pl, err = e.admit(newJob("N", "z", 1, 1*gib, 600), proto.RuntimeNative)
	if err != nil || pl.Borrows {
		t.Fatalf("N by asks: %+v %v", pl, err)
	}
	e.step(2 * time.Second)
	// L wakes to its whole ask: the machine stays at or above its reserve.
	e.use["L"] = proto.Resources{CPUs: 2, Mem: idleAsk}
	e.step(2 * time.Second)
	if a := e.avail(); a < 4*gib {
		t.Fatalf("after L woke to its ask available is %s, below the 4 GiB reserve: kran.slice's limit would fall below what it holds", fmtBytes(a))
	}
	// Nothing else gets in while L is at its ask and the room is short.
	_, err = e.s.Admit(newJob("M", "z", 1, 20*gib, 600), proto.RuntimeNative)
	if err == nil {
		t.Fatal("M admitted")
	}
}

// The case the builder widened the trigger for: a native job that may not
// be started again is booked first; an idle CONTAINER job beside it keeps
// its ask, so a container borrower is refused the room the idle job would
// lend (it would wake, push the machine below its reserve and kran.slice's
// limit with it, and the kernel would end N).
func TestLendIdleContainerBesideNativeLendsNothing(t *testing.T) {
	e := newIdleNode(t, 56*gib, 32*gib)
	if _, err := e.admit(newJob("N", "z", 1, 1*gib, 3600), proto.RuntimeNative); err != nil {
		t.Fatal(err)
	}
	if _, err := e.admit(newJob("L", "x", 4, idleAsk, 3600), proto.RuntimeContainer); err != nil {
		t.Fatal(err)
	}
	e.use["L"] = idleUse
	e.step(10 * time.Minute)
	if b := e.booked("L"); b.Mem != idleAsk {
		t.Errorf("idle container L beside native N books %s, want its ask", fmtBytes(b.Mem))
	}
	// Live: 56-32-0.4-1 = 22.6 available, less 4 reserve, less L's 13.1 unused = 5.5 by asks.
	_, err := e.s.Admit(newJob("B", "y", 1, 7*gib, 3600, rerunnable()), proto.RuntimeContainer)
	var ae *AdmitError
	if err == nil || !asAdmit(err, &ae) || ae.Code != "busy" {
		t.Fatalf("a 7 GiB container borrower got L's idle room beside a native job: %v", err)
	}
	if !strings.Contains(ae.Reason, "there") {
		t.Fatalf("reason %q", ae.Reason)
	}
}

// No container job borrows on a Linux node while a native job that may not
// be started again is booked there (SPEC §6.3, fixedNativeOn): a WORKING
// container lender that grows back into what it lent would push the
// machine below its reserve and kran.slice's limit with it, and the kernel
// would end the native job, not the borrower outside the slice. A
// container job that may be started again still starts where it fits by
// every job's ask, a native one still borrows (it is first in kran.slice),
// and once the native job may be started again, container jobs borrow.
func TestLendNoContainerBorrowerBesideAFixedNativeJob(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rerunN   bool
		borrowed bool
	}{
		{"native job may not be started again", false, false},
		{"native job may be started again", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newIdleNode(t, 56*gib, 32*gib)
			var nOpts []jobOpt
			if tc.rerunN {
				nOpts = append(nOpts, rerunnable())
			}
			if _, err := e.admit(newJob("N", "z", 1, 1*gib, 3600, nOpts...), proto.RuntimeNative); err != nil {
				t.Fatal(err)
			}
			if _, err := e.admit(newJob("L", "x", 4, idleAsk, 3600), proto.RuntimeContainer); err != nil {
				t.Fatal(err)
			}
			e.use["L"] = proto.Resources{CPUs: 2, Mem: idleUse.Mem} // working, little memory
			e.step(10 * time.Minute)
			if b := e.booked("L"); b.Mem != idleUse.Mem {
				t.Fatalf("L working books %s, want its use", fmtBytes(b.Mem))
			}
			// By bookings 24 − 1 − 0.4 − 4 = 18.6 GiB live; by asks 5.5.
			pl, err := e.s.Admit(newJob("B", "y", 1, 7*gib, 3600, rerunnable()), proto.RuntimeContainer)
			var ae *AdmitError
			switch {
			case tc.borrowed && (err != nil || !pl.Borrows):
				t.Fatalf("B (container, may be started again) beside a restartable native job: %+v %v, want it on lent room", pl, err)
			case !tc.borrowed && (err == nil || !asAdmit(err, &ae) || ae.Code != "busy"):
				t.Fatalf("B (container) borrowed beside a native job that may not be started again: %+v %v", pl, err)
			case !tc.borrowed && !strings.Contains(ae.Reason, "native job that may not be started again"):
				t.Fatalf("B's reason %q does not say why", ae.Reason)
			}
			if tc.borrowed {
				return
			}
			if pl, err := e.admit(newJob("C", "y", 1, 5*gib, 3600, rerunnable()), proto.RuntimeContainer); err != nil || pl.Borrows {
				t.Fatalf("C fits by every ask: %+v %v, want it placed, not borrowing", pl, err)
			}
			if pl, err := e.admit(newJob("R", "w", 1, 2*gib, 600, rerunnable()), proto.RuntimeNative); err != nil || !pl.Borrows {
				t.Fatalf("R (native, may be started again) on lent room: %+v %v, want a borrower", pl, err)
			}
		})
	}
}
