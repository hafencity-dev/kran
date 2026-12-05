package scheduler

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Admit reserves resources on this node for a job another origin placed
// here. It never queues: the origin re-places the job when this fails.
// Starving local jobs keep their holds, so a busy peer cannot starve this
// node's own queue.
func (s *sched) Admit(job *proto.Job, kind proto.RuntimeKind) (_ Placement, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() { s.noteClassRefusal(job, err) }()
	now := s.opts.Now()
	self := s.opts.Origin
	id := job.Spec.ID
	if a := s.foreign[id]; a != nil {
		return a.pl, nil // retried admit: idempotent
	}
	e := s.nodes[self]
	if e == nil || (e.st.Info.CPUs == 0 && e.st.Info.MemTotal == 0) {
		return Placement{}, &AdmitError{Code: "unknown", Reason: self + ": not ready yet"}
	}
	st := e.st
	switch {
	case st.Status == proto.NodeDraining:
		return Placement{}, &AdmitError{Code: "draining", Reason: self + ": draining"}
	case !st.Accepts:
		return Placement{}, &AdmitError{Code: "not_accepting", Reason: self + ": not accepting jobs (accept.enabled is off)"}
	}
	floor := proto.DiskFloor(st.Info.DiskTotal)
	if m := st.Metrics; !m.Time.IsZero() && m.DiskFree > 0 && m.DiskFree < floor {
		return Placement{}, &AdmitError{Code: "disk_floor", Reason: fmt.Sprintf("%s: disk almost full (%s free)", self, fmtBytes(m.DiskFree))}
	}
	if w := ioGateWords(st.IOGate); w != "" && !inHoldClass(st, proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner}) {
		// Busy, not a failure: the origin waits and asks again. Jobs here
		// already are never touched (SPEC §6.3).
		return Placement{}, &AdmitError{Code: "busy", Reason: self + ": " + w}
	}
	// A job of the hold class that waits for room is the arrival a final
	// loan here yields to, lend_yield_grace after it (SPEC §6.12): when
	// its origin says it queued, else when this node first refused it.
	arrival := s.classArrival(job, now)
	s.admitArrival = arrival
	v := s.view(self, now)
	s.admitArrival = time.Time{}
	// A job of the hold class counts the loans as gone, the job count too
	// (accept.max_jobs): judged once its victims are chosen, below.
	classBesideLoans := inHoldClass(st, proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner}) && len(v.endable()) > 0
	if lim := st.MaxJobs; lim > 0 && v.running >= lim && !classBesideLoans {
		return Placement{}, &AdmitError{Code: "max_jobs", Reason: fmt.Sprintf("%s: at its limit of %d jobs (its accept.max_jobs)", self, lim)}
	}
	rv, ok := s.selfRuntime(v, kind, st, proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner})
	if !ok {
		return Placement{}, &AdmitError{Code: "no_runtime", Reason: fmt.Sprintf("%s: no %s runtime available", self, kind)}
	}
	if b := runtimeDisk(st, kind); b.short {
		return Placement{}, &AdmitError{Code: "disk_floor", Reason: fmt.Sprintf("%s: %s", self, runtimeDiskReason(st, rv.rt, b))}
	}
	if why := firstReadingBusy(st, rv, now); why != "" {
		// Busy, not a failure: the origin places the job elsewhere or asks
		// again, as for any busy answer (SPEC §6.3, "the first reading").
		return Placement{}, &AdmitError{Code: "busy", Reason: self + ": " + why}
	}
	if h, ok := s.holds[self]; ok && prioRank[h.prio] >= prioRank[foreignPrio(job.Spec)] {
		// A hold of a lower priority than the job's does not count against
		// it (SPEC §6.3).
		v.hold(v.heldRuntime(h), h.res)
	}
	est := job.Estimate
	normalizeEstimate(&est)
	res := proto.Resources{CPUs: math.Min(est.CPUs, v.capCPU(rv)), Mem: est.Mem}
	facts := proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner}
	// Held back from it: the hold less the class's bookings here (SPEC
	// §6.12), exact in the CPU check (cpuFits), as on every origin.
	held := v.heldFrom(facts)
	outside := st.AcceptRule.HeldFrom(facts) != (proto.Resources{})
	// Booked at its learned need from admission where this node lends it
	// memory (SPEC §6.3); its ask stays its alloc. Only a job that may be
	// started again runs on lent memory: whatever its origin computed, this
	// node refuses (busy) one that may not and would.
	holdClass, noMemLend := inHoldClass(st, facts), noMemLendOn(st, kind)
	besideFixed := job.Spec.MayBorrow() && kind == proto.RuntimeContainer && v.fixedNative
	ak := ask{cpu: res.CPUs, mem: res.Mem, held: held, noBorrow: !mayBorrowOn(st, job.Spec.MayBorrow(), holdClass, noMemLend) || besideFixed,
		holds: nodeHolds(st) && job.Spec.MayBorrow() && !holdClass, besideFixed: besideFixed}
	book := proto.Resources{CPUs: res.CPUs, Mem: admissionMem(st, kind, rv.vm, res.Mem, admissionNeed(est), noMemLend)}
	reason := "admitted"
	// Held room lent to other jobs (SPEC §6.12): a job of the class is
	// judged without the loans, and those it needs end at once, newest
	// first; a job its origin placed on loan may take the held room while
	// this node lends it and the job is one it lends to. A final loan is
	// never ended for the class: a job of the class waits for it.
	var victims []loanRec
	loan, final := false, false
	loansGone := "" // a job of the class judged with every loan ended: they are named
	switch {
	case holdClass && len(v.endable()) > 0 && res.Mem <= v.capMem(rv):
		if vs, rest, ok := v.classVictims(rv, book.CPUs, book.Mem, ak, job.Spec.Workspace.RepoID); ok {
			victims, v = vs, rest
		} else {
			// It does not fit even with every loan ended: refused below
			// by the figures without them, and none ends (SPEC §6.12).
			loansGone = "; counted with the " + loansNamed(v.endable()) + " ended"
			v = rest.without(notFinal)
		}
	case holdClass && len(v.endable()) > 0:
		// Larger than this node: it runs alone, so every loan ends (review
		// R11); whether other jobs run is judged below.
		for _, l := range v.endable() {
			if l.ending.IsZero() {
				victims = append(victims, l)
			}
		}
		v = v.without(notFinal)
	}
	if holdClass {
		// What it waits for that no admission ends (SPEC §6.12).
		loansGone += finalLoansNote(v)
	}
	if lim := st.MaxJobs; lim > 0 && v.running >= lim {
		return Placement{}, &AdmitError{Code: "max_jobs", Reason: fmt.Sprintf("%s: at its limit of %d jobs (its accept.max_jobs)", self, lim)}
	}
	if outside && job.Spec.Req.HoldLoan && holdLend(st) != nil && res.Mem <= v.capMem(rv) && !v.fits(rv, book.CPUs+held.CPUs, book.Mem+held.Mem, ak, false) {
		open, why := s.holdLendState(now)
		finalOpen, finalWhy := s.finalLoanState(now)
		free := ak
		free.held = proto.Resources{}
		switch {
		case !open:
			if why != "" {
				ak.loanWhy = "; it lends that room to no job now: " + why
			}
		case !loanable(job.Spec.MayBorrow(), est.Duration, holdLend(st)):
			ak.loanWhy = "; this job is not one it lends that room to (it must be one that may be started again and estimated to end within the rule's bound)"
		case holdBarred(job.Spec.Req, holdLend(st)) != "":
			ak.loanWhy = holdBarred(job.Spec.Req, holdLend(st))
		case finalLoan(job.Spec.Req.HoldEvicted) && !finalOpen:
			ak.loanWhy = finalWaitWords(job.Spec.Req.HoldEvicted, finalWhy, holdLend(st))
		case !withinHold(book, v.loanRoom(held, st.AcceptRule.HeldFrom(facts)), st.AcceptRule.HeldFrom(facts)):
			hold := st.AcceptRule.HeldFrom(facts)
			ak.loanWhy = beyondLoanRoom(book, v.loanRoom(held, hold), hold, v.sideReserve(hold))
		case v.fits(rv, book.CPUs, book.Mem, free, false):
			loan, held, ak = true, proto.Resources{}, free
			reason = "admitted on held room, lent until a job of the class needs it"
			if finalLoan(job.Spec.Req.HoldEvicted) {
				final = true
				reason = "admitted on held room, " + finalLoanWords(job.Spec.Req.HoldEvicted, now.Add(finalMaxRun(st)), holdLend(st).MaxRun)
			}
		}
	}
	switch {
	case res.Mem > v.capMem(rv):
		if outside {
			return Placement{}, &AdmitError{Code: "busy", Reason: fmt.Sprintf("%s: needs %s, more than it has, and it %s",
				self, fmtBytes(res.Mem), st.AcceptRule.Hold.Back())}
		}
		if !v.empty(rv) {
			return Placement{}, &AdmitError{Code: "busy", Reason: fmt.Sprintf("%s: needs %s, more than it has; it runs only when %s is idle",
				self, fmtBytes(res.Mem), self)}
		}
		res.Mem = v.capMem(rv)
		book = res
		reason = "admitted alone (larger than this node)"
	case !v.fits(rv, book.CPUs+held.CPUs, book.Mem+held.Mem, ak, false):
		// The pool that keeps it out, named: the origin shows this as why
		// the start failed here.
		sh := v.shortage(rv, book.CPUs+held.CPUs, book.Mem+held.Mem, ak, false)
		has := "has"
		if sh.p == v.vm && v.vm != nil {
			has = "its Linux VM has"
		}
		if outside {
			// Room held back for a class of jobs (SPEC §6.12) is not this
			// job's: refused as busy, so any origin places it elsewhere.
			sh.note += ", but it " + st.AcceptRule.Hold.Back() + ak.loanWhy
		}
		sh.note += loansGone
		return Placement{}, &AdmitError{Code: "busy", Reason: fmt.Sprintf("%s: needs %s and %s, %s %s and %s free%s",
			self, fmtCPUs(res.CPUs), fmtBytes(res.Mem), has, fmtCPUs(nonNeg(sh.freeCPU)), fmtBytes(sh.freeMem), sh.note)}
	}
	if free, capacity := v.slotsFree(job.Spec.Workspace.RepoID, rv); free <= 0 {
		// Its workspace slots of the repository are all in use (SPEC
		// §6.7): busy, so the origin places the job elsewhere or waits.
		return Placement{}, &AdmitError{Code: "busy", Reason: self + ": " + noSlotReason(self, capacity)}
	}
	pl := Placement{JobID: id, Node: self, Runtime: kind, Alloc: res, Reason: reason, Borrows: v.borrows(rv, res.Mem, book.Mem),
		LendsMem: lendsMem(st, job.Spec.Req.Firm, holdClass, noMemLend)}
	pl.Kept = keptOn(st, job.Spec.Req.Firm, holdClass) && !pl.Borrows
	if loan {
		pl.HoldLoan, pl.Borrows, pl.Kept = true, true, false
	}
	for _, l := range victims {
		if l.a != nil {
			l.a.ending = now
			l.a.endWhy = fmt.Sprintf("%s ended it to give the room it holds for jobs with %s to one of them (job %s)%s; kran's doing, not the command's",
				self, strings.Join(st.AcceptRule.Hold.For, " or "), id, finalEndWhy(l.a, st, arrival))
		}
	}
	if len(victims) > 0 {
		reason += fmt.Sprintf("; %d %s on its held room %s ended for it", len(victims), plural(len(victims), "job", "jobs"), plural(len(victims), "was", "were"))
	}
	a := &allocation{
		job: id, node: self, rt: kind, vm: rv.vm, vmKnown: true, res: res, book: book, firm: job.Spec.Req.Firm, at: now,
		learnedMem: est.LearnedMem, memCurve: est.MemCurve, holdClass: holdClass, noMemLend: noMemLend, borrows: pl.Borrows, holdLoan: loan,
		finalLoan: final, finalFrom: now, facts: facts, noDocker: job.Spec.Req.NoDocker,
		end:     now.Add(time.Duration(est.Duration * float64(time.Second))),
		foreign: true, repo: job.Spec.Workspace.RepoID, pl: pl, mayRerun: job.Spec.MayBorrow(),
	}
	e.allocs[id] = a
	s.foreign[id] = a
	delete(s.classSeen, id)
	s.dispatch(now) // queue reasons now see less room
	return pl, nil
}

