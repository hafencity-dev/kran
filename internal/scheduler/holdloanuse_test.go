package scheduler

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The memory a loan uses comes back for the class (SPEC §6.12). On
// 2026-12-01 a job of the class waited on macbook-main from 14:30 to 14:35Z
// behind one loan using 9.4–10.6 GiB: its node gave back the loan's
// booking inside its VM, but to the Mac's live memory only what the loan
// had not used yet, so the 13 GiB job never fitted, was never admitted,
// and no loan ended for it. The fixture follows that Mac: a VM of 27.3 GiB
// whose holdings are not measured, the host's pressure normal, 1 GiB
// reserve, a hold of 6 CPUs and 13 GiB for class=ci.

const useVMTotal = int64(29363388416)

type useMac struct {
	hostAvail, vmAvail int64
	measured           bool // the VM's footprint is read (VMTouched)
	untouched          int64
	returns            bool // the VM hands what its guest frees back (vm_returns_free)
	noMemLend          bool // the node books memory at the asks (no memory lending)
	// startHost, startVM: the figures while the loans are admitted
	// (0: 20 and 18 GiB, so that a loan does not fit beside the hold).
	startHost, startVM int64
	hold               proto.Resources
}

func (u useMac) state(now time.Time) proto.NodeState {
	zero := int64(0)
	in := &proto.RuntimeInside{Time: now, MemTotal: useVMTotal, MemAvailable: u.vmAvail, MemFree: 9 * gib,
		VMWhy: "footprint's dirty memory and phys_footprint disagree", VMReturnsFree: u.returns}
	if u.measured {
		in.VMWhy, in.VMTouched = "", useVMTotal-u.untouched
	}
	hold := u.hold
	if hold == (proto.Resources{}) {
		hold = proto.Resources{CPUs: 6, Mem: 13 * gib}
	}
	lends := []string{proto.LendCPUs, proto.LendMem}
	if u.noMemLend {
		lends = []string{proto.LendCPUs}
	}
	return proto.NodeState{
		Info: proto.NodeInfo{Name: "there", OS: "darwin", Arch: "arm64", CPUs: 14, PerfCPUs: 10, MemTotal: 48 * gib,
			DiskTotal: 900 * gib, SingleCoreScore: 1000, Version: "0.1.12-270-g7ceb99c",
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", CPUs: 14, Mem: 48 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 12, Mem: useVMTotal, Available: true, Docker: true},
			}},
		Status: proto.NodeOnline, Accepts: true, KnowsHoldLoans: true,
		Lends: lends, MemByUse: !u.noMemLend,
		Reserve: proto.Resources{CPUs: 1, Mem: gib},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		AcceptRule: &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: hold.CPUs, Mem: hold.Mem, For: []string{"class=ci"},
			Lend: &proto.HoldLend{MaxRun: 3900, Quiet: 60}}},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: u.hostAvail, CPUBusy: 0.03, DiskFree: 400 * gib,
			MemPressureMeasured: true, MemPressureLevel: proto.MemLevelNormal, MemCompressed: &zero,
			Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {CPUBusy: 0.03, MemAvailable: u.vmAvail, Inside: in}}},
	}
}

type useLoan struct {
	id         string
	cpus       float64
	ask, used  int64
	whileAdmit func(*sched) // after the loan is admitted
}

