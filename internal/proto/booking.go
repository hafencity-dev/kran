package proto

import (
	"fmt"
	"strings"
)

// BookingSummary says what the node's kran jobs booked and use now
// (SPEC §6.3), e.g. "booked 6 cpus, 12.0 GiB · using 1.2 cpus, 3.4 GiB";
// "" when nothing is booked there or the node does not say (older).
func (n NodeState) BookingSummary() string {
	if n.InUse == nil || (n.Allocated.CPUs <= 0 && n.Allocated.Mem <= 0) {
		return ""
	}
	return "booked " + resWords(n.Allocated) + " · using " + resWords(*n.InUse)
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
