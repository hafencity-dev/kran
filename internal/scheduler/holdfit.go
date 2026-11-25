package scheduler

import (
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Where a starving job may hold a machine, and against whom (SPEC §6.3,
// Queue). On 2026-11-25 jobs of 8.0 GiB held a machine whose VM could book
// 7.9 GiB: it ran nothing and later jobs waited.

const (
	// settleAfter: a machine is judged empty only this long after the last
	// job there ended, …
	settleAfter = 30 * time.Second
	// … by a reading at least this much younger than the last one before
	// that end (both by the node's clock): until then the live figure may
	// still count the job's memory.
	settleReading = 10 * time.Second
)

// settled reports whether the node's readings show it without the jobs that
// ended there.
func (e *nodeEntry) settled(now time.Time) bool {
	if e.lastEnd.IsZero() {
		return true
	}
	return !now.Before(e.lastEnd.Add(settleAfter)) && !e.st.Metrics.Time.Before(e.endReading.Add(settleReading))
}

// seeEmpty records the room of a machine that runs no kran job now (before
// any hold of the pass).
func (v *nodeView) seeEmpty(now time.Time) {
	if v.running > 0 || v.e.st.Metrics.Time.IsZero() || !v.e.settled(now) {
		return
	}
	if v.e.emptyRoom == nil {
		v.e.emptyRoom = map[proto.RuntimeKind]int64{}
	}
	for _, rt := range v.rts {
		v.e.emptyRoom[rt.rt.Kind] = v.room(rt).Mem
	}
}

// couldStart reports whether c's job could start on its machine with
// nothing but the jobs running there gone; if not, room is the most the
// machine could book then.
func (c *cand) couldStart(now time.Time) (ok bool, room int64) {
	v := c.v
	if v.running == 0 {
		// Exact, once the readings have followed the last job's end.
		if (c.capRoom == "" && v.fits(c.rt, c.needCPU, c.needMem, c.ak, true)) || !v.e.settled(now) {
			return true, 0
		}
		return false, v.idleRoom(c)
	}
	if v.fitsOnceGone(c) {
		return true, 0
	}
	// The estimate may miss what running jobs give back (memory their own
	// programs hold beside them): the room the machine had when it was last
	// empty decides, and until it was seen so, a hold makes it so.
	seen, known := v.e.emptyRoom[c.rt.rt.Kind]
	return !known || c.startNeed() <= seen, seen
}

// startNeed is the memory that must be there for c's job to start: what it
// is booked at, or the cap floor a typical-booked first run starts with.
func (c *cand) startNeed() int64 {
	if c.capRoom != "" {
		return max(c.needMem, capFloor(c.rt, c.mem, c.v))
	}
	return c.needMem
}

// idleRoom is what the machine can book for a job of c's kind now, holds
// left out, for the reason.
func (v *nodeView) idleRoom(c *cand) int64 {
	if seen, ok := v.e.emptyRoom[c.rt.rt.Kind]; ok {
		return seen
	}
	return v.room(c.rt).Mem
}

// fitsOnceGone estimates whether c's job would fit once the jobs running on
// the machine have ended, of every origin. CPUs are not asked: a need is at
// most the runtime's CPUs, and what else uses CPUs changes by the second.
func (v *nodeView) fitsOnceGone(c *cand) bool {
	var ownMem, ownUse int64
	running := map[string]bool{}
	for _, id := range v.e.st.AllocatedJobs {
		running[id] = true
	}
	for _, a := range v.allocs {
		ownMem += a.book.Mem
		if a.live != nil {
			ownUse += a.live.Mem
		}
		running[a.reportID()] = true
	}
	// Jobs of other origins: which runtime they run in is not known, so
	// each pool may get them back.
	// They give the live memory what they use, where the node says it, else
	// at most their bookings.
	foreign := max(0, v.host.allocMem-ownMem)
	if u := v.e.st.InUse; u != nil && !v.self {
		foreign = min(foreign, max(0, u.Mem-ownUse))
	}
	// The containers a running job created may end with it.
	var created int64
	if v.inVM(c.rt) {
		for _, o := range v.e.st.Metrics.Runtimes[c.rt.rt.Kind].Others {
			if o.CreatedBy != "" && running[o.CreatedBy] {
				created += o.Counted
			}
		}
	}
	back := func(p *pool) int64 {
		sum := foreign
		for _, a := range v.allocs {
			if (p != v.vm || a.vm) && v.returnsLive(p, a) {
				sum += a.book.Mem
			}
		}
		if p == v.vm {
			sum += created
		}
		return sum
	}
	for _, ch := range v.charges(c.rt, c.needMem, true) {
		p := ch.p
		ledger := p.capMem
		if p == v.vm {
			ledger += created
		}
		if ch.mem > ledger || c.ak.mem > p.askCapMem || (c.ak.noBorrow && c.ak.mem > ledger) {
			return false
		}
		if p.liveMem < unlimited && lacks(ch.live, p.liveMem+back(p)) {
			return false
		}
	}
	if c.capRoom != "" {
		// Its cap floor, against what is free less nothing (capFloorShort).
		p := &v.host
		if v.inVM(c.rt) {
			p = v.vm
		}
		if p.liveMem < unlimited && capFloor(c.rt, c.mem, v) > p.liveMem+p.livePending+back(p) {
			return false
		}
	}
	return true
}

// noHoldWords is why a starving job holds no machine.
func noHoldWords(node string, room int64) string {
	return fmt.Sprintf("; not next in line on %s: it could not start there with nothing else running (%s)", node, fmtBytes(max(0, room)))
}

// heldRoom is what one hold took from a node's view, to lift it for a job
// of a higher priority and put it back.
type heldRoom struct {
	v *nodeView
	// per pool of v
	pools []heldPool
	grow  int64 // of the VM's growth (view.go, hold)
	vmMem int64
}

type heldPool struct {
	p         *pool
	cpu       float64
	mem, live int64
}

func (r heldRoom) apply(sign int) {
	k := int64(sign)
	for _, x := range r.pools {
		x.p.holdCPU += float64(sign) * x.cpu
		x.p.holdMem += k * x.mem
		x.p.holdLive += k * x.live
	}
	r.v.vmGrow -= k * r.grow
	r.v.vmHeldGrow += k * r.grow
	r.v.vmClaimed += k * r.vmMem
	r.v.vmHeldClaimed += k * r.vmMem
}

func (h hold) apply(sign int) {
	for _, r := range h.room {
		r.apply(sign)
	}
}

// liftLower takes the holds of jobs of a lower priority than j's out of the
// pass's holds and views: they do not count against it.
func liftLower(j *sjob, holds map[string]hold) map[string]hold {
	var lifted map[string]hold
	for name, h := range holds {
		if prioRank[h.prio] < prioRank[j.prio] {
			if lifted == nil {
				lifted = map[string]hold{}
			}
			h.apply(-1)
			lifted[name] = h
			delete(holds, name)
		}
	}
	return lifted
}

// putBack restores lifted holds, except where j took the node's hold over.
func (s *sched) putBack(j *sjob, lifted, holds map[string]hold) {
	for name, h := range lifted {
		if _, taken := holds[name]; !taken {
			h.apply(1)
			holds[name] = h
			continue
		}
		if o := s.jobs[h.job]; o != nil {
			o.reason = h.before + fmt.Sprintf("; %s is next for %s, a job of a higher priority", name, j.id)
			o.t.push(o.reason)
		}
	}
}
