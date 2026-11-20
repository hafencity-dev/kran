package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Held room lent to jobs that may be started again (SPEC §6.12,
// [accept.hold] lend_to_restartable). A job outside a node's hold class
// that fits only with the held room may run there "on loan": it counts
// inside the held room (held = hold − class bookings − loans), and a job of
// the class is placed and admitted as if the loans were not there. When
// the class's job does not fit beside them, the node ends as many loans as
// it needs at once, newest first (the least work lost), and their origins
// start them again in front of their queues.

// loanRec is one loan in a node's view: its ID there, its booking and ask,
// whether it runs in the node's VM, when it was placed (zero: a loan of
// another origin, as the node reports it), since when it is being ended
// (zero: it is not), and this scheduler's allocation of it (nil: another
// origin's).
type loanRec struct {
	id            string
	booked, asked proto.Resources
	vm            bool
	at, ending    time.Time
	a             *allocation
}

// loanable reports whether a job may borrow a hold's room by what the
// job is: it may run on lent memory (it may be started again, forwards no
// input and is not firm), the node has not ended it for its class
// MaxHoldEvictions times, and it is estimated to end within the rule's
// bound.
func loanable(mayBorrow bool, holdEvicted int, dur float64, l *proto.HoldLend) bool {
	return l != nil && mayBorrow && holdEvicted < proto.MaxHoldEvictions && dur > 0 && dur <= l.MaxRun
}

// holdLend is the node's lending rule (nil: its hold lends nothing).
func holdLend(st proto.NodeState) *proto.HoldLend {
	if r := st.AcceptRule; r != nil && r.Hold != nil {
		return r.Hold.Lend
	}
	return nil
}

// mayLoan reports whether this scheduler may place j on v's held room: a
// peer that lends it now by its report, and a job it lends to.
func (s *sched) mayLoan(j *sjob, v *nodeView) bool {
	if v.self || v.base != nil {
		return false
	}
	st := v.e.st
	if st.HoldLoans == nil || !st.HoldLoans.Open {
		return false
	}
	return loanable(j.mayBorrow, j.req.HoldEvicted, j.est.Duration, holdLend(st))
}

// collectLoans fills v.loans and v.loanUse: this scheduler's own loans
// there and those the node reports that are not its own. Callers hold s.mu.
func (v *nodeView) collectLoans() {
	reported := map[string]proto.HoldLoan{}
	if h := v.e.st.HoldLoans; h != nil && !v.self {
		for _, l := range h.Jobs {
			reported[l.Job] = l
		}
	}
	own := map[string]bool{}
	for _, a := range v.e.allocs {
		r, isReported := reported[a.reportID()]
		if !a.holdLoan && !isReported {
			continue
		}
		own[a.reportID()] = true
		l := loanRec{id: a.reportID(), booked: a.book, asked: a.res, vm: a.vm && v.vm != nil, at: a.at, ending: a.ending, a: a}
		if isReported && !r.Ending.IsZero() {
			l.ending = r.Ending
		}
		v.loans = append(v.loans, l)
	}
	for id, r := range reported {
		if own[id] {
			continue
		}
		v.loans = append(v.loans, loanRec{id: id, booked: r.Booked, asked: r.Asked, vm: r.VM && v.vm != nil, ending: r.Ending})
	}
	sort.Slice(v.loans, func(i, k int) bool { return v.loans[i].id < v.loans[k].id })
	v.loanUse = proto.Resources{}
	for _, l := range v.loans {
		v.loanUse.CPUs += l.booked.CPUs
		v.loanUse.Mem += l.booked.Mem
	}
}

// without is a copy of the view in which the loans pick selects are not
// there: their bookings go back to the ledger, the asks and the CPUs, and
// their memory to the live figure of the pool that holds it (a loan in
// the node's VM gives it back to the VM, which keeps the pages, not to the
// host's live memory). Callers hold s.mu.
func (v *nodeView) without(pick func(loanRec) bool) *nodeView {
	w := *v
	if v.vm != nil {
		vp := *v.vm
		w.vm = &vp
	}
	w.loans, w.loanUse, w.class, w.base = nil, proto.Resources{}, nil, nil
	gone := map[*allocation]bool{}
	for _, l := range v.loans {
		if !pick(l) {
			w.loans = append(w.loans, l)
			w.loanUse.CPUs += l.booked.CPUs
			w.loanUse.Mem += l.booked.Mem
			continue
		}
		if l.a != nil {
			gone[l.a] = true
		}
		w.running--
		if l.vm && w.vm != nil {
			giveBack(w.vm, l, true)
			giveBack(&w.host, l, false)
		} else {
			giveBack(&w.host, l, true)
		}
	}
	w.allocs = nil
	for _, a := range v.allocs {
		if !gone[a] {
			w.allocs = append(w.allocs, a)
		}
	}
	w.running = max(0, w.running)
	return &w
}

func giveBack(p *pool, l loanRec, live bool) {
	p.allocCPU -= l.booked.CPUs
	p.allocMem -= l.booked.Mem
	p.askCPU -= l.asked.CPUs
	p.askMem -= l.asked.Mem
	if !live {
		return
	}
	if p.liveMem < unlimited {
		p.liveMem += l.booked.Mem
	}
	if p.liveAsk < unlimited {
		p.liveAsk += l.asked.Mem
	}
}

// forClass is the view a job of the node's hold class is judged against:
// the node without its loans (they end when the class needs the room).
func (v *nodeView) forClass() *nodeView {
	if v.class != nil {
		return v.class
	}
	return v
}

// holdLendState says whether this node lends its held room now, and why
// not (SPEC §6.12): only where its hold lends, while no job of the class
// runs here and none has for the rule's quiet time, and while every
// connected linked machine gives loans back for the class. Callers hold
// s.mu.
func (s *sched) holdLendState(now time.Time) (bool, string) {
	e := s.nodes[s.opts.Origin]
	if e == nil {
		return false, ""
	}
	l := holdLend(e.st)
	if l == nil {
		return false, "its accept.hold does not lend (lend_to_restartable is off)"
	}
	if who := s.peerWithoutLoans(); who != "" {
		return false, who
	}
	for _, a := range e.allocs {
		if ofClass(e.st, a) {
			return false, "a job of the class runs here"
		}
	}
	quiet := time.Duration(l.Quiet * float64(time.Second))
	if since := now.Sub(s.classQuiet); since < quiet {
		return false, fmt.Sprintf("no job of the class for %s yet; lends again at %s (after %s without one)",
			fmtDur(since.Seconds()), s.classQuiet.Add(quiet).UTC().Format("15:04:05Z"), fmtDur(quiet.Seconds()))
	}
	return true, ""
}

// ofClass reports whether an allocation is a job of its node's hold class:
// as it was admitted or placed, or by its facts against the node's rule
// now. A job restored after a restart or an upgrade (Restore: whatever
// version admitted it) carries its facts, not that judgement; its labels,
// pin and owner are kept in the node's record of it since accept rules
// (SPEC §6.11). A record older than that keeps none: such a job is judged
// outside the class, as the node's admission judges a job whose origin
// does not say its labels; its booking still counts, so no loan takes its
// room.
func ofClass(st proto.NodeState, a *allocation) bool {
	return a.holdClass || inHoldClass(st, a.facts)
}

// peerWithoutLoans names a connected linked machine whose kran does not
// give loans back for a job of the class: its class jobs would see the
// loans as taken room ("" when there is none).
func (s *sched) peerWithoutLoans() string {
	names := make([]string, 0, len(s.nodes))
	for n := range s.nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		e := s.nodes[n]
		if n == s.opts.Origin || e.st.Status == proto.NodeOffline || e.st.Info.Name == "" || e.st.KnowsHoldLoans {
			continue
		}
		v := e.st.Info.Version
		if v == "" {
			v = "an older version"
		}
		return fmt.Sprintf("%s runs kran %s, which would not see lent held room as free for the class", n, v)
	}
	return ""
}