// useNode is the lender's own scheduler (the node side: admission) with
// the loans admitted a minute apart, each then using its memory for six
// minutes of readings, and the node's figures then as u says.
func useNode(t *testing.T, u useMac, loans ...useLoan) (*sched, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t0}
	start := u
	start.hostAvail, start.vmAvail = 20*gib, 18*gib
	if u.startHost > 0 {
		start.hostAvail, start.vmAvail = u.startHost, u.startVM
	}
	s := New(Options{Origin: "there", Now: clk.Now, Logf: t.Logf}).(*sched)
	s.UpdateNode(self(start.state(t0)))
	clk.Advance(2 * time.Minute) // past the quiet time after the start
	s.UpdateNode(self(start.state(clk.Now())))
	for _, l := range loans {
		j := newJob(l.id, "x"+l.id, l.cpus, l.ask, 2000, withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true }))
		if pl, err := s.Admit(j, proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("the loan %s: %+v %v", l.id, pl, err)
		}
		clk.Advance(time.Minute)
	}
	for i := 0; i < 36; i++ {
		clk.Advance(10 * time.Second)
		for _, l := range loans {
			s.UpdateJobUsage(l.id, proto.Resources{CPUs: l.cpus, Mem: l.used})
		}
	}
	clk.Advance(time.Second)
	s.UpdateNode(self(u.state(clk.Now())))
	return s, clk
}

func gateJob(mem int64) *proto.Job { return newJob("gate", "z", 5.9, mem, 1596, classJob()) }

func endedIDs(ev []HoldEviction) []string {
	var out []string
	for _, e := range ev {
		out = append(out, e.Job)
	}
	return out
}

// TestHoldLoanUseGivenBackOnAnUnmeasuredVM: the Mac's live memory gets back
// what the loan uses, whether its VM hands freed memory back to the host
// (then as available memory) or keeps it (then as pages the class's job
// in the VM takes first): the 13 GiB job is admitted and the loan ends.
// Before, both were refused with "would take 13.0 GiB more of it".
func TestHoldLoanUseGivenBackOnAnUnmeasuredVM(t *testing.T) {
	for _, returns := range []bool{false, true} {
		for _, c := range []struct {
			used, hostAvail int64
		}{
			// 13.6 − 1 reserve = 12.6 free; 12.6 + 0.5 ≥ 13.
			{gib / 2, fgib(13.6)},
			// The gate's last notice: 12.3 free, 0.7 short.
			{fgib(10.6), fgib(13.3)},
		} {
			u := useMac{hostAvail: c.hostAvail, vmAvail: 24*gib - c.used, returns: returns}
			s, _ := useNode(t, u, useLoan{id: "loan", cpus: 4, ask: 11 * gib, used: c.used})
			if _, err := s.Admit(gateJob(13*gib), proto.RuntimeContainer); err != nil {
				t.Fatalf("returns=%v, loan uses %s, host %s: the class's job: %v", returns, fmtBytes(c.used), fmtBytes(c.hostAvail), err)
			}
			if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "loan" {
				t.Fatalf("returns=%v, loan uses %s: evictions %+v", returns, fmtBytes(c.used), ev)
			}
		}
	}
}

