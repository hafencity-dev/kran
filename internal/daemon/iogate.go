package daemon

import (
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// ioGate is the node's I/O-pressure gate (SPEC §6.3, accept.io_pressure_max
// and io_pressure_window): the node samples its own PSI some avg10 and
// closes the gate once every reading of a whole window was above the limit,
// so every origin sees one answer and a short spike admits. It opens at the
// first reading at or below the limit. It never touches a running job; the
// scheduler's admission and every origin's placement only stop new ones.
// Measured 2026-11-23 on mariuspc (WSL2, vhdx): 9 jobs booked at 61-86 % I/O
// pressure and 7 % CPU timed out on their own waits.
type ioGate struct {
	max    float64
	window time.Duration

	mu       sync.Mutex
	above    time.Time // first reading of the current run above max; zero: none
	pressure float64
}

// newIOGate returns a gate; max <= 0 is off (state is nil).
func newIOGate(max float64, window time.Duration) *ioGate {
	if window <= 0 {
		window = 60 * time.Second
	}
	return &ioGate{max: max, window: window}
}

// observe records one reading of the node's I/O pressure at now.
func (g *ioGate) observe(now time.Time, pressure float64) {
	if g == nil || g.max <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pressure = pressure
	switch {
	case pressure <= g.max:
		g.above = time.Time{}
	case g.above.IsZero():
		g.above = now
	}
}

// state is what the node publishes; nil when the gate is off.
func (g *ioGate) state(now time.Time) *proto.IOGate {
	if g == nil || g.max <= 0 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return &proto.IOGate{Max: g.max, WindowSeconds: int(g.window / time.Second), Pressure: g.pressure,
		Above: !g.above.IsZero() && now.Sub(g.above) >= g.window}
}
