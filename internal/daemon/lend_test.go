package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Bookings follow use (SPEC §6.3): a node says how it books its jobs and
// what they lend and use, in its own state and across the link, so every
// scheduler lends on it (or not) by the node's own setting.
func TestBookingsTravelInStatus(t *testing.T) {
	for _, tc := range []struct {
		cfg, want string
	}{{"", proto.BookingsUse}, {proto.BookingsUse, proto.BookingsUse}, {proto.BookingsAsk, proto.BookingsAsk}} {
		t.Run("bookings="+tc.cfg, func(t *testing.T) {
			c := newCluster(t, "a", "b")
			a, b := c.nodes["a"], c.nodes["b"]
			b.cfg.Accept.Bookings = tc.cfg
			b.start()
			a.start()
			var ns proto.NodeState
			waitFor(t, 10*time.Second, "b's bookings at a", func() bool {
				ns = viewOf(a, "b")
				return ns.Status == proto.NodeOnline && ns.Bookings != ""
			})
			if ns.Bookings != tc.want || ns.Lent == nil || ns.InUse == nil {
				t.Fatalf("b at a: bookings %q lent %v in_use %v, want %q and both figures", ns.Bookings, ns.Lent, ns.InUse, tc.want)
			}
			if own := viewOf(b, "b"); own.Bookings != tc.want || own.Lent == nil || own.InUse == nil {
				t.Fatalf("b's own view: bookings %q lent %v in_use %v", own.Bookings, own.Lent, own.InUse)
			}
		})
	}
}

// A job's memory cap comes from its ask (the placement's alloc, which
// lending never changes) and the memory measured when it starts, never
// from a booking or the scheduler's free figure, which counts lent room
// (SPEC §6.3, §6.8). Two jobs placed into lent room are each capped by
// what the machine really has then, not by what lending made look free.
func TestCapFromAskAndMeasuredMemory(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	ask := proto.Resources{CPUs: 2, Mem: 10 << 30}
	for _, tc := range []struct {
		name     string
		explicit bool
		avail    int64
		want     int64
	}{
		// --mem 10G: twice the ask, at most what is available.
		{"--mem, little available", true, 12 << 30, 12 << 30},
		{"--mem, much available", true, 40 << 30, 20 << 30},
		// The default cap (no kran.slice here): twice the estimate, at
		// least 8 GiB, at most what is available, never below the ask.
		{"estimate, little available", false, 12 << 30, 12 << 30},
		{"estimate, less than the ask available", false, 6 << 30, 10 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.prober.mu.Lock()
			a.prober.m.MemAvailable = tc.avail
			a.prober.mu.Unlock()
			e := &jobEntry{d: d, id: "j"}
			if tc.explicit {
				e.job.Spec.Req.Mem = ask.Mem
			}
			env := d.localEnvelope(e, scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: ask})
			if env.MemMax != tc.want {
				t.Fatalf("cap %d GiB, want %d GiB (ask %d GiB, %d GiB measured available)",
					env.MemMax>>30, tc.want>>30, ask.Mem>>30, tc.avail>>30)
			}
		})
	}
}