// TestHoldLoanUseGivenBackOnAMeasuredVM: where the node reads what the VM
// holds, a job in it is charged only the pages it can newly take from the
// host; the pages a loan leaves in the VM are not new, so a 13 GiB job
// beside 9 GiB never touched takes 2.4 GiB new, not 9.
func TestHoldLoanUseGivenBackOnAMeasuredVM(t *testing.T) {
	u := useMac{hostAvail: 7 * gib, vmAvail: 24*gib - fgib(10.6), measured: true, untouched: 9 * gib}
	s, _ := useNode(t, u, useLoan{id: "loan", cpus: 4, ask: 11 * gib, used: fgib(10.6)})
	if _, err := s.Admit(gateJob(13*gib), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 || ev[0].Job != "loan" {
		t.Fatalf("evictions %+v", ev)
	}
}

// TestHoldLoanUseBeyondItsBooking: a loan that uses more than it booked
// gives back what it uses, inside the VM too: on a node that books memory
// at the asks (where it lends memory, a booking follows the use up), booked
// at 4 GiB and using 7, it gives the VM 7 (9 available − 1.4 headroom + 7
// ≥ 13; its booking alone left 11.6).
func TestHoldLoanUseBeyondItsBooking(t *testing.T) {
	u := useMac{hostAvail: 20 * gib, vmAvail: 9 * gib, noMemLend: true}
	s, _ := useNode(t, u, useLoan{id: "loan", cpus: 2, ask: 4 * gib, used: 7 * gib})
	if _, err := s.Admit(gateJob(13*gib), proto.RuntimeContainer); err != nil {
		t.Fatalf("the class's job: %v", err)
	}
	if ev := s.EndHoldLoans(); len(ev) != 1 {
		t.Fatalf("evictions %+v", ev)
	}
}

// TestHoldLoanOnlyTheLoanTheClassNeedsEnds: of two loans, only one that
// is enough ends. An older loan using 10 GiB and a newer one using 0.5:
// with 9 GiB beside the reserve only the older one is enough, and the
// newer one, picked first (it did the least work), stays; with 15, the
// newer one is enough and the older stays.
func TestHoldLoanOnlyTheLoanTheClassNeedsEnds(t *testing.T) {
	loans := []useLoan{{id: "old", cpus: 2, ask: 11 * gib, used: 10 * gib}, {id: "new", cpus: 2, ask: 4 * gib, used: gib / 2}}
	for _, c := range []struct {
		hostAvail int64
		want      string
	}{{10 * gib, "old"}, {16 * gib, "new"}} {
		u := useMac{hostAvail: c.hostAvail, vmAvail: 15 * gib, hold: proto.Resources{CPUs: 6, Mem: 24 * gib}}
		s, _ := useNode(t, u, loans...)
		if _, err := s.Admit(newJob("gate", "z", 4, 13*gib, 1596, classJob()), proto.RuntimeContainer); err != nil {
			t.Fatalf("host %s: the class's job: %v", fmtBytes(c.hostAvail), err)
		}
		if got := endedIDs(s.EndHoldLoans()); len(got) != 1 || got[0] != c.want {
			t.Fatalf("host %s: ended %v, want only %s", fmtBytes(c.hostAvail), got, c.want)
		}
	}
}

// TestHoldLoanNoUselessEviction: a job of the class that does not fit even
// with every loan gone is refused, and no loan ends for it.
func TestHoldLoanNoUselessEviction(t *testing.T) {
	u := useMac{hostAvail: 5 * gib, vmAvail: 24*gib - fgib(10.6)}
	s, _ := useNode(t, u, useLoan{id: "loan", cpus: 4, ask: 11 * gib, used: fgib(10.6)})
	// 20 GiB: 9.4 of it new to the host, which has 4 beside its reserve.
	ae := admitErr(t, s, gateJob(20*gib))
	if ae.Code != "busy" || !strings.Contains(ae.Reason, "counted with the 1 job on its held room (loan) ended") {
		t.Fatalf("%+v", ae)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none", ev)
	}
	if h := s.Snapshot().HoldLoans; h == nil || len(h.Jobs) != 1 || !h.Jobs[0].Ending.IsZero() {
		t.Fatalf("hold loans %+v: the loan must run on", h)
	}
}

// TestHoldLoanReportCarriesUse: the node says what each loan uses and that
// it counts it (hold_loans.counts_use, jobs[].used), added fields an older
// origin ignores.
func TestHoldLoanReportCarriesUse(t *testing.T) {
	u := useMac{hostAvail: 20 * gib, vmAvail: 20 * gib}
	s, _ := useNode(t, u, useLoan{id: "loan", cpus: 4, ask: 11 * gib, used: fgib(10.6)})
	h := s.Snapshot().HoldLoans
	if h == nil || !h.CountsUse || len(h.Jobs) != 1 || h.Jobs[0].Used != fgib(10.6) {
		t.Fatalf("hold loans %+v", h)
	}
	b, _ := json.Marshal(h)
	if !strings.Contains(string(b), `"counts_use":true`) || !strings.Contains(string(b), `"used":`) {
		t.Fatalf("json %s", b)
	}
	// An older origin's reading of it: the fields are not there for it.
	var old struct {
		Open bool `json:"open"`
		Jobs []struct {
			Job string `json:"job"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(b, &old); err != nil || len(old.Jobs) != 1 {
		t.Fatalf("an older reader: %+v %v", old, err)
	}
}

// useOrigin is an origin ("here") with the Mac as a peer that lends.
func useOrigin(t *testing.T, peer func(now time.Time) proto.NodeState) (*sched, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t0}
	return schedAt(t, clk, "here", smallOrigin(t0), peer(t0)), clk
}

// TestHoldLoanUseOnTheOrigin: an origin judges a job of the class against
// the node with the loans' use given back too: its own loan by its own
// reading, another origin's by the node's report (jobs[].used). A node
// that does not report it (older) gets its other origins' loans judged as
// before: the class waits, and the reason names them.
func TestHoldLoanUseOnTheOrigin(t *testing.T) {
	mac := useMac{hostAvail: fgib(13.3), vmAvail: 24*gib - fgib(10.6)}
	// Its own loan.
	{
		var clk *fakeClock
		peer := func(now time.Time) proto.NodeState {
			n := mac
			if now.Equal(t0) {
				n.hostAvail, n.vmAvail = 20*gib, 18*gib
			}
			st := n.state(now)
			st.HoldLoans = &proto.HoldLoans{Open: true}
			return st
		}
		s, c := useOrigin(t, peer)
		clk = c
		pl := placed(t, s.Submit(newJob("loan", "x", 4, 11*gib, 2000, rerunnable(), onNode("there"))))
		if !pl.HoldLoan {
			t.Fatalf("the loan: %+v", pl)
		}
		for i := 0; i < 36; i++ {
			clk.Advance(10 * time.Second)
			s.UpdateJobUsage("loan", proto.Resources{CPUs: 3, Mem: fgib(10.6)})
		}
		st := peer(clk.Now())
		st.HoldLoans.Jobs = []proto.HoldLoan{{Job: "loan", Booked: proto.Resources{CPUs: 4, Mem: 11 * gib}, Asked: proto.Resources{CPUs: 4, Mem: 11 * gib}, VM: true}}
		st.AllocatedJobs, st.Allocated, st.Running = []string{"loan"}, proto.Resources{CPUs: 4, Mem: 11 * gib}, 1
		s.UpdateNode(st)
		if p := placed(t, s.Submit(gateJob(13*gib))); p.Node != "there" {
			t.Fatalf("the class's job: %+v", p)
		}
		// An older node refuses it all the same: the reason names the loan
		// and the node's version.
		if r := s.ClassBehindLoans("there", gateJob(13*gib).Spec); !strings.Contains(r, "1 job on its held room (loan)") ||
			!strings.Contains(r, "its kran (0.1.12-270-g7ceb99c) gives back for the class only their bookings") {
			t.Fatalf("an older node's refusal: %q", r)
		}
	}
	// Another origin's loan.
	for _, reported := range []bool{true, false} {
		peer := func(now time.Time) proto.NodeState {
			st := mac.state(now)
			l := proto.HoldLoan{Job: "x", Booked: proto.Resources{CPUs: 4, Mem: 11 * gib}, Asked: proto.Resources{CPUs: 4, Mem: 11 * gib}, VM: true}
			if reported {
				l.Used = fgib(10.6)
			}
			st.HoldLoans = &proto.HoldLoans{Open: true, Jobs: []proto.HoldLoan{l}, CountsUse: reported}
			st.AllocatedJobs, st.Allocated, st.Running = []string{"x"}, proto.Resources{CPUs: 4, Mem: 11 * gib}, 1
			return st
		}
		s, _ := useOrigin(t, peer)
		tk := s.Submit(gateJob(13 * gib))
		if reported {
			if p := placed(t, tk); p.Node != "there" {
				t.Fatalf("the class's job: %+v", p)
			}
			if r := s.ClassBehindLoans("there", gateJob(13*gib).Spec); r != "; there judged it with the 1 job on its held room (x) ended" {
				t.Fatalf("a new node's refusal: %q", r)
			}
			continue
		}
		pending(t, tk)
		if r := reason(s, "gate"); !strings.Contains(r, "counted with the 1 job on its held room (x) ended") {
			t.Fatalf("reason %q", r)
		}
	}
}

// TestHoldLoanWaitNamesTheDimension: a job that may borrow but exceeds the
// room a loan may take is told which dimension: CPUs where its estimate
// decides (2026-12-01: 4.3 CPUs against a 4-CPU hold waited with a
// sentence about memory), memory where that does, both where both do; on
// the origin and in the node's refusal.
func TestHoldLoanWaitNamesTheDimension(t *testing.T) {
	for _, c := range []struct {
		cpus      float64
		mem       int64
		want, not string
	}{
		{13, gib, "this job counts 13 CPUs where a loan may take 12 (a loan never", "GiB where a loan"},
		{2, 25 * gib, "this job counts 25.0 GiB where a loan may take 10.0 GiB (a loan never", "CPUs where a loan"},
		{13, 25 * gib, "this job counts 13 CPUs where a loan may take 12, and 25.0 GiB where a loan may take 10.0 GiB", ""},
	} {
		s, _ := lendingOrigin(t, true)
		pending(t, s.Submit(newJob("w", "x", c.cpus, c.mem, 300, remoteOnly(), rerun())))
		r := reason(s, "w")
		if !strings.Contains(r, c.want) || (c.not != "" && strings.Contains(r, c.not)) {
			t.Fatalf("%v CPUs, %s: reason %q", c.cpus, fmtBytes(c.mem), r)
		}
		n, clk := lendingNode(t, lendingHold())
		clk.Advance(4 * time.Minute)
		if ae := admitErr(t, n, newJob("w", "x", c.cpus, c.mem, 300, withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true }))); !strings.Contains(ae.Reason, c.want) {
			t.Fatalf("%v CPUs, %s: the node's refusal %q", c.cpus, fmtBytes(c.mem), ae.Reason)
		}
	}
}

// TestHoldLoanUsePlacedAfterTheSampleCountsNot (review of 2026-12-01, R1):
// the host's last sample (12.5 GiB available) was taken before an 11 GiB
// loan was placed; the loan then uses 10.6 GiB. The sample never saw that
// use and the loan's whole booking still counts as pending, so the class's
// job is judged with 11.5 GiB beside the reserve once the loan is gone:
// too little for 13 GiB. Counting the use as well admitted it.
func TestHoldLoanUsePlacedAfterTheSampleCountsNot(t *testing.T) {
	for _, returns := range []bool{false, true} {
		clk := &fakeClock{t0}
		s := New(Options{Origin: "there", Now: clk.Now, Logf: t.Logf}).(*sched)
		s.UpdateNode(self(useMac{hostAvail: 20 * gib, vmAvail: 18 * gib, returns: returns}.state(t0)))
		clk.Advance(2 * time.Minute)
		s.UpdateNode(self(useMac{hostAvail: fgib(12.5), vmAvail: 24 * gib, returns: returns}.state(clk.Now())))
		clk.Advance(time.Second)
		j := newJob("loan", "x", 4, 11*gib, 2000, withReq(func(r *proto.Requirements) { r.RerunEvicted, r.HoldLoan = true, true }))
		if pl, err := s.Admit(j, proto.RuntimeContainer); err != nil || !pl.HoldLoan {
			t.Fatalf("returns=%v: the loan: %+v %v", returns, pl, err)
		}
		for i := 0; i < 3; i++ {
			clk.Advance(time.Second)
			s.UpdateJobUsage("loan", proto.Resources{CPUs: 3, Mem: fgib(10.6)})
		}
		if ae := admitErr(t, s, gateJob(13*gib)); ae.Code != "busy" {
			t.Fatalf("returns=%v: %+v", returns, ae)
		}
		if ev := s.EndHoldLoans(); len(ev) != 0 {
			t.Fatalf("returns=%v: evictions %+v, want none", returns, ev)
		}
	}
}

// TestHoldLoanVMUseNotForANativeJob (review of 2026-12-01, R2): the host
// has 2.4 GiB beside its reserve and a loan in the VM uses 10.6 GiB. A
// native job of the class (9 GiB) gets nothing from the loan's pages,
// which the VM holds (where it hands freed memory back, only after the
// guest freed them): refused, whether the VM returns freed memory or not.
// A job of the class in the VM takes them: admitted (the gate's jobs are
// container jobs).
func TestHoldLoanVMUseNotForANativeJob(t *testing.T) {
	for _, returns := range []bool{false, true} {
		u := useMac{hostAvail: fgib(3.4), vmAvail: 24*gib - fgib(10.6), returns: returns}
		s, _ := useNode(t, u, useLoan{id: "loan", cpus: 4, ask: 11 * gib, used: fgib(10.6)})
		native := newJob("native", "z", 4, 9*gib, 1596, classJob())
		if _, err := s.Admit(native, proto.RuntimeNative); err == nil {
			t.Fatalf("returns=%v: a native job of the class admitted on the VM loan's pages", returns)
		}
		if ev := s.EndHoldLoans(); len(ev) != 0 {
			t.Fatalf("returns=%v: evictions %+v for a refused job", returns, ev)
		}
		if _, err := s.Admit(newJob("gate", "z", 4, 9*gib, 1596, classJob()), proto.RuntimeContainer); err != nil {
			t.Fatalf("returns=%v: the class's job in the VM: %v", returns, err)
		}
	}
}

// TestHoldLoanThreeLoansOnlyTheNeededOneEnds (review of 2026-12-01, R3):
// three loans, the oldest using 10 GiB and two newer ones 0.5 each. With
// 10.5 GiB beside the reserve only the oldest is needed, and only it ends,
// although the newer ones are picked first; with 1.5 GiB the job does not
// fit even with all three gone: refused, and none ends.
func TestHoldLoanThreeLoansOnlyTheNeededOneEnds(t *testing.T) {
	loans := []useLoan{{id: "a-old", cpus: 2, ask: 11 * gib, used: 10 * gib}, {id: "b-mid", cpus: 2, ask: 4 * gib, used: gib / 2},
		{id: "c-new", cpus: 2, ask: 4 * gib, used: gib / 2}}
	base := useMac{vmAvail: 16 * gib, hold: proto.Resources{CPUs: 6, Mem: 24 * gib}, startHost: 24 * gib, startVM: 22 * gib}
	for run := 0; run < 3; run++ {
		u := base
		u.hostAvail = fgib(11.5)
		s, _ := useNode(t, u, loans...)
		if _, err := s.Admit(newJob("gate", "z", 4, 13*gib, 1596, classJob()), proto.RuntimeContainer); err != nil {
			t.Fatalf("run %d: the class's job: %v", run, err)
		}
		if got := endedIDs(s.EndHoldLoans()); len(got) != 1 || got[0] != "a-old" {
			t.Fatalf("run %d: ended %v, want only a-old", run, got)
		}
	}
	u := base
	u.hostAvail = fgib(2.5)
	s, _ := useNode(t, u, loans...)
	ae := admitErr(t, s, newJob("gate", "z", 4, 13*gib, 1596, classJob()))
	if ae.Code != "busy" || !strings.Contains(ae.Reason, "counted with the 3 jobs on its held room (a-old, b-mid, c-new) ended") {
		t.Fatalf("%+v", ae)
	}
	if ev := s.EndHoldLoans(); len(ev) != 0 {
		t.Fatalf("evictions %+v, want none", ev)
	}
}
