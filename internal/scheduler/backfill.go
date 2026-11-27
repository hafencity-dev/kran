package scheduler

import (
	"fmt"
	"math"
	"time"
)

// Conservative backfill (SPEC §6.3). A starving job holds its best node
// (maybeHold): later jobs see the held room as taken. Without more, one
// large job that waits for room holds every later job behind it, also a
// 3-second test that would be done long before the large one can start.
// A later job may therefore pass the held job when, by the estimates, it
// cannot delay it:
//
//   - it ends before the held job can start (the earliest time enough
//     running jobs end for it to fit); only when that time is known: with
//     non-kran load, jobs of other origins, or a job larger than any node
//     (which holds the whole node) in the way there is no bound, and a
//     long job that "ends before never" would delay the held job by all
//     of its run; or
//   - it fits in the room that is left beside the held job once that one
//     starts, so it never takes what the held job waits for. CPU room: the
//     held job fits when its CPUs ≤ (free − passer's) × 1.25, so a passer
//     may take at most free − held/1.25, compared without the factor.
//     Memory room is counted as admission counts it (view.go, charges): a
//     held job in a runtime with memory of its own needs its whole size
//     in that runtime and on the host's ledger, but of the host's live
//     memory only its charge, and a job ending in such a runtime gives
//     the host's live memory nothing back.
//
// Aging bound: once the held job would fit if the jobs that passed it by
// ending first were gone, nothing passes it any more except into room it
// does not need. From then on the set of jobs in its way only shrinks, so
// it starts at the latest when the jobs that already passed it end, however
// long they run past their estimates and however many small jobs keep
// arriving.

// shadow is what a hold looks like ahead in time.
type shadow struct {
	// start is the seconds until the held job fits by the estimates of the
	// jobs running there (+Inf: not by known ends; non-kran load or jobs of
	// other origins stand in its way).
	start float64
	// frozen: the held job would fit now but for jobs that passed it by
	// ending first.
	frozen bool
	// extra is the room per pool left beside the held job once it starts
	// (nil when unknown: start is +Inf).
	extra map[*pool]spare
}

// spare is room in a pool: CPUs, and memory by the pool's two bounds, the
// ledger and the live figure (view.go). A job takes from each what its
// charge says: a job in a runtime with memory of its own takes its whole
// size from the host's ledger but from the host's live memory only what it
// can newly take from the host (SPEC §6.3).
type spare struct {
	cpu          float64
	ledger, live int64
	// backCPU and backMem are the asks given back by the jobs counted as
	// ended (the ask bounds, SPEC §6.3).
	backCPU float64
	backMem int64
}

// shadowOf computes the shadow of hold h on v from v's current numbers
// (which include the jobs placed earlier in this pass).
func (v *nodeView) shadowOf(h hold, now time.Time) shadow {
	held := v.heldRuntime(h)
	// What the held job takes from each of its pools, its own hold not
	// counted against it.
	need := v.charges(held, h.res.Mem, true)
	free := make([]spare, len(need))
	for i, c := range need {
		p := c.p
		// The held job's own hold is not in its way.
		free[i] = spare{cpu: p.freeCPU() + p.holdCPU, ledger: p.ledgerFree() + p.holdMem, live: p.liveFree() + p.holdLive}
	}
	hak := ask{cpu: h.ask.CPUs, mem: h.ask.Mem, noBorrow: h.noBorrow}
	fits := func(r []spare, running int) bool {
		for i, c := range need {
			if c.mem > r[i].ledger || lacks(c.live, r[i].live) || h.res.CPUs > r[i].cpu*cpuOvercommit+1e-9 ||
				!c.p.asksFit(hak, r[i].backCPU, r[i].backMem) {
				return false
			}
		}
		mx := v.e.st.MaxJobs
		return mx <= 0 || running < mx
	}
	extra := func(r []spare) map[*pool]spare {
		out := make(map[*pool]spare, len(need))
		for i, c := range need {
			// The held job fits when h ≤ (r − c)·overcommit, so a passer may
			// take at most r − h/overcommit CPUs (no overcommit on its side).
			out[c.p] = spare{cpu: r[i].cpu - h.res.CPUs/cpuOvercommit, ledger: r[i].ledger - c.mem, live: r[i].live - c.live,
				backCPU: r[i].backCPU, backMem: r[i].backMem}
		}
		return out
	}
	add := func(r []spare, a *allocation) {
		for i, c := range need {
			if c.p == v.vm && !a.vm {
				continue
			}
			r[i].cpu += a.book.CPUs
			r[i].ledger += a.book.Mem
			r[i].backCPU += a.res.CPUs
			r[i].backMem += a.res.Mem
			if v.returnsLive(c.p, a) {
				r[i].live += a.book.Mem
			}
		}
	}

	// The aging bound: are only jobs that passed it by ending first in its
	// way? (Jobs that passed into room it does not need are not.)
	without := append([]spare(nil), free...)
	running, passed := v.running, 0
	for _, a := range v.allocs {
		if a.passed != "" && a.passedFirst {
			add(without, a)
			running--
			passed++
		}
	}
	if passed > 0 && fits(without, running) {
		return shadow{frozen: true, extra: extra(without)}
	}

	// When does it fit as running jobs end as estimated (as waitFor)?
	cur := append([]spare(nil), free...)
	running = v.running
	for _, a := range v.allocs {
		add(cur, a)
		running--
		if fits(cur, running) {
			left := a.end.Sub(now).Seconds()
			if left < 5 {
				// Overdue or nearly done: estimates run late.
				left = 5
			}
			return shadow{start: left, extra: extra(cur)}
		}
	}
	return shadow{start: math.Inf(1)}
}