// classArrival is when a job of this node's hold class that is being
// admitted began to wait for room (zero: it is not of the class): its
// origin's queue time where it says one, else when this node first saw it,
// remembered across its retries. Callers hold s.mu.
func (s *sched) classArrival(job *proto.Job, now time.Time) time.Time {
	e := s.nodes[s.opts.Origin]
	if e == nil || !inHoldClass(e.st, proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner}) {
		return time.Time{}
	}
	id := job.Spec.ID
	for k, t := range s.classSeen {
		if now.Sub(t) > time.Hour {
			delete(s.classSeen, k)
		}
	}
	at, ok := s.classSeen[id]
	if !ok {
		at = now
	}
	if q := job.QueuedAt; !q.IsZero() && q.Before(at) { // a time in the future is no earlier arrival
		at = q
	}
	if s.classSeen == nil {
		s.classSeen = map[string]time.Time{}
	}
	s.classSeen[id] = at
	return at
}

// noteClassRefusal records when this node's admission refused a job of its
// hold class for room (busy, max_jobs): it may wait for the room at its
// origin, so no final loan takes the held room for a quiet time after it
// (SPEC §6.12). Callers hold s.mu.
func (s *sched) noteClassRefusal(job *proto.Job, err error) {
	var ae *AdmitError
	if !errors.As(err, &ae) || (ae.Code != "busy" && ae.Code != "max_jobs") {
		return
	}
	if e := s.nodes[s.opts.Origin]; e != nil && inHoldClass(e.st, proto.AcceptJob{Node: job.Spec.Req.Node, Labels: job.Spec.Labels, Owner: job.Spec.Owner}) {
		s.classRefused = s.opts.Now()
	}
}

