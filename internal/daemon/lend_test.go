package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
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
