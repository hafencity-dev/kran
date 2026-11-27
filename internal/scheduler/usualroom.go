package scheduler

import (
	"fmt"
	"time"
)

// What a machine usually has free (SPEC §6.3, Queue). A job pinned to a
// machine that never has the room it asks for would hold that machine for
// good: nothing smaller could pass it, because the held job's start is not
// known. On 2026-11-27 a pinned job of 12.0 GiB waited 2 h 48 min on a
// machine whose VM never offered more than 9.6 GiB beside other load, and
// every smaller pinned job waited behind it.
//
// The scheduler keeps, per machine and runtime (VM or host), the most room
// kran could have booked there in each of the last hours' five-minute
// slots: the free room plus what kran's own jobs hold, so the figure does
// not fall because small jobs run (backfill must not starve the held job
// of its evidence); a job gives back its booking, or what it uses where
// that is more. A job that asks for more than that peak, on a machine
// watched long enough to trust it, and whose start no job's end brings
// closer (shadow.start is unknown), is not plausibly next: jobs that fit
// beside it pass it (mayPass) and its waiting reason says so. It keeps its
// place and its hold, and binds again the moment the peak reaches its ask.

const (
	// usualWindow: the peak looks back this far.
	usualWindow = time.Hour
	// usualSlot: the width of one slot of the history.
	usualSlot = 5 * time.Minute
	// usualWatched: a machine is watched this long before its peak is
	// trusted (a restarted scheduler, a node just linked, holds as ever).
	usualWatched = 10 * time.Minute
)

type usualSlotRoom struct {
	start time.Time
	mem   int64
}

// usualRoom is the history of one runtime of one machine.
type usualRoom struct {
	first time.Time
	slots []usualSlotRoom // oldest first
}

func (u *usualRoom) see(now time.Time, mem int64) {
	if u.first.IsZero() {
		u.first = now
	}
	slot := now.Truncate(usualSlot)
	if n := len(u.slots); n > 0 && u.slots[n-1].start.Equal(slot) {
		u.slots[n-1].mem = max(u.slots[n-1].mem, mem)
	} else {
		u.slots = append(u.slots, usualSlotRoom{slot, mem})
	}
	for len(u.slots) > 0 && now.Sub(u.slots[0].start) >= usualWindow+usualSlot {
		u.slots = u.slots[1:]
	}
}

// peak is the most room seen in the last hour; ok once the machine has been
// watched long enough.
func (u *usualRoom) peak(now time.Time) (mem int64, ok bool) {
	if u == nil || u.first.IsZero() || now.Sub(u.first) < usualWatched {
		return 0, false
	}
	for _, s := range u.slots {
		if now.Sub(s.start) < usualWindow+usualSlot {
			mem = max(mem, s.mem)
		}
	}
	return mem, true
}

// seeUsual records what each runtime of the machine could book for kran.
func (v *nodeView) seeUsual(now time.Time) {
	if v.e.st.Metrics.Time.IsZero() {
		return
	}
	if v.e.usual == nil {
		v.e.usual = map[bool]*usualRoom{}
	}
	for _, rt := range v.rts {
		mem := v.room(rt).Mem
		for _, a := range v.allocs {
			// Every job counts, also a host job beside a VM runtime: it
			// takes from the host's ledger the VM's room is judged by too,
			// and jobs that pass the held one must not keep the peak low.
			// What the job gives back: its booking, or what it uses where
			// the node says so (its programs may hold more than it is
			// booked at: a machine the owner's programs left looks empty).
			if a.live != nil {
				mem += max(a.book.Mem, a.live.Mem)
			} else {
				mem += a.book.Mem
			}
		}
		mem = min(mem, v.capMem(rt))
		u := v.e.usual[rt.vm]
		if u == nil {
			u = &usualRoom{}
			v.e.usual[rt.vm] = u
		}
		u.see(now, mem)
	}
}

// usualPeak is the most memory kran could have booked in rt's runtime in
// the last hour.
func (v *nodeView) usualPeak(vm bool, now time.Time) (int64, bool) {
	return v.e.usual[vm].peak(now)
}

// beyondUsual reports whether a job needing need is more than the runtime
// usually has, and the peak it is judged against.
func (v *nodeView) beyondUsual(vm bool, need int64, now time.Time) (int64, bool) {
	p, ok := v.usualPeak(vm, now)
	return p, ok && need > p
}

// neverFits is why a job pinned to a machine is refused at submit: it asks
// for more than the machine can ever offer in any runtime (its VM's size, or
// the memory less the reserve). Judged by the sizes, not by what other
// containers hold now: that comes back. "" for a job that is not pinned, a
// machine not yet reported, or one that may fit when room is free. Unpinned
// jobs larger than every machine still run alone on the largest (SPEC §6.3).
func (s *sched) neverFits(j *sjob, now time.Time) string {
	if j.req.Node == "" || s.nodes[j.req.Node] == nil {
		return ""
	}
	if st := s.nodes[j.req.Node].st; st.Info.CPUs == 0 && st.Info.MemTotal == 0 {
		return ""
	}
	v := s.view(j.req.Node, now)
	rts, why := s.eligible(j, v, now)
	if why != nil || len(rts) == 0 {
		return ""
	}
	ask := j.est.Mem
	if !v.e.st.MeasuredBooking && j.req.Mem > 0 {
		ask = j.req.Mem
	}
	var most int64
	for _, rt := range rts {
		ever := v.host.capMem
		if v.inVM(rt) && rt.rt.Mem < ever {
			ever = rt.rt.Mem
		}
		if ask <= ever {
			return ""
		}
		most = max(most, ever)
	}
	return fmt.Sprintf("needs %s, but %s can never offer more than %s (its memory or VM size less the reserve); pin it to a larger machine or ask for less",
		fmtBytes(ask), j.req.Node, fmtBytes(most))
}
