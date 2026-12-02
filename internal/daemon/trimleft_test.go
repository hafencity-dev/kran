package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// TrimLeft makes fakeExec an execenv.LeftTrimmer.
func (f *fakeExec) TrimLeft(_ context.Context, olderThan time.Duration, dry bool) proto.TrimLeftResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trimLefts = append(f.trimLefts, fmt.Sprintf("%v:%s", dry, olderThan))
	return proto.TrimLeftResult{Node: f.node, DryRun: dry, OlderThanS: int64(olderThan / time.Second)}
}

func (f *fakeExec) trimLeftCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.trimLefts...)
}

func trimLeftOn(t *testing.T, n *testNode, node string, req proto.TrimLeftRequest) (proto.TrimLeftResult, error) {
	t.Helper()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, n.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	return cl.(interface {
		TrimLeft(context.Context, string, proto.TrimLeftRequest) (proto.TrimLeftResult, error)
	}).TrimLeft(ctx, node, req)
}

// kran trim --left-containers runs on the machine named, here or over the
// link (node.trim_left, accept.pause_from as for a trim), and only that: no
// other trim pass runs for it. An older peer, which does not know the
// method, removes nothing and runs no other trim in its place (SPEC §6.8).
func TestTrimLeftHereFromAPeerAndOnAnOlderPeer(t *testing.T) {
	c := newCluster(t, "a", "b", "old")
	a, b, old := c.nodes["a"], c.nodes["b"], c.nodes["old"]
	old.methodsOff = map[string]bool{proto.PeerNodeTrimLeft: true}
	startAll(c, "a", "b", "old")
	if res, err := trimLeftOn(t, a, "", proto.TrimLeftRequest{DryRun: true}); err != nil || res.Node != "a" || !res.DryRun {
		t.Fatalf("here: %+v %v", res, err)
	}
	if res, err := trimLeftOn(t, a, "b", proto.TrimLeftRequest{OlderThanS: 3 * 86400}); err != nil || res.Node != "b" || res.OlderThanS != 3*86400 {
		t.Fatalf("on b: %+v %v", res, err)
	}
	if got := strings.Join(a.exec.trimLeftCalls(), ","); got != "true:0s" {
		t.Fatalf("a: %s", got)
	}
	if got := strings.Join(b.exec.trimLeftCalls(), ","); got != "false:72h0m0s" {
		t.Fatalf("b: %s", got)
	}
	_, err := trimLeftOn(t, a, "old", proto.TrimLeftRequest{})
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "does not know `kran trim --left-containers` yet; nothing changed") {
		t.Fatalf("older peer: %v", err)
	}
	for _, n := range []*testNode{a, b, old} {
		if got := n.exec.trimCalls(); len(got) != 0 {
			t.Fatalf("a trim pass ran for it: %v", got)
		}
	}
	if got := old.exec.trimLeftCalls(); len(got) != 0 {
		t.Fatalf("the older peer: %v", got)
	}
	if _, err := trimLeftOn(t, a, "", proto.TrimLeftRequest{OlderThanS: -1}); err == nil {
		t.Fatal("a negative bound was taken")
	}
}