// EndHoldLoans returns, once each, the loans this node ends now and why:
// those Admit picked for a job of the class, and all of them while a
// connected linked machine does not know loans or while its hold no longer
// lends (a restart with the setting off).
func (s *sched) EndHoldLoans() []HoldEviction {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.nodes[s.opts.Origin]
	if e == nil {
		return nil
	}
	now := s.opts.Now()
	why := s.peerWithoutLoans()
	if holdLend(e.st) == nil {
		why = "its accept.hold no longer lends"
	}
	var out []HoldEviction
	changed := false
	for _, a := range e.allocs {
		if !a.holdLoan {
			continue
		}
		if a.ending.IsZero() && why != "" {
			a.ending, a.endWhy = now, why
			changed = true
		}
		if !a.ending.IsZero() && !a.endTold {
			a.endTold = true
			out = append(out, HoldEviction{Job: a.reportID(), Why: a.endWhy})
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Job < out[k].Job })
	if changed {
		s.dispatch(now)
	}
	return out
}

// loansOf is what the node reports of its loans (SPEC §6.12).
func (v *nodeView) loansReport() []proto.HoldLoan {
	var out []proto.HoldLoan
	for _, l := range v.loans {
		out = append(out, proto.HoldLoan{Job: l.id, Booked: l.booked, Asked: l.asked, VM: l.vm, Ending: l.ending})
	}
	return out
}

