package proto

import (
	"strings"
	"testing"
)

// kran status says how much booked memory follows use and how much jobs
// book at their ask (SPEC §6.3).
func TestBookingSummarySaysByUseAndByAsk(t *testing.T) {
	const g = int64(1) << 30
	n := NodeState{Allocated: Resources{CPUs: 12, Mem: 48 * g}, Booked: &Resources{CPUs: 6, Mem: 12 * g},
		BookedByAsk: &Resources{Mem: 8 * g}, InUse: &Resources{CPUs: 1, Mem: 3 * g}}
	if s := n.BookingSummary(); !strings.Contains(s, "booked 6 cpus, 12.0 GiB (memory by use 4.0 GiB, by ask 8.0 GiB)") {
		t.Fatalf("summary %q", s)
	}
	n.BookedByAsk = nil // an older node
	if s := n.BookingSummary(); strings.Contains(s, "by use") {
		t.Fatalf("summary %q from an older node", s)
	}
}
