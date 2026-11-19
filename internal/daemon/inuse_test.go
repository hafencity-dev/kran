package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A node says what its kran jobs use now (in_use), in its own state and
// across the link, beside allocated (what they were admitted with).
func TestInUseTravelsInStatus(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.start()
	a.start()
	var ns proto.NodeState
	waitFor(t, 10*time.Second, "b's in_use at a", func() bool {
		ns = viewOf(a, "b")
		return ns.Status == proto.NodeOnline && ns.InUse != nil
	})
	if own := viewOf(b, "b"); own.InUse == nil {
		t.Fatalf("b's own view has no in_use: %+v", own)
	}
}
