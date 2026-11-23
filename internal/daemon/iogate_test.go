package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The node's I/O-pressure gate (SPEC §6.3): the node samples its own
// pressure; only a reading above the limit for the whole window closes it.
func TestIOGateTracker(t *testing.T) {
	t0 := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	step := func(g *ioGate, at time.Duration, p float64) (above bool) {
		g.observe(t0.Add(at), p)
		gate := g.state(t0.Add(at))
		return gate != nil && gate.Above
	}
	t.Run("sustained above the window closes it, below opens it", func(t *testing.T) {
		g := newIOGate(50, 60*time.Second)
		for at := time.Duration(0); at < 60*time.Second; at += 5 * time.Second {
			if step(g, at, 72) {
				t.Fatalf("closed after %s, before the window", at)
			}
		}
		if !step(g, 60*time.Second, 72) {
			t.Fatal("not closed after 60 s above the limit")
		}
		gate := g.state(t0.Add(60 * time.Second))
		if gate.Max != 50 || gate.WindowSeconds != 60 || gate.Pressure != 72 {
			t.Fatalf("gate %+v", gate)
		}
		if !step(g, 65*time.Second, 12) {
			t.Fatal("opened at the first low reading, not after a whole window of calm")
		}
		for at := 70 * time.Second; at < 125*time.Second; at += 5 * time.Second {
			if !step(g, at, 12) {
				t.Fatalf("opened after %s of calm, before the window", at-65*time.Second)
			}
		}
		if step(g, 125*time.Second, 12) {
			t.Fatal("still closed after a whole window at or below the reopen level")
		}
	})
	t.Run("a short spike admits", func(t *testing.T) {
		g := newIOGate(50, 60*time.Second)
		for at := time.Duration(0); at <= 40*time.Second; at += 5 * time.Second {
			if step(g, at, 90) {
				t.Fatalf("a spike of %s closed it", at)
			}
		}
		step(g, 45*time.Second, 10)
		for at := 50 * time.Second; at <= 100*time.Second; at += 5 * time.Second {
			if step(g, at, 90) {
				t.Fatalf("the window did not start over after a dip (at %s)", at)
			}
		}
	})
	t.Run("a flickering pressure neither closes nor reopens", func(t *testing.T) {
		g := newIOGate(50, 60*time.Second)
		flick := func(from, to time.Duration) (closedAt []time.Duration) {
			for at, i := from, 0; at <= to; at, i = at+5*time.Second, i+1 {
				p := 45.0 // inside the band: between limit-10 and the limit
				if i%2 == 1 {
					p = 60
				}
				if step(g, at, p) {
					closedAt = append(closedAt, at)
				}
			}
			return
		}
		if c := flick(0, 300*time.Second); len(c) > 0 {
			t.Fatalf("closed by 45/60 flicker at %v", c)
		}
		for at := 305 * time.Second; at <= 400*time.Second; at += 5 * time.Second {
			step(g, at, 80) // really saturated: closes
		}
		if !step(g, 400*time.Second, 80) {
			t.Fatal("did not close under sustained 80")
		}
		for at, i := 405*time.Second, 0; at <= 700*time.Second; at, i = at+5*time.Second, i+1 {
			p := 45.0
			if i%2 == 1 {
				p = 60
			}
			if !step(g, at, p) {
				t.Fatalf("a closed gate opened at %s under 45/60 flicker", at)
			}
		}
	})
	t.Run("a stale sample does not hold it closed", func(t *testing.T) {
		g := newIOGate(50, 60*time.Second)
		for at := time.Duration(0); at <= 60*time.Second; at += 5 * time.Second {
			g.observeSample(t0.Add(at), proto.NodeMetrics{Time: t0.Add(at), IOPressure: 90}, 15*time.Second)
		}
		if gate := g.state(t0.Add(60 * time.Second)); !gate.Above {
			t.Fatal("not closed")
		}
		// The sample stops being refreshed: its Time stays at 60 s.
		g.observeSample(t0.Add(90*time.Second), proto.NodeMetrics{Time: t0.Add(60 * time.Second), IOPressure: 90}, 15*time.Second)
		if gate := g.state(t0.Add(90 * time.Second)); gate.Above {
			t.Fatal("a 30 s old sample held the gate closed")
		}
		g.observeSample(t0.Add(95*time.Second), proto.NodeMetrics{IOPressure: 90}, 15*time.Second) // never timed
		if gate := g.state(t0.Add(95 * time.Second)); gate.Above {
			t.Fatal("an untimed sample closed it")
		}
	})
	t.Run("zero is off", func(t *testing.T) {
		g := newIOGate(0, 60*time.Second)
		for at := time.Duration(0); at <= 10*time.Minute; at += 5 * time.Second {
			g.observe(t0.Add(at), 99)
		}
		if gate := g.state(t0.Add(10 * time.Minute)); gate != nil {
			t.Fatalf("off, yet published %+v", gate)
		}
	})
}

// The gate travels in the node's state, so every origin sees the node's own
// answer: closed once its pressure stayed above the limit for the window, and
// absent where the limit is off (an older node looks the same).
func TestIOGateTravelsInStatus(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	b.cfg.Accept.IOPressureMax, b.cfg.Accept.IOPressureWindow = 50, time.Second
	b.prober.mu.Lock()
	b.prober.m.IOPressure = 72
	b.prober.mu.Unlock()
	cc.prober.mu.Lock()
	cc.prober.m.IOPressure = 72 // no limit configured there
	cc.prober.mu.Unlock()
	for _, n := range []*testNode{b, cc, a} {
		n.start()
	}
	waitFor(t, 15*time.Second, "b's closed gate at a", func() bool {
		g := viewOf(a, "b").IOGate
		return g != nil && g.Above && g.Max == 50 && g.WindowSeconds == 1 && g.Pressure == 72
	})
	waitFor(t, 15*time.Second, "c online at a", func() bool { return viewOf(a, "c").Status == proto.NodeOnline })
	if g := viewOf(a, "c").IOGate; g != nil {
		t.Fatalf("c has no limit, yet a sees a gate %+v", g)
	}
}
