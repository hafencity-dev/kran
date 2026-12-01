package scheduler

import (
	"fmt"
	"sort"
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
	// emptyRoomFor: the room a machine had when it was last seen empty says
	// what it could book for this long; a machine that never runs empty
	// keeps no older figure (what else used it then may be gone).
	emptyRoomFor = 20 * time.Minute
)

// emptyRoom is the memory a runtime had for jobs when its machine was seen
// running none, and when.
type emptyRoom struct {
	mem int64
	at  time.Time
}

// settled reports whether the node's readings show it without the jobs that
// ended there.
func (e *nodeEntry) settled(now time.Time) bool {
	return !now.Before(e.lastEnd.Add(settleAfter)) && !e.st.Metrics.Time.Before(e.endReading.Add(settleReading))
}

// seeEmpty records the room of a machine that runs no kran job now (before
// any hold of the pass).
func (v *nodeView) seeEmpty(now time.Time) {
	if v.running > 0 || v.e.st.Metrics.Time.IsZero() || !v.e.settled(now) {
		return
	}
	if v.e.emptyRoom == nil {
		v.e.emptyRoom = map[proto.RuntimeKind]emptyRoom{}
	}
	for _, rt := range v.rts {
		v.e.emptyRoom[rt.rt.Kind] = emptyRoom{v.room(rt).Mem, now}
	}
}

// couldStart reports whether j could start on c's machine with nothing but
// the jobs running there gone; if not, room is what the machine could book
// then.
func (c *cand) couldStart(j *sjob, now time.Time) (ok bool, room proto.Resources) {
	v := c.v
	running := v.running
	if v.base != nil {
		running = v.base.running // the loans a class view leaves out run
	}
	seen, known := v.e.emptyRoom[c.rt.rt.Kind]
	known = known && now.Sub(seen.at) <= emptyRoomFor
	room = proto.Resources{CPUs: v.capCPU(c.rt), Mem: seen.mem}
	switch {
	case running > 0:
		once := v.fitsOnceGone(c)
		if j.onceGone == nil {
			j.onceGone = map[string]bool{}
		}
		j.onceGone[v.name] = once
		if once {
			return true, room
		}
	case v.e.settled(now):
		// Exact: the readings have followed the last job's end.
		delete(j.onceGone, v.name)
		return c.capRoom == "" && v.fits(c.rt, c.needCPU, c.needMem, c.ak, true), v.roomNoHold(c.rt)
	case j.onceGone[v.name]:
		// The last job ended, and the readings do not show it yet: the
		// estimate while it ran stands until they do.
		return true, room
	}
	// The estimate may miss what running jobs give back (memory their own
	// programs hold beside them): the room the machine had when it was last
	// empty decides, and where it was not seen so lately, a hold makes it so.
	return !known || c.startNeed() <= seen.mem, room
}

// roomNoHold is the room of the runtime with the pass's holds left out.
func (v *nodeView) roomNoHold(rt rtView) proto.Resources {
	r := v.room(rt)
	if seen, ok := v.e.emptyRoom[rt.rt.Kind]; ok {
		r.Mem = seen.mem
	}
	return r
}

// startNeed is the memory that must be there for c's job to start: what it
// is booked at, its ask where it may not run on lent memory (with nothing
// else there, nothing lends), or the cap floor a typical-booked first run
// starts with.
func (c *cand) startNeed() int64 {
	need := c.needMem
	if c.ak.noBorrow {
		need = max(need, c.ak.mem+c.ak.held.Mem)
	}
	if c.capRoom != "" {
		need = max(need, capFloor(c.rt, c.mem, c.v))
	}
	return need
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
	// What it may not borrow must be there too (startNeed; the cap floor is
	// judged apart, against what is available, below).
	need := c.needMem
	if c.ak.noBorrow {
		need = max(need, c.ak.mem+c.ak.held.Mem)
	}
	for _, ch := range v.charges(c.rt, need, true) {
		p := ch.p
		ledger := p.capMem
		if p == v.vm {
			ledger += created
		}
		if ch.mem > ledger || c.ak.mem > p.askCapMem {
			return false
		}
		if p.liveMem < unlimited && lacks(ch.live, p.liveMem+back(p)) {
			return false
		}
	}
	if c.capRoom != "" {
		// Its cap floor, by what it is judged against (capFloorShort).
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
func noHoldWords(node string, room proto.Resources) string {
	return fmt.Sprintf("; not next in line on %s: it could not start there with nothing else running (%s, %s)", node,
		fmtCPUs(nonNeg(room.CPUs)), fmtBytes(max(0, room.Mem)))
}

// heldRoom is what one hold took from a node's view, to lift it for a job
// of a higher priority and put it back.
type heldRoom struct {
	v *nodeView
	// per pool of v
	pools []heldPool
	grow  int64 // of the VM's growth (view.go, hold)
	vmMem int64
	reuse int64 // of the pages loans left in the VM (view.go, vmReuse)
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
	r.v.vmReuse -= k * r.reuse
	r.v.vmHeldReuse += k * r.reuse
}

func (h hold) apply(sign int) {
	for _, r := range h.room {
		r.apply(sign)
	}
}

// liftLower takes the holds of jobs of a lower priority than j's out of the
// pass's holds and views: they do not count against it. displaced: j lost
// its own hold in this pass, after younger jobs of its priority took
// theirs; those yield to it too (the job that waited longest holds).
func (s *sched) liftLower(j *sjob, holds map[string]hold, displaced bool) map[string]hold {
	var lifted map[string]hold
	for name, h := range holds {
		o := s.jobs[h.job]
		younger := displaced && h.prio == j.prio && o != nil && o.queuedAt.After(j.queuedAt)
		if prioRank[h.prio] < prioRank[j.prio] || younger {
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

// putBack restores lifted holds, except where j took the node's hold over:
// those it returns.
func putBack(lifted, holds map[string]hold) (displaced []string) {
	for name, h := range lifted {
		if _, taken := holds[name]; taken {
			displaced = append(displaced, name)
			continue
		}
		h.apply(1)
		holds[name] = h
	}
	sort.Strings(displaced)
	return displaced
}
