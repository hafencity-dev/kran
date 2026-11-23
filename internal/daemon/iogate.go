package daemon

import (
	"math"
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
	aboveAt  time.Time // first reading of the current run above max; zero: none
	belowAt  time.Time // first reading of the current run at or below the reopen level (closed gate only)
	closed   bool
	pressure float64
}

// newIOGate returns a gate; max <= 0 is off (state is nil).
func newIOGate(max float64, window time.Duration) *ioGate {
	if window <= 0 {
		window = 60 * time.Second
	}
	return &ioGate{max: max, window: window}
}

// reopenLevel is where a closed gate starts to count its window of calm:
// ten points under the limit (at least half of it, for a small limit). A
// reading between that and the limit neither closes nor reopens, so a
// pressure that hovers at the limit does not flap the gate and flood the
// node with the whole backlog at once. (Letting one job in per window while
// above the limit was considered and left out: the running jobs are what
// keeps the pressure up, an origin's view of the node lags a metrics
// interval, and one answer per node is simpler to read.)
func (g *ioGate) reopenLevel() float64 { return math.Max(g.max-10, g.max/2) }

// observeSample feeds the gate a metrics sample; one older than maxAge (or
// without a time) is no reading: the gate opens, because a number that is
// not being refreshed must not hold a node closed.
func (g *ioGate) observeSample(now time.Time, m proto.NodeMetrics, maxAge time.Duration) {
	if g == nil || g.max <= 0 {
		return
	}
	if m.Time.IsZero() || now.Sub(m.Time) > maxAge {
		g.mu.Lock()
		g.aboveAt, g.belowAt, g.closed = time.Time{}, time.Time{}, false
		g.mu.Unlock()
		return
	}
	g.observe(now, m.IOPressure)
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
	case pressure > g.max:
		g.belowAt = time.Time{}
		if g.aboveAt.IsZero() {
			g.aboveAt = now
		}
		if now.Sub(g.aboveAt) >= g.window {
			g.closed = true
		}
	case pressure <= g.reopenLevel():
		g.aboveAt = time.Time{}
		if g.closed {
			if g.belowAt.IsZero() {
				g.belowAt = now
			}
			if now.Sub(g.belowAt) >= g.window {
				g.closed, g.belowAt = false, time.Time{}
			}
		}
	default: // between the reopen level and the limit
		g.aboveAt, g.belowAt = time.Time{}, time.Time{}
	}
}

// state is what the node publishes; nil when the gate is off.
func (g *ioGate) state(now time.Time) *proto.IOGate {
	if g == nil || g.max <= 0 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return &proto.IOGate{Max: g.max, WindowSeconds: int(g.window / time.Second), Pressure: g.pressure, Above: g.closed}
}
