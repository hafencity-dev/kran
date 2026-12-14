package scheduler

import (
	"fmt"
	"maps"
	"math"
	"sort"
	"strings"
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
//
// A job a node ended proto.MaxHoldEvictions times for its class is lent the
// held room only on a final loan: while no job of the class runs there,
// waits for it (in the node's queue, the origin's, or refused there within
// the hold's quiet time) and no other final loan runs there; the class
// does not end it before the rule's lend_max_run has passed since it was
// placed, whatever its estimate, and may end it as any loan from then on
// (SPEC §6.12). A job ended on a final loan, or whose ended attempt ran
// lend_max_run or longer, gets none. Measured on devmac (2026-12-05): two
// jobs ended twice there waited 1h40m+ for room outside the hold while no
// job of the class ran or waited there.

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
	// repo and rt: the workspace slot it holds there (its repository, in
	// its runtime's slot location; SPEC §6.7).
	repo string
	rt   proto.RuntimeKind
	// used is what it uses now by the node's reading (0: none): the pages
	// it gives back when it ends (SPEC §6.12).
	used int64
	// final: a final loan, which the class does not end; until: its
	// estimated end, what a job of the class waits for.
	final bool
	until time.Time
}

// loanUsed is the memory a loan uses now by the last reading of it (its
// own reading, else the node's report of it; 0: neither). Not capped at
// its booking: it gives back the pages it holds, also beyond its booking.
func loanUsed(a *allocation, reported int64) int64 {
	if a != nil && a.live != nil {
		return max(0, a.live.Mem)
	}
	return max(0, reported)
}

// loanable reports whether a job may borrow a hold's room by what the
// job is: it may run on lent memory (it may be started again, forwards no
// input and is not firm) and it is estimated to end within the rule's
// bound. One the node ended MaxHoldEvictions times for its class borrows
// only on a final loan (finalLoan).
func loanable(mayBorrow bool, dur float64, l *proto.HoldLend) bool {
	return l != nil && mayBorrow && dur > 0 && dur <= l.MaxRun
}

// finalLoan reports whether a job that borrows a hold's room does so on a
// final loan: the node ended it MaxHoldEvictions times for its class.
func finalLoan(holdEvicted int) bool { return holdEvicted == proto.MaxHoldEvictions }

// holdBarred says why a job is lent no held room at all by what its hold
// ends were ("" when it may borrow, SPEC §6.12): one ended on a final loan
// (beyond MaxHoldEvictions), and one ended MaxHoldEvictions times whose
// ended attempt ran lend_max_run or longer (its estimate does not bound
// it: a final loan would keep the class out for all of lend_max_run).
func holdBarred(req proto.Requirements, l *proto.HoldLend) string {
	switch {
	case l == nil:
		return ""
	case req.HoldEvicted > proto.MaxHoldEvictions:
		return fmt.Sprintf("; this job was ended there %d times for the class, the last time on a final loan after lend_max_run, so it waits for room outside the hold", req.HoldEvicted)
	case finalLoan(req.HoldEvicted) && req.HoldEvictedRan >= l.MaxRun:
		return fmt.Sprintf("; this job was ended there %d times for the class after an attempt had run %s, not less than lend_max_run (%s), so it waits for room outside the hold",
			req.HoldEvicted, fmtDur(req.HoldEvictedRan), fmtDur(l.MaxRun))
	}
	return ""
}

// finalMaxRun is how long the class may not end a final loan on a node
// with st: its rule's lend_max_run (the default where it no longer lends).
func finalMaxRun(st proto.NodeState) time.Duration {
	if l := holdLend(st); l != nil {
		return time.Duration(l.MaxRun * float64(time.Second))
	}
	return time.Duration(proto.DefaultHoldLendMaxRun * float64(time.Second))
}

// finalUntil is from when the class may end a's final loan: lend_max_run
// after it was placed.
func finalUntil(a *allocation, st proto.NodeState) time.Time { return a.finalFrom.Add(finalMaxRun(st)) }

// finalHeld reports whether a is a final loan the class may not end yet.
func finalHeld(a *allocation, st proto.NodeState, now time.Time) bool {
	return a.finalLoan && now.Before(finalUntil(a, st))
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
	if !loanable(j.mayBorrow, j.est.Duration, holdLend(st)) || holdBarred(j.req, holdLend(st)) != "" {
		return false
	}
	return !finalLoan(j.req.HoldEvicted) || s.finalWhyNot(j, v) == ""
}

