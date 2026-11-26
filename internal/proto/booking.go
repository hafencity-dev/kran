package proto

import (
	"fmt"
	"strings"
)

// BookingSummary says what the node's kran jobs asked for, are booked at
// and use now (SPEC §6.3), e.g. "asked 12 cpus, 48.0 GiB · booked 6 cpus,
// 12.0 GiB · using 1.2 cpus, 3.4 GiB"; without "asked" where nothing is
// lent (booked = asked) or the node does not say its bookings (older); ""
// when nothing is booked there or the node does not say what it uses.
func (n NodeState) BookingSummary() string {
	if n.InUse == nil || (n.Allocated.CPUs <= 0 && n.Allocated.Mem <= 0) {
		return ""
	}
	s := "booked " + resWords(n.Allocated)
	if b := n.Booked; b != nil && resWords(*b) != resWords(n.Allocated) {
		s = "asked " + resWords(n.Allocated) + " · booked " + resWords(*b)
		if a := n.BookedByAsk; a != nil && b.Mem > 0 {
			// Memory booked by use vs by ask (SPEC §6.3).
			s += fmt.Sprintf(" (memory by use %s, by ask %s)", fmtGiBWords(max(0, b.Mem-a.Mem)), fmtGiBWords(min(a.Mem, b.Mem)))
		}
	}
	return s + " · using " + resWords(*n.InUse)
}

// BookingWords says what a placed job asked for, what it is booked at and
// what it uses now (SPEC §6.6): "asked 8 cpus, 12.0 GiB · booked 2 cpus,
// 3.6 GiB · using 0.4 cpus, 1.2 GiB". What it asked for is its flags where
// given, else its estimate; "" before it is placed.
func (j Job) BookingWords() string {
	if j.Alloc.CPUs <= 0 && j.Alloc.Mem <= 0 {
		return ""
	}
	asked := Resources{CPUs: j.Estimate.CPUs, Mem: j.Estimate.Mem}
	if j.Spec.Req.CPUs > 0 {
		asked.CPUs = j.Spec.Req.CPUs
	}
	if j.Spec.Req.Mem > 0 {
		asked.Mem = j.Spec.Req.Mem
	}
	booked := j.Alloc
	if j.Booked != nil {
		booked = *j.Booked // less where it lends (SPEC §6.3)
	}
	s := "asked " + resWords(asked) + " · booked " + resWords(booked)
	if j.Live != nil {
		s += " · using " + resWords(*j.Live)
	}
	return s
}

// ReserveSummary says what the node keeps free from kran's jobs and, when
// `kran reserve` set it, who did and how to undo it (SPEC §6.13):
// "keeps 4 cpus, 12.0 GiB free (set from desktop at Nov 19 14:03; kran
// reserve laptop --clear)".
func (n NodeState) ReserveSummary() string {
	s := "keeps " + resWords(n.Reserve) + " free"
	if n.ReserveBy == "" {
		return s
	}
	when := ""
	if !n.ReserveAt.IsZero() {
		when = " at " + n.ReserveAt.Local().Format("Jan 2 15:04")
	}
	return fmt.Sprintf("%s (set from %s%s; kran reserve %s --clear)", s, n.ReserveBy, when, n.Info.Name)
}

func resWords(r Resources) string {
	c := strings.TrimSuffix(fmt.Sprintf("%.1f", r.CPUs), ".0")
	return fmt.Sprintf("%s cpus, %.1f GiB", c, float64(r.Mem)/(1<<30))
}

// fmtGiBWords renders memory as resWords does: "3.4 GiB".
func fmtGiBWords(b int64) string { return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30)) }