// classVictims picks the loans to end so that a job of the class needing
// cpu and mem in rt fits (SPEC §6.12): none when it fits beside them, else
// the newest first (they have done the least work), one at a time, until
// it fits. Loans already being ended count as gone. ok is false when it
// would not fit even without every loan.
func (v *nodeView) classVictims(rt rtView, cpu float64, mem int64, ak ask) (victims []loanRec, rest *nodeView, ok bool) {
	ending := func(l loanRec) bool { return !l.ending.IsZero() }
	rest = v.without(ending)
	if rest.fits(rt, cpu, mem, ak, false) {
		return nil, rest, true
	}
	cands := append([]loanRec(nil), rest.loans...)
	sort.SliceStable(cands, func(i, k int) bool {
		if !cands[i].at.Equal(cands[k].at) {
			return cands[i].at.After(cands[k].at)
		}
		return cands[i].id > cands[k].id
	})
	gone := map[string]bool{}
	for _, l := range cands {
		victims = append(victims, l)
		gone[l.id] = true
		w := rest.without(func(x loanRec) bool { return gone[x.id] })
		if w.fits(rt, cpu, mem, ak, false) {
			return victims, w, true
		}
	}
	return nil, rest, false
}

// loanWords says, after "<node> … holds … back for jobs with …", whether
// and when the node lends that room to this job (SPEC §6.12): "" where its
// hold lends nothing.
func loanWords(j *sjob, st proto.NodeState) string {
	l := holdLend(st)
	if l == nil {
		return ""
	}
	switch {
	case !j.mayBorrow:
		return "; it lends that room only to jobs that may be started again (kran run --rerun-evicted, not --firm)"
	case j.req.HoldEvicted >= proto.MaxHoldEvictions:
		return fmt.Sprintf("; this job was ended there %d times for the class, so it waits for room outside the hold", j.req.HoldEvicted)
	case j.est.Duration <= 0 || j.est.Duration > l.MaxRun:
		return fmt.Sprintf("; it lends that room only to jobs estimated to end within %s (this one: %s)", fmtDur(l.MaxRun), fmtDur(j.est.Duration))
	case st.HoldLoans == nil:
		return ""
	case !st.HoldLoans.Open && st.HoldLoans.Why != "":
		return "; it lends that room to no job now: " + st.HoldLoans.Why
	}
	return ""
}

func slicesFilter[T any](in []T, keep func(T) bool) []T {
	var out []T
	for _, x := range in {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
