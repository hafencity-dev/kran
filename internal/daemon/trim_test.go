package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Trim by hand (`kran trim`, SPEC §6.2): a machine runs its own trim pass
// now, typed on it or asked over the link.

// Trim makes fakeExec an execenv.Trimmer: it records the call and answers
// a fixed result.
func (f *fakeExec) Trim(_ context.Context, dry bool) proto.TrimResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trims = append(f.trims, dry)
	return proto.TrimResult{Node: f.node, DryRun: dry, Blobs: 3, BlobsFreed: 3 << 30}
}

func (f *fakeExec) trimCalls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.trims...)
}

func trimOn(t *testing.T, n *testNode, node string, dry bool) (proto.TrimResult, error) {
	t.Helper()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, n.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	return cl.(interface {
		Trim(context.Context, string, proto.TrimRequest) (proto.TrimResult, error)
	}).Trim(ctx, node, proto.TrimRequest{DryRun: dry})
}

// a trims itself (by name or without one) and b over the link; b's pass
// runs on b, and the dry flag arrives there.
func TestTrimLocalAndFromAPeer(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	startAll(c, "a", "b")
	if res, err := trimOn(t, a, "", false); err != nil || res.Node != "a" || res.BlobsFreed != 3<<30 {
		t.Fatalf("local: %+v %v", res, err)
	}
	if res, err := trimOn(t, a, "a", true); err != nil || !res.DryRun {
		t.Fatalf("by its own name: %+v %v", res, err)
	}
	if got := a.exec.trimCalls(); len(got) != 2 || got[0] || !got[1] {
		t.Fatalf("a's passes: %v", got)
	}
	if got := b.exec.trimCalls(); len(got) != 0 {
		t.Fatalf("b trimmed by a local request on a: %v", got)
	}
	res, err := trimOn(t, a, "b", true)
	if err != nil || res.Node != "b" || !res.DryRun {
		t.Fatalf("a trims b: %+v %v", res, err)
	}
	if got := b.exec.trimCalls(); len(got) != 1 || !got[0] {
		t.Fatalf("b's passes: %v", got)
	}
	if got := a.exec.trimCalls(); len(got) != 2 {
		t.Fatalf("a ran a pass for b's trim: %v", got)
	}
	if _, err := trimOn(t, a, "nobody", false); err == nil || !strings.Contains(err.Error(), "no machine named nobody") {
		t.Fatalf("unknown machine: %v", err)
	}
}

// A machine that names who may pause it takes a trim only from them.
func TestTrimFollowsPauseFrom(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	b.cfg.Accept.PauseFrom = []string{"a"}
	startAll(c, "a", "b", "c")
	_, err := trimOn(t, cc, "b", false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "only from a") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("c trims b: %v", err)
	}
	if got := b.exec.trimCalls(); len(got) != 0 {
		t.Fatalf("b trimmed for c: %v", got)
	}
	if _, err := trimOn(t, a, "b", false); err != nil {
		t.Fatalf("a, which b names: %v", err)
	}
}

// A peer that does not know node.trim, or cannot be asked, trims nothing,
// and the call says why.
func TestTrimOfAnOlderOrUnreachablePeer(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.methodsOff = map[string]bool{proto.PeerNodeTrim: true}
	startAll(c, "a", "b")
	_, err := trimOn(t, a, "b", false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "does not know `kran trim` yet") {
		t.Fatalf("older b: %v", err)
	}
	b.stop()
	waitFor(t, 10*time.Second, "b offline at a", func() bool { return viewOf(a, "b").Status == proto.NodeOffline })
	_, err = trimOn(t, a, "b", false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "could not be asked") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("unreachable b: %v", err)
	}
	if got := b.exec.trimCalls(); len(got) != 0 {
		t.Fatalf("b trimmed: %v", got)
	}
}
