package daemon

import (
	"context"
	"testing"

	"github.com/hafencity-dev/kran/internal/store"
)

// ExtNode lets the external test package (which may import the real kran
// run, internal/cli) drive the in-memory test cluster of this package.
type ExtNode struct{ n *testNode }

// ExtTwoNodes is two nodes, a (the origin) placing every job on b.
func ExtTwoNodes(t *testing.T) (a, b *ExtNode) {
	_, na, nb := twoNodes(t)
	return &ExtNode{na}, &ExtNode{nb}
}

func (e *ExtNode) Sock() string { return e.n.sock() }
func (e *ExtNode) Start()       { e.n.start() }

// Stop shuts the daemon down and waits until it is gone.
func (e *ExtNode) Stop() {
	e.n.stop()
}

// OnlyJob is the one stored job: its ID, whether it ended, its state.
func (e *ExtNode) OnlyJob() (id string, ended bool, state string) {
	js, err := e.n.store.ListJobs(context.Background(), store.JobQuery{Limit: 10})
	if err != nil || len(js) != 1 {
		return "", false, ""
	}
	return js[0].Spec.ID, js[0].State.Terminal(), string(js[0].State)
}

// Timing is the node's timing.
func (e *ExtNode) Timing() Timing { return e.n.timing }

// ExtShortDir is a short temporary directory (socket paths are length-bound).
func ExtShortDir(t *testing.T) string { return shortDir(t) }