// mayPass decides whether job j may start on candidate c although c's
// node is held for another job (fitsIgnoringHold: j fits there with the
// hold not counted). It sets c.passes to the held job, c.passFirst when j
// ends before that one can start (otherwise it fits beside it) and
// c.passNote to why (for the log).
func (s *sched) mayPass(j *sjob, c *cand, holds map[string]hold, now time.Time, fitsIgnoringHold bool) bool {
	h, ok := holds[c.v.name]
	if !ok || h.job == j.id || !fitsIgnoringHold {
		return false
	}
	sh := c.v.shadowOf(h, now)
	// An unknown start (+Inf: non-kran load, jobs of other origins, a job
	// that holds a whole node) gives no bound: nothing passes first then.
	if !sh.frozen && !math.IsInf(sh.start, 1) && c.total() <= sh.start {
		c.passes, c.passFirst = h.job, true
		c.passNote = fmt.Sprintf("ends in ~%s, before %s can start (~%s)", fmtDur(c.total()), h.job, fmtDur(sh.start))
		return true
	}
	// The held job asks for more than the machine usually has (usualroom.go):
	// it is not plausibly next, so nothing it waits for is taken that it
	// could use soon. It keeps its place and its hold; a job that fits
	// beside it starts. Once the machine shows the room again, the peak
	// rises and the hold binds as before.
	if !sh.frozen && math.IsInf(sh.start, 1) {
		need := h.res.Mem
		if h.noBorrow {
			need = max(need, h.ask.Mem)
		}
		if peak, beyond := c.v.beyondUsual(h.vm, need, now); beyond {
			c.passes, c.passFirst = h.job, true
			c.passNote = fmt.Sprintf("%s needs %s, more than %s has had free in the last hour (%s)", h.job, fmtBytes(need), c.v.name, fmtBytes(peak))
			return true
		}
	}
	if sh.extra == nil || c.v.e.st.MaxJobs > 0 {
		return false
	}
	// What the passer takes, by the same charges as its admission (the
	// hold not counted, as for fitsIgnoringHold).
	for _, pc := range c.v.charges(c.rt, c.needMem, true) {
		e, ok := sh.extra[pc.p]
		if !ok {
			continue // a pool the held job does not use
		}
		// By asks too: the passer's ask beside the held job's (SPEC §6.3).
		both := ask{cpu: c.ak.cpu + h.ask.CPUs, mem: c.ak.mem + h.ask.Mem, held: c.ak.held, noBorrow: c.ak.noBorrow || h.noBorrow}
		if pc.mem > e.ledger || lacks(pc.live, e.live) || c.needCPU > e.cpu+1e-9 || !pc.p.asksFit(both, e.backCPU, e.backMem) {
			return false
		}
	}
	c.passes, c.passFirst, c.passNote = h.job, false, "uses only room "+h.job+" does not need"
	return true
}