// finalWhyNot says why v does not take j on a final loan now ("" when it
// does, SPEC §6.12): the node says it takes one (hold_loans.final_open: no
// job of its class runs there, waits in its queue or was refused there
// lately), this scheduler books no job of the class there, and no job of
// the class waits in this scheduler's queue that may run there. Callers
// hold s.mu.
func (s *sched) finalWhyNot(j *sjob, v *nodeView) string {
	h := v.e.st.HoldLoans
	switch {
	case h == nil || (!h.FinalOpen && h.FinalWhy == ""):
		ver := v.e.st.Info.Version
		if ver == "" {
			ver = "an older version"
		}
		return fmt.Sprintf("%s runs kran %s, which takes no such job there", v.name, ver)
	case !h.FinalOpen:
		return h.FinalWhy
	case v.classUse.CPUs > 0 || v.classUse.Mem > 0:
		return "a job of the class is booked there"
	}
	for _, l := range v.loans {
		if l.final || (l.a != nil && l.a.finalLoan) {
			return "job " + l.id + " runs there on a final loan (one at a time)"
		}
	}
	if id := s.classWaiting(v.e.st, v.name, j.id); id != "" {
		return "job " + id + " of the class waits for it here"
	}
	return ""
}

// classWaiting names a job of st's hold class in this scheduler's queue,
// other than except, that may run on node ("" when none waits). Callers
// hold s.mu.
func (s *sched) classWaiting(st proto.NodeState, node, except string) string {
	ids := make([]string, 0, len(s.jobs))
	for id, w := range s.jobs {
		if id != except && w.alloc == nil && inHoldClass(st, w.accept) && s.policyAllows(w, node) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	return ids[0]
}

// finalLoanState says whether this node takes a job it ended
// MaxHoldEvictions times for its class on a final loan now, and why not
// (SPEC §6.12): where it lends now, no job of the class runs here or waits
// in its queue, none was refused here within the hold's quiet time (a
// refused job of another origin may still wait for the room), and no
// final loan ended here within it. Callers hold s.mu.
func (s *sched) finalLoanState(now time.Time) (bool, string) {
	open, why := s.holdLendState(now)
	if !open {
		if why == "" {
			why = "it lends no held room now"
		}
		return false, why
	}
	e := s.nodes[s.opts.Origin]
	var finals []string
	for _, a := range e.allocs {
		if a.finalLoan {
			finals = append(finals, a.reportID())
		}
	}
	if len(finals) > 0 {
		// One at a time: the class waits for one final loan at most.
		sort.Strings(finals)
		return false, "job " + finals[0] + " runs there on a final loan (one at a time)"
	}
	ids := make([]string, 0, len(e.allocs))
	for id, a := range e.allocs {
		if ofClass(e.st, a) {
			ids = append(ids, id)
		}
	}
	if len(ids) > 0 {
		sort.Strings(ids)
		return false, "job " + ids[0] + " of the class runs there"
	}
	if id := s.classWaiting(e.st, s.opts.Origin, ""); id != "" {
		return false, "job " + id + " of the class waits for it there"
	}
	if l := holdLend(e.st); l != nil {
		quiet := time.Duration(l.Quiet * float64(time.Second))
		if since := now.Sub(s.classRefused); !s.classRefused.IsZero() && since < quiet {
			return false, fmt.Sprintf("a job of the class was refused there %s ago and may still wait for it; takes one again at %s (after %s without such a refusal)",
				fmtDur(since.Seconds()), s.classRefused.Add(quiet).UTC().Format("15:04:05Z"), fmtDur(quiet.Seconds()))
		}
		if since := now.Sub(s.finalEnded); !s.finalEnded.IsZero() && since < quiet {
			// A job of the class at an origin whose own view kept it from
			// asking here is never seen: after each final loan it gets
			// the room first, so final loans never follow one another
			// ahead of it.
			return false, fmt.Sprintf("a final loan ended there %s ago, and a job of the class waiting elsewhere gets the room first; takes one again at %s",
				fmtDur(since.Seconds()), s.finalEnded.Add(quiet).UTC().Format("15:04:05Z"))
		}
	}
	return true, ""
}

// yielded is the end of a final loan's protection (SPEC §6.12): until
// (placed + lend_max_run), or grace after the arrival of a job of the class
// that waits for its room where that is earlier. The grace counts from the
// arrival or the loan's placement, whichever is later (a job that waited
// long elsewhere gives a loan placed after it no less than the grace), and
// never past until. A zero until (a report without one) stays zero: such a
// loan is never held; a zero arrival is no arrival; a node that sends no
// grace (zero: it does not yield) keeps until.
func yielded(until, arrival time.Time, grace, maxRun time.Duration) time.Time {
	if until.IsZero() || arrival.IsZero() || grace <= 0 {
		return until
	}
	if placed := until.Add(-maxRun); arrival.Before(placed) {
		arrival = placed
	}
	if y := arrival.Add(grace); y.Before(until) {
		return y
	}
	return until
}

// graceOf is lend_yield_grace of a rule (zero: the node does not yield,
// as an older kran).
func graceOf(l *proto.HoldLend) time.Duration {
	if l == nil || l.YieldGrace <= 0 {
		return 0
	}
	return time.Duration(l.YieldGrace * float64(time.Second))
}

// yieldViews applies to the views, for the class job j, the end its own
// arrival sets on the final loans (SPEC §6.12): per job, as the node judges
// the job it is sent. undo(node) puts back every view the job was not
// placed on. Callers hold s.mu.
func (s *sched) yieldViews(j *sjob, views map[string]*nodeView, now time.Time) (undo func(placedOn string)) {
	type saved struct {
		v     *nodeView
		loans []loanRec
		class *nodeView
	}
	var all []saved
	for _, v := range views {
		st := v.e.st
		l := holdLend(st)
		if graceOf(l) <= 0 || !inHoldClass(st, j.accept) || !s.policyAllows(j, v.name) {
			continue
		}
		changed := false
		sv := saved{v: v, loans: append([]loanRec(nil), v.loans...), class: v.class}
		for i := range v.loans {
			if !v.loans[i].final {
				continue
			}
			nu := yielded(v.loans[i].until, j.queuedAt, graceOf(l), finalMaxRun(st))
			if nu.Equal(v.loans[i].until) {
				continue
			}
			v.loans[i].until, v.loans[i].final = nu, now.Before(nu)
			changed = true
		}
		if !changed {
			continue
		}
		if v.class != nil || len(v.endable()) > 0 {
			v.class = v.without(notFinal)
			v.class.base = v
		}
		all = append(all, sv)
	}
	return func(placedOn string) {
		for _, sv := range all {
			if sv.v.name == placedOn {
				continue
			}
			sv.v.loans, sv.v.class = sv.loans, sv.class
		}
	}
}

// finalReported reports whether a final loan the node reports with until
// is still one the class may not end: a report without until (zero) never
// is, so no report keeps the class out for good.
func finalReported(until, now time.Time) bool { return !until.IsZero() && now.Before(until) }

// collectLoans fills v.loans and v.loanUse: this scheduler's own loans
// there and those the node reports that are not its own. A final loan is
// final (the class waits for it) only until lend_max_run after it was
// placed; then it is a loan as any other. Callers hold s.mu.
func (v *nodeView) collectLoans(now, arrival time.Time) {
	type reportedLoan struct {
		proto.HoldLoan
		final bool
	}
	// The node's own judgement of the job being admitted (arrival; zero
	// otherwise): per class job elsewhere (yieldViews).
	grace, maxRun := graceOf(holdLend(v.e.st)), finalMaxRun(v.e.st)
	reported := map[string]reportedLoan{}
	if h := v.e.st.HoldLoans; h != nil && !v.self {
		for _, l := range h.Jobs {
			reported[l.Job] = reportedLoan{HoldLoan: l}
		}
		// Final loans (SPEC §6.12): inside the held room, but the class
		// waits for them.
		for _, l := range h.Final {
			reported[l.Job] = reportedLoan{HoldLoan: l, final: true}
		}
	}
	own := map[string]bool{}
	for _, a := range v.e.allocs {
		r, isReported := reported[a.reportID()]
		if !a.holdLoan && !isReported {
			continue
		}
		own[a.reportID()] = true
		l := loanRec{id: a.reportID(), booked: a.book, asked: a.res, vm: a.vm && v.vm != nil, at: a.at, ending: a.ending, a: a,
			repo: a.repo, rt: a.rt, used: loanUsed(a, r.Used)}
		switch {
		case a.finalLoan:
			// Its clock started at placement here; the node's starts at
			// its admission, after the workspace scan: the later of the
			// two, once the node reports it, so a job of the class is not
			// sent there to be refused while the node still keeps it.
			l.until = finalUntil(a, v.e.st)
			if r.final && r.Until.After(l.until) {
				l.until = r.Until
			}
			l.until = yielded(l.until, arrival, grace, maxRun)
			l.final = now.Before(l.until)
		case r.final:
			// Placed here before a restart that lost the word: the
			// node's report says until when (none: not final).
			l.until = yielded(r.Until, arrival, grace, maxRun)
			l.final = finalReported(l.until, now)
		}
		if isReported && !r.Ending.IsZero() {
			l.ending = r.Ending
		}
		v.loans = append(v.loans, l)
	}
	for id, r := range reported {
		if own[id] {
			continue
		}
		until := yielded(r.Until, arrival, grace, maxRun)
		v.loans = append(v.loans, loanRec{id: id, booked: r.Booked, asked: r.Asked, vm: r.VM && v.vm != nil, ending: r.Ending,
			repo: r.Repo, rt: r.Runtime, used: loanUsed(nil, r.Used), final: r.final && finalReported(until, now), until: until})
	}
	sort.Slice(v.loans, func(i, k int) bool { return v.loans[i].id < v.loans[k].id })
	v.loanUse = proto.Resources{}
	for _, l := range v.loans {
		v.loanUse.CPUs += l.booked.CPUs
		v.loanUse.Mem += l.booked.Mem
	}
}

// endable are the loans of a view that a job of the class may end: all
// but the final loans (SPEC §6.12).
func (v *nodeView) endable() []loanRec {
	return slicesFilter(v.loans, func(l loanRec) bool { return !l.final })
}

// notFinal picks, for without, every loan the class may end.
func notFinal(l loanRec) bool { return !l.final }

// without is a copy of the view in which the loans pick selects are not
// there: their bookings go back to the ledger, the asks and the CPUs, and
// their memory to the live figure of the pool that holds it. What a loan
// uses comes back too (SPEC §6.12): a loan on the host gives the host's
// live figure what it uses, also beyond its booking; a loan in the node's
// VM gives the VM its booking or its use, whichever is more, and jobs in
// the VM what it uses, as pages the VM holds and hands to its next jobs
// first, which take that much less from the host (liveInputs.reuse); a
// job on the host gets nothing from them, also where the VM hands freed
// memory back (it does so only after the guest freed it). Use counts only
// for a loan placed before the host's sample: the sample did not see a
// later one's use, and its whole booking is still counted as pending
// (pendingMem). Callers hold s.mu.
func (v *nodeView) without(pick func(loanRec) bool) *nodeView {
	w := *v
	if v.vm != nil {
		vp := *v.vm
		w.vm = &vp
	}
	w.loans, w.loanUse, w.class, w.base = nil, proto.Resources{}, nil, nil
	w.slotsGiven = maps.Clone(v.slotsGiven)
	if w.slotsGiven == nil {
		w.slotsGiven = map[string]int{}
	}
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
		// Every bound a loan holds goes back (SPEC §6.12): the job count
		// (accept.max_jobs), its workspace slot, and its room.
		w.running--
		if l.repo != "" {
			if loc := v.slotLoc(l.rt); loc != "" {
				w.slotsGiven[l.repo+"\x00"+loc]++
			}
		}
		// Its use is in the host's sample only if it was placed before it
		// (another origin's loan comes with the sample it was read in).
		used := l.used
		if l.a != nil && w.liveIn.ok && !l.a.at.Before(w.liveIn.mt) {
			used = 0
		}
		if l.vm && w.vm != nil {
			giveBack(w.vm, l, true)
			// Inside the VM it gives back its booking, or what it uses
			// where that is more (its pages are in the VM's available
			// memory).
			vmLive := w.vm.liveMem < unlimited
			if over := used - l.booked.Mem; over > 0 && vmLive {
				w.vm.liveMem += over
			}
			if over := used - l.asked.Mem; over > 0 && w.vm.liveAsk < unlimited {
				w.vm.liveAsk += over
			}
			// The host gets back what it uses, beyond what is given back
			// below already.
			already := int64(0)
			if l.a != nil && w.liveIn.ok {
				// What it has not used yet comes off the host's live
				// figure and claims the VM's growth (and may set the guard):
				// computed again below without it (review R9).
				w.liveIn.pendingVM -= pendingMem(l.a, w.liveIn.mt, v.self)
				w.liveIn.pendingVMAsk -= pendingAskMem(l.a, w.liveIn.mt, v.self)
				giveBack(&w.host, l, false)
				if vmLive {
					w.vm.livePending = max(0, w.vm.livePending-pendingMem(l.a, w.liveIn.mt, false))
				}
			} else {
				// Another origin's loan as the node reports it: charged to
				// the host in full only while the guard is on.
				giveBack(&w.host, l, v.vmGuard != guardNone)
				if v.vmGuard != guardNone {
					// Its booking went back to the live figure, its ask to
					// the figure by asks: only use beyond the larger of
					// them is more (never counted twice).
					already = max(l.booked.Mem, l.asked.Mem)
				}
			}
			if vmLive {
				w.vm.liveAvail = w.vm.liveMem + w.vm.livePending
			}
			if back := used - already; back > 0 && w.liveIn.ok {
				w.liveIn.reuse += back
			}
		} else {
			if l.a != nil && w.liveIn.ok {
				w.liveIn.pending -= pendingMem(l.a, w.liveIn.mt, v.self)
				w.liveIn.pendingAsk -= pendingAskMem(l.a, w.liveIn.mt, v.self)
				// Its used part is in the available memory: it comes back
				// when it ends.
				giveBack(&w.host, loanRec{booked: l.booked, asked: l.asked}, false)
				w.host.liveMem += l.booked.Mem - pendingMem(l.a, w.liveIn.mt, v.self)
				w.host.liveAsk += l.asked.Mem - pendingAskMem(l.a, w.liveIn.mt, v.self)
			} else {
				giveBack(&w.host, l, true)
			}
			// What it uses beyond its booking (its ask) comes back as well.
			if over := used - l.booked.Mem; over > 0 && w.host.liveMem < unlimited {
				w.host.liveMem += over
			}
			if over := used - l.asked.Mem; over > 0 && w.host.liveAsk < unlimited {
				w.host.liveAsk += over
			}
		}
	}
	if w.liveIn.ok && w.liveIn != v.liveIn {
		// The host's live figure, the VM's guard and its growth claim
		// without those loans' pending memory and with what they use given
		// back, as a delta on what this pass already took (review R9).
		before, after := v.liveIn.compute(), w.liveIn.compute()
		w.vmGuard = after.guard
		w.vmGrow += after.grow - before.grow
		w.vmClaimed += after.claimed - before.claimed
		w.vmReuse = max(0, w.vmReuse+after.reuse-before.reuse)
		if w.host.liveMem < unlimited {
			w.host.liveMem += after.live - before.live
		}
		if w.host.liveAsk < unlimited {
			w.host.liveAsk += after.liveAsk - before.liveAsk
		}
		w.host.livePending += after.pending - before.pending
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
			// A class job runs: the room it does not book stays lent, less
			// what one more side of the class would take (sideReserve), to
			// jobs that end when the class needs it. Holding all of it for
			// what cannot start left a devmac's VM idle beside waiting
			// jobs (2026-11-27).
			return true, ""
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
		if !a.holdLoan || (a.ending.IsZero() && finalHeld(a, e.st, now)) {
			// A final loan is not ended before lend_max_run since it was
			// placed (SPEC §6.12): its room is not the class's till then,
			// so neither a linked machine that does not know loans nor a
			// hold that stopped lending is a reason to end it.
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

// loansReport is what the node reports of its loans (SPEC §6.12): those
// the class may end, and the final loans apart, each with its estimated
// end.
func (v *nodeView) loansReport() (jobs, final []proto.HoldLoan) {
	for _, l := range v.loans {
		r := proto.HoldLoan{Job: l.id, Booked: l.booked, Asked: l.asked, VM: l.vm, Ending: l.ending, Repo: l.repo, Runtime: l.rt,
			Used: l.used}
		if l.final {
			r.Until = l.until
			final = append(final, r)
			continue
		}
		jobs = append(jobs, r)
	}
	return jobs, final
}

// classVictims picks the loans to end so that a job of the class needing
// cpu and mem in rt (of repository repo) fits (SPEC §6.12): none when it
// fits beside them, else one at a time until it fits. While its
// repository has no free workspace slot, the newest loan holding such a
// slot goes first; else the newest loan (it has done the least work).
// Every bound a loan holds is given back with it: room, asks, live
// memory, the job count (accept.max_jobs) and its slot. Loans already
// being ended count as gone: their room went to the class's job that ended
// them, and the node starts that job's command only once they are gone
// (the target side). Loans that stay are judged at their ask for CPUs:
// one booked low while it waits on its sync may grow back to its ask under
// the class (review R6). ok is false when the job would not fit even
// without every loan.
func (v *nodeView) classVictims(rt rtView, cpu float64, mem int64, ak ask, repo string) (victims []loanRec, rest *nodeView, ok bool) {
	ending := func(l loanRec) bool { return !l.ending.IsZero() }
	rest = v.without(ending)
	slotOK := func(w *nodeView) bool {
		free, _ := w.slotsFree(repo, rt)
		return free > 0
	}
	fitsBeside := func(w *nodeView) bool {
		return w.loansAtAsk().fits(rt, cpu, mem, ak, false) && slotOK(w)
	}
	if fitsBeside(rest) {
		return nil, rest, true
	}
	cands := rest.endable() // a final loan only from lend_max_run after it was placed
	sort.SliceStable(cands, func(i, k int) bool {
		if !cands[i].at.Equal(cands[k].at) {
			return cands[i].at.After(cands[k].at)
		}
		return cands[i].id > cands[k].id
	})
	gone := map[string]bool{}
	w := rest
	for len(gone) < len(cands) {
		var pick *loanRec
		if !slotOK(w) {
			loc := rest.slotLoc(rt.rt.Kind)
			for i := range cands {
				if l := &cands[i]; !gone[l.id] && l.repo == repo && rest.slotLoc(l.rt) == loc {
					pick = l
					break
				}
			}
		}
		if pick == nil {
			for i := range cands {
				if !gone[cands[i].id] {
					pick = &cands[i]
					break
				}
			}
		}
		victims = append(victims, *pick)
		gone[pick.id] = true
		w = rest.without(func(x loanRec) bool { return gone[x.id] })
		if fitsBeside(w) {
			// A loan picked earlier that the job does not need beside the
			// later ones stays (a newer loan using little was picked before
			// an older one using much): no loan ends for nothing.
			for i := 0; i < len(victims)-1; {
				delete(gone, victims[i].id)
				if w2 := rest.without(func(x loanRec) bool { return gone[x.id] }); fitsBeside(w2) {
					victims, w = append(victims[:i:i], victims[i+1:]...), w2
					continue
				}
				gone[victims[i].id] = true
				i++
			}
			return victims, w, true
		}
	}
	return nil, rest, false
}

// loansAtAsk is the view with the loans it still counts booked at their
// ask for CPUs (classVictims).
func (v *nodeView) loansAtAsk() *nodeView {
	w := *v
	if v.vm != nil {
		vp := *v.vm
		w.vm = &vp
	}
	for _, l := range v.loans {
		more := l.asked.CPUs - l.booked.CPUs
		if more <= 0 {
			continue
		}
		w.host.allocCPU += more
		if l.vm && w.vm != nil {
			w.vm.allocCPU += more
		}
	}
	return &w
}

// withinHold reports whether a job of own fits inside what is left of the
// held room (SPEC §6.12): a loan never takes more than the held room, in
// every dimension the hold holds (defect 3, 2026-11-20).
func withinHold(own, left, hold proto.Resources) bool {
	return (hold.CPUs <= 0 || own.CPUs <= left.CPUs+1e-9) && (hold.Mem <= 0 || own.Mem <= left.Mem)
}

// loanWords says, after "<node> … holds … back for jobs with …", whether
// and when the node lends that room to the job of candidate c (SPEC
// §6.12): "" where its hold lends nothing. Callers hold s.mu.
func (s *sched) loanWords(j *sjob, c *cand) string {
	st := c.v.e.st
	l := holdLend(st)
	if l == nil {
		return ""
	}
	switch {
	case !j.mayBorrow:
		return "; it lends that room only to jobs that may be started again (kran run --rerun-evicted, not --firm)"
	case j.est.Duration <= 0 || j.est.Duration > l.MaxRun:
		return fmt.Sprintf("; it lends that room only to jobs estimated to end within %s (this one: %s)", fmtDur(l.MaxRun), fmtDur(j.est.Duration))
	case holdBarred(j.req, l) != "":
		return holdBarred(j.req, l)
	case finalLoan(j.req.HoldEvicted) && !c.v.self && s.finalWhyNot(j, c.v) != "":
		return finalWaitWords(j.req.HoldEvicted, s.finalWhyNot(j, c.v), l)
	case st.HoldLoans == nil:
		return ""
	case !st.HoldLoans.Open && st.HoldLoans.Why != "":
		return "; it lends that room to no job now: " + st.HoldLoans.Why
	case st.HoldLoans.Open && !c.v.self:
		return beyondLoanRoom(proto.Resources{CPUs: c.cpu, Mem: c.mem}, c.v.loanRoom(c.held, c.hold), c.hold, c.v.sideReserve(c.hold))
	}
	return ""
}

// finalWaitWords says why a job ended holdEvicted times for the class
// waits outside the held room (SPEC §6.12): it takes that room only on a
// final loan, and why there is none now.
func finalWaitWords(holdEvicted int, why string, l *proto.HoldLend) string {
	end := fmt.Sprintf("after lend_max_run (%s) since it was placed", fmtDur(l.MaxRun))
	if g := graceOf(l); g > 0 {
		end += fmt.Sprintf(", or lend_yield_grace (%s) after a job of the class comes and waits for it, if that is earlier", fmtDur(g.Seconds()))
	}
	return fmt.Sprintf("; this job was ended there %d times for the class, so it takes that room only while no job of the class runs or waits there, and the class may then end it %s; now: %s",
		holdEvicted, end, why)
}

// finalLoanWords is the placement reason of a final loan (SPEC §6.12):
// from when the class may end it, whatever its estimate.
func finalLoanWords(holdEvicted int, until time.Time, maxRun float64) string {
	return fmt.Sprintf("a final loan: it was ended there %d times for the class and no job of the class runs or waits there, so a job of the class that comes waits for it; the class may end it from %s (lend_max_run, %s, after it was placed), or sooner: lend_yield_grace after a job of the class comes and waits for it",
		holdEvicted, until.UTC().Format("15:04:05Z"), fmtDur(maxRun))
}

// finalEndWhy is what a job of the class that ends a final loan adds to
// why it ended it (SPEC §6.12): the real end, lend_max_run after the
// placement or, earlier, lend_yield_grace after the class's job came
// (arrival, zero: not known).
func finalEndWhy(a *allocation, st proto.NodeState, arrival time.Time) string {
	if a == nil || !a.finalLoan {
		return ""
	}
	w := fmt.Sprintf("; it was on a final loan, which the class may end from lend_max_run (%s) after it was placed", fmtDur(finalMaxRun(st).Seconds()))
	if g := graceOf(holdLend(st)); g > 0 && !arrival.IsZero() {
		w += fmt.Sprintf(", or from lend_yield_grace (%s) after a job of the class came and waits for it (this one came at %s)",
			fmtDur(g.Seconds()), arrival.UTC().Format("15:04:05Z"))
	}
	return w + ", and it gets no other"
}

// finalLoansNote says, for a job of the node's hold class that does not
// fit beside them, which final loans it waits for and until when (SPEC
// §6.12). "" without final loans.
func finalLoansNote(v *nodeView) string {
	var parts []string
	for _, l := range v.loans {
		if !l.final {
			continue
		}
		p := "job " + l.id
		if !l.until.IsZero() {
			p += " (the class may end it from " + l.until.UTC().Format("15:04:05Z") + ")"
		}
		parts = append(parts, p)
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	return fmt.Sprintf("; it waits for %s on a final loan of the held room: ended there %d times for the class before, it took the room while no job of the class ran or waited",
		strings.Join(parts, ", and "), proto.MaxHoldEvictions)
}

// beyondLoanRoom names each dimension in which a job of own exceeds what
// is left of the held room for a loan (withinHold), "" when none does: the
// reason names the one that decides, CPUs too (2026-12-01: a job estimated
// at 4.3 CPUs against a 4-CPU hold waited with a sentence about memory),
// and the room kept for one more side of the class where some is (side).
func beyondLoanRoom(own, room, hold, side proto.Resources) string {
	var over []string
	if hold.CPUs > 0 && own.CPUs > room.CPUs+1e-9 {
		over = append(over, fmt.Sprintf("%s CPUs where a loan may take %s", fmtNum(own.CPUs), fmtNum(nonNeg(room.CPUs))))
	}
	if hold.Mem > 0 && own.Mem > room.Mem {
		over = append(over, fmt.Sprintf("%s where a loan may take %s", fmtBytes(own.Mem), fmtBytes(max(0, room.Mem))))
	}
	if len(over) == 0 {
		return ""
	}
	why := " (a loan never takes more than the held room: what is left of it)"
	if side.CPUs > 0 || side.Mem > 0 {
		why = fmt.Sprintf(" (a loan never takes more than the held room: what is left of it, after what one more job of the class would take: %s CPUs, %s kept; accept.hold.class_at_once = 1 lends it)",
			fmtNum(side.CPUs), fmtBytes(side.Mem))
	}
	return "; it lends that room, but this job counts " + strings.Join(over, ", and ") + why
}

// loansNamed names the loans of a view for a reason: "2 jobs on its held
// room (a, b)".
func loansNamed(loans []loanRec) string {
	ids := make([]string, 0, len(loans))
	for _, l := range loans {
		ids = append(ids, l.id)
	}
	sort.Strings(ids)
	shown, more := ids, ""
	if len(ids) > 3 {
		shown, more = ids[:3], fmt.Sprintf(" and %d more", len(ids)-3)
	}
	return fmt.Sprintf("%d %s on its held room (%s%s)", len(ids), plural(len(ids), "job", "jobs"), strings.Join(shown, ", "), more)
}

// classLoansNote says, for a job of the node's hold class judged without
// its loans (view c), that the figures count those loans as ended: they
// are not what it waits for (SPEC §6.12). "" without loans.
func classLoansNote(c *cand) string {
	if c.v.base == nil || len(c.v.base.endable()) == 0 {
		return ""
	}
	return "; counted with the " + loansNamed(c.v.base.endable()) + " ended, which end when the job fits without them"
}

// ClassBehindLoans says, after a busy refusal by node of a job of its hold
// class, which loans run there (SPEC §6.12): that the node judged the job
// with them ended, or, for a node that does not count what they use as
// given back (older: no hold_loans.counts_use), that it judged it beside
// the memory they use and ends them only once the job fits beside that.
// "" where no loan runs there or the job is not of its class.
func (s *sched) ClassBehindLoans(node string, spec proto.JobSpec) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.nodes[node]
	if e == nil || node == s.opts.Origin {
		return ""
	}
	h := e.st.HoldLoans
	if h == nil || len(h.Jobs) == 0 || !inHoldClass(e.st, proto.AcceptJob{Node: spec.Req.Node, Labels: spec.Labels, Owner: spec.Owner}) {
		return ""
	}
	loans := make([]loanRec, 0, len(h.Jobs))
	for _, l := range h.Jobs {
		loans = append(loans, loanRec{id: l.Job})
	}
	if h.CountsUse {
		return "; " + node + " judged it with the " + loansNamed(loans) + " ended"
	}
	v := e.st.Info.Version
	if v == "" {
		v = "an older version"
	}
	return fmt.Sprintf("; %s runs %s, and its kran (%s) gives back for the class only their bookings, not the memory they use, so it ends them only once the job fits beside that memory",
		node, loansNamed(loans), v)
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

// twins are the node's view and the view its hold class is judged against
// (whichever of them v is): what holds room for a job in a pass holds it
// in both.
func (v *nodeView) twins() []*nodeView {
	out := []*nodeView{v}
	if v.base != nil {
		out = append(out, v.base)
	}
	if v.class != nil {
		out = append(out, v.class)
	}
	return out
}

// sideReserve is the room kept from loans while a job of the class runs:
// what one more side of the class would take, as much as the running ones
// book (a docs side beside walls), at most half the hold (it serves at
// least two sides). Nothing while no class job runs: then the whole hold
// lends, as before; nothing where the hold says its class runs one job at
// a time (class_at_once = 1): a second one ends loans as the first does
// (SPEC §6.12). On devmac the land gate ran one job at a time 99.9 % of
// the 86.6 hours it ran in the week to 2026-12-03, and the kept room
// (8 CPUs, 12 GiB beside walls) left nothing to lend.
func (v *nodeView) sideReserve(hold proto.Resources) proto.Resources {
	if v.classUse == (proto.Resources{}) || !holdLend(v.e.st).KeepsSide() {
		return proto.Resources{}
	}
	return proto.Resources{CPUs: math.Min(v.classUse.CPUs, hold.CPUs/2), Mem: min(v.classUse.Mem, hold.Mem/2)}
}

// loanRoomNow is what a loan may take of the node's held room now and the
// room kept from loans for one more side of the class (SPEC §6.12): the
// figures `kran status` says beside the hold. ok is false where the node
// holds nothing.
func (v *nodeView) loanRoomNow() (room, kept proto.Resources, ok bool) {
	r := v.e.st.AcceptRule
	if r == nil || r.Hold == nil {
		return proto.Resources{}, proto.Resources{}, false
	}
	hold := proto.Resources{CPUs: r.Hold.CPUs, Mem: r.Hold.Mem}
	held := proto.Resources{CPUs: math.Max(0, hold.CPUs-v.classUse.CPUs-v.loanUse.CPUs), Mem: max(0, hold.Mem-v.classUse.Mem-v.loanUse.Mem)}
	return v.loanRoom(held, hold), v.sideReserve(hold), true
}

// loanRoom is what is left of the held room for a loan: the held room
// less the room kept for one more side of the class.
func (v *nodeView) loanRoom(held, hold proto.Resources) proto.Resources {
	r := v.sideReserve(hold)
	return proto.Resources{CPUs: math.Max(0, held.CPUs-r.CPUs), Mem: max(0, held.Mem-r.Mem)}
}
