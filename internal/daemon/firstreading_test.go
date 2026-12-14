package daemon

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// What a daemon has not read once since it started (SPEC §6.3, "the first
// reading"): its host before the prober's first sample, and a Mac's Linux VM
// before its first reading from inside; a reading inside that fails later is
// not unread again.
func TestUnreadNamesWhatThisDaemonHasNotReadOnce(t *testing.T) {
	var d Daemon
	info := proto.NodeInfo{OS: "darwin", MemTotal: 48 << 30, Runtimes: []proto.Runtime{
		{Kind: proto.RuntimeNative, OS: "darwin", Available: true},
		{Kind: proto.RuntimeContainer, OS: "linux", Mem: 27 << 30, Available: true},
	}}
	inside := map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {Inside: &proto.RuntimeInside{Time: t0d, MemTotal: 27 << 30}}}
	for _, c := range []struct {
		name string
		m    proto.NodeMetrics
		want []string
	}{
		{"nothing read", proto.NodeMetrics{}, []string{proto.UnreadHost, proto.UnreadInside(proto.RuntimeContainer)}},
		{"the host, not inside", proto.NodeMetrics{Time: t0d}, []string{proto.UnreadInside(proto.RuntimeContainer)}},
		{"both", proto.NodeMetrics{Time: t0d, Runtimes: inside}, nil},
		{"inside fails later", proto.NodeMetrics{Time: t0d}, nil},
	} {
		if got := d.unread(c.m, info); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	linux := proto.NodeInfo{OS: "linux", MemTotal: 64 << 30, Runtimes: []proto.Runtime{{Kind: proto.RuntimeContainer, OS: "linux", Mem: 64 << 30, Available: true}}}
	var e Daemon
	if got := e.unread(proto.NodeMetrics{Time: t0d}, linux); got != nil {
		t.Errorf("a Linux node's engine on its own kernel has nothing to read inside: %q", got)
	}
}

var t0d = time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)

// A node whose daemon has not taken its first host sample answers busy to
// an admission, so the origin runs the job elsewhere (here: itself, its
// fallback) and nothing starts on the node; after its first sample it takes
// jobs again.
func TestANodeBeforeItsFirstSampleIsBusy(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.real = true
	b.prober.mu.Lock()
	b.prober.unsampled = true
	b.prober.mu.Unlock()
	b.start()
	a.start()
	c.waitOnline("a", "b")
	if u := viewOf(b, "b").Unread; !slices.Contains(u, proto.UnreadHost) {
		t.Fatalf("b's own state before its first sample: unread %q", u)
	}
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat f"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node == "b" {
		t.Fatalf("%v %+v: want it run away from b", err, res.exit)
	}
	if n := b.exec.startedCount(); n != 0 {
		t.Fatalf("b started %d jobs before its first sample", n)
	}
	var said bool
	for _, n := range res.notices {
		said = said || strings.Contains(n.Message, "has not read its memory since its daemon started")
	}
	if !said {
		t.Errorf("no notice names b's missing reading: %+v", res.notices)
	}
	b.prober.mu.Lock()
	b.prober.unsampled = false
	b.prober.mu.Unlock()
	// The self loop's next pass, taken now instead of waited for.
	b.daemon().publishSelf()
	if u := viewOf(b, "b").Unread; len(u) != 0 {
		t.Fatalf("b's own state after its first sample: unread %q", u)
	}
	res, err = runCLI(ctx, a.sock(), shSpec(ws, "cat f"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("%v %+v: want it run on b after its first sample; notices %+v", err, res.exit, res.notices)
	}
}

// Review BUG 4: Unread travels over real peerStatus so origin's real scheduler
// sees UnreadHost immediately and skips b without sending an admission RPC,
// then places on b once b completes its first sample and publishes.
func TestPeerStatusCarriesUnreadForFirstReadingParity(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.real = true
	b.real = true
	// Make a small so remote placement prefers b when b is eligible.
	a.prober.mu.Lock()
	a.prober.info.CPUs = 2
	a.prober.info.MemTotal = 4 << 30
	a.prober.m.MemAvailable = 4 << 30
	a.prober.mu.Unlock()
	b.prober.mu.Lock()
	b.prober.unsampled = true
	b.prober.mu.Unlock()
	b.start()
	a.start()

	// Peer status round-trip: a must see b online with b.Unread containing UnreadHost!
	waitFor(t, 10*time.Second, "a sees b online with UnreadHost over peerStatus", func() bool {
		ns := viewOf(a, "b")
		return ns.Status == proto.NodeOnline && slices.Contains(ns.Unread, proto.UnreadHost)
	})

	// Once b takes its first sample and publishes, a sees Unread cleared!
	b.prober.mu.Lock()
	b.prober.unsampled = false
	b.prober.mu.Unlock()
	b.daemon().publishSelf()
	waitFor(t, 10*time.Second, "a sees b.Unread cleared", func() bool {
		return len(viewOf(a, "b").Unread) == 0
	})
}
