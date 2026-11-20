package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestClassCapMemAfterItsVictims (review R5b): the memory a job of the class
// may use for its cap once the loans it ended are gone. A reading from inside
// the runtime taken after they went is the witness; an older one gets what
// they held added back; never more than the runtime's size; a runtime that
// shares the host's memory (0) and a start without victims are left alone.
func TestClassCapMemAfterItsVictims(t *testing.T) {
	const gib = int64(1) << 30
	gone := time.Date(2026, 11, 20, 18, 0, 0, 0, time.UTC)
	info := proto.NodeInfo{Runtimes: []proto.Runtime{{Kind: proto.RuntimeContainer, Mem: 32 * gib}}}
	reading := func(at time.Time, avail int64) proto.NodeMetrics {
		return proto.NodeMetrics{Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
			MemAvailable: 10 * gib, Inside: &proto.RuntimeInside{Time: at, MemAvailable: avail}}}}
	}
	for _, c := range []struct {
		name               string
		m                  proto.NodeMetrics
		avail, freed, want int64
	}{
		{"an inside reading after they went", reading(gone.Add(time.Second), 20*gib), 10 * gib, 8 * gib, 20 * gib},
		{"an inside reading from before", reading(gone.Add(-time.Second), 10*gib), 10 * gib, 8 * gib, 18 * gib},
		{"no inside reading", proto.NodeMetrics{}, 10 * gib, 8 * gib, 18 * gib},
		{"never more than the runtime", reading(gone.Add(-time.Second), 30*gib), 30 * gib, 8 * gib, 32 * gib},
		{"the host's memory", reading(gone.Add(-time.Second), 10*gib), 0, 8 * gib, 0},
		{"no victims", reading(gone.Add(-time.Second), 10*gib), 10 * gib, 0, 10 * gib},
	} {
		if got := capMemAfterVictims(info, proto.RuntimeContainer, c.m, c.avail, c.freed, gone); got != c.want {
			t.Errorf("%s: %d GiB, want %d GiB", c.name, got/gib, c.want/gib)
		}
	}
}