// foreignPrio is the priority of a job another origin offers, as Submit
// reads it there.
func foreignPrio(spec proto.JobSpec) proto.Priority {
	if _, ok := prioWeight[spec.Priority]; ok {
		return spec.Priority
	}
	if spec.TTY != nil {
		return proto.PriorityHigh
	}
	return proto.PriorityNormal
}

func (s *sched) selfRuntime(v *nodeView, kind proto.RuntimeKind, st proto.NodeState, facts proto.AcceptJob) (rtView, bool) {
	info := v.e.st.Info
	for _, rt := range info.Runtimes {
		if rv := newRtView(info, rt); rt.Kind == kind && rv.usable(st, facts) {
			return rv, true
		}
	}
	if len(info.Runtimes) == 0 && kind == proto.RuntimeNative {
		return v.rts[0], true
	}
	return rtView{}, false
}

// firstReadingBusy says why the node takes no job in rv yet: it has not read
// its host's memory once since its daemon started, or, for a job in its VM,
// the memory inside the VM (proto.NodeState.Unread, SPEC §6.3). Without a
// reading the view has no live figure, and a job would be admitted on the
// ledger alone (2026-12-01, macbook-main after a restart: 14.9 GiB booked
// with 1.3 GiB free). "" when the node has read what the job is judged by.
// Past proto.FirstReadingBound the words say how long it has been; the node
// still takes nothing.
func firstReadingBusy(st proto.NodeState, rv rtView, now time.Time) string {
	host := slices.Contains(st.Unread, proto.UnreadHost)
	inside := rv.vm && slices.Contains(st.Unread, proto.UnreadInside(rv.rt.Kind))
	var what string
	switch {
	case host && inside:
		what = "its memory or the memory inside its Linux VM"
	case host:
		what = "its memory"
	case inside:
		what = "the memory inside its Linux VM"
	default:
		return ""
	}
	s := "has not read " + what + " since its daemon started, and takes no job before it has"
	if !st.Info.StartedAt.IsZero() {
		if up := now.Sub(st.Info.StartedAt); up >= proto.FirstReadingBound {
			s += fmt.Sprintf(" (%s so far; kran doctor there says more)", up.Truncate(time.Second))
		}
	}
	return s
}
