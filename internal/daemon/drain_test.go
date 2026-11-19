package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Draining (pausing) a machine from any machine linked with it, SPEC §6.9.

// viewOf is how n's daemon shows the machine name.
func viewOf(n *testNode, name string) proto.NodeState {
	for _, ns := range n.daemon().State().Nodes {
		if ns.Info.Name == name {
			return ns
		}
	}
	return proto.NodeState{}
}

func waitView(t *testing.T, n *testNode, name string, want proto.NodeStatus, reason string) proto.NodeState {
	t.Helper()
	var ns proto.NodeState
	waitFor(t, 10*time.Second, n.name+" shows "+name+" "+string(want)+" "+reason, func() bool {
		ns = viewOf(n, name)
		return ns.Status == want && strings.Contains(ns.Reason, reason)
	})
	return ns
}

func setDrain(t *testing.T, n *testNode, name string, on, here bool) (proto.DrainResult, error) {
	t.Helper()
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, n.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	return cl.SetDrain(ctx, name, on, here)
}

func conflict(err error) (string, bool) {
	var ae *client.APIError
	if errors.As(err, &ae) && ae.Status == 409 {
		return ae.Error(), true
	}
	return "", false
}

func startAll(c *cluster, names ...string) {
	for _, n := range names {
		c.nodes[n].start()
	}
	waitLinked(c, names...)
}

// waitLinked waits until each of names sees each other one online.
func waitLinked(c *cluster, names ...string) {
	for _, a := range names {
		for _, b := range names {
			if a != b {
				waitFor(c.t, 10*time.Second, b+" online at "+a, func() bool {
					ns := viewOf(c.nodes[a], b)
					return ns.Status == proto.NodeOnline && ns.Link.Connected && ns.Info.CPUs > 0
				})
			}
		}
	}
}

// TestDrainOfAPeerIsForwardedToIt: `kran drain b` typed on a makes b drain
// itself, so c sees it too, with who asked; `kran resume b` typed on c
// resumes it for every machine.
func TestDrainOfAPeerIsForwardedToIt(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	startAll(c, "a", "b", "c")

	res, err := setDrain(t, a, "b", true, false)
	if err != nil || !res.Mesh || res.Scope != proto.DrainMesh || res.DrainedBy != "a" || res.Here {
		t.Fatalf("drain b from a: %+v %v", res, err)
	}
	own := waitView(t, b, "b", proto.NodeDraining, "drained from a")
	if own.DrainedBy != "a" || own.DrainedAt.IsZero() {
		t.Fatalf("b's own state: %+v", own)
	}
	seen := waitView(t, cc, "b", proto.NodeDraining, "drained from a")
	if seen.DrainedBy != "a" || !strings.Contains(seen.Reason, "undo: kran resume b") {
		t.Fatalf("c's view of b: %+v", seen)
	}
	// Nothing new starts on b from c's scheduler: it is draining there.
	if ns, _ := cc.scheduler().node("b"); ns.Status != proto.NodeDraining {
		t.Fatalf("c's scheduler sees b %s", ns.Status)
	}

	res, err = setDrain(t, cc, "b", false, false)
	if err != nil || res.Draining || res.Mesh || res.Scope != proto.DrainMesh {
		t.Fatalf("resume b from c: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")
	waitView(t, a, "b", proto.NodeOnline, "")
	waitView(t, cc, "b", proto.NodeOnline, "")
}

// TestResumeFromAnotherMachineIsNotAFalseSuccess: a resume typed on a for a
// b that drained ITSELF really resumes b; when b cannot be resumed from
// elsewhere (an older kran there) the call fails with what b's state is.
func TestResumeFromAnotherMachineIsNotAFalseSuccess(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	startAll(c, "a", "b")

	if _, err := setDrain(t, b, "b", true, false); err != nil {
		t.Fatal(err)
	}
	waitView(t, a, "b", proto.NodeDraining, "drained on b")
	res, err := setDrain(t, a, "b", false, false)
	if err != nil || res.Draining {
		t.Fatalf("resume of a self-drained b from a: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")

	// b as an older kran: drain it on itself, then resume from a.
	b.stop()
	b.methodsOff = map[string]bool{proto.PeerNodeDrain: true}
	b.start()
	c.waitOnline("a", "b")
	if _, err := setDrain(t, b, "b", true, false); err != nil {
		t.Fatal(err)
	}
	waitView(t, a, "b", proto.NodeDraining, "drained on b")
	_, err = setDrain(t, a, "b", false, false)
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "does not know this yet") || !strings.Contains(msg, "still draining itself") {
		t.Fatalf("resume of an older, self-drained b must fail and say so: %v", err)
	}
	if own := viewOf(b, "b"); own.Status != proto.NodeDraining {
		t.Fatalf("b's own state changed: %+v", own)
	}
}

// TestDrainOfAnUnreachablePeerHoldsHereAndSaysSo: with b down, a drain of
// b typed on a holds only on a, and the call says so (409); b, back, is
// not drained, and c sends it jobs.
func TestDrainOfAnUnreachablePeerHoldsHereAndSaysSo(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	startAll(c, "a", "b", "c")
	b.stop()
	waitFor(t, 10*time.Second, "b offline at a", func() bool { return viewOf(a, "b").Status == proto.NodeOffline })

	_, err := setDrain(t, a, "b", true, false)
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "could not be asked") || !strings.Contains(msg, "drained here only") {
		t.Fatalf("drain of an unreachable b: %v", err)
	}
	b.start()
	waitView(t, a, "b", proto.NodeDraining, "drained from a only")
	waitView(t, cc, "b", proto.NodeOnline, "")
	if own := viewOf(b, "b"); own.Status != proto.NodeOnline {
		t.Fatalf("b drained itself without being asked: %+v", own)
	}
	// A resume now reaches b and lifts a's own hold.
	if res, err := setDrain(t, a, "b", false, false); err != nil || res.Draining {
		t.Fatalf("resume: %+v %v", res, err)
	}
	waitView(t, a, "b", proto.NodeOnline, "")
}

// TestDrainOfAnOlderPeerHoldsHereAndSaysSo: a peer whose kran does not know
// node.drain is drained from here only, with a sentence that says why.
func TestDrainOfAnOlderPeerHoldsHereAndSaysSo(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	b.methodsOff = map[string]bool{proto.PeerNodeDrain: true}
	startAll(c, "a", "b", "c")

	_, err := setDrain(t, a, "b", true, false)
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "does not know this yet") || !strings.Contains(msg, "drained here only") {
		t.Fatalf("drain of an older b: %v", err)
	}
	waitView(t, a, "b", proto.NodeDraining, "drained from a only")
	if own := viewOf(b, "b"); own.Status != proto.NodeOnline {
		t.Fatalf("older b drained: %+v", own)
	}
	if v := viewOf(cc, "b"); v.Status != proto.NodeOnline {
		t.Fatalf("c sees the older b %s", v.Status)
	}
}

// TestDrainHereKeepsTheOldMeaning: --here stops only this machine's sends
// (what `kran drain <peer>` did before, and still does on an older kran).
func TestDrainHereKeepsTheOldMeaning(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	startAll(c, "a", "b", "c")

	res, err := setDrain(t, a, "b", true, true)
	if err != nil || res.Scope != proto.DrainHere || !res.Here || res.Mesh {
		t.Fatalf("drain --here: %+v %v", res, err)
	}
	waitView(t, a, "b", proto.NodeDraining, "drained from a only")
	if own := viewOf(b, "b"); own.Status != proto.NodeOnline {
		t.Fatalf("b drained itself: %+v", own)
	}
	if v := viewOf(cc, "b"); v.Status != proto.NodeOnline {
		t.Fatalf("c sees b %s", v.Status)
	}
	// It survives a restart of a, as before.
	a.stop()
	a.start()
	waitView(t, a, "b", proto.NodeDraining, "drained from a only")
	if res, err := setDrain(t, a, "b", false, true); err != nil || res.Draining {
		t.Fatalf("resume --here: %+v %v", res, err)
	}
	waitView(t, a, "b", proto.NodeOnline, "")
}

// TestDrainOverAOneWayLink: a dials b and b never dials a (b may not log
// in to a). a drains and resumes b; b can drain a too, over the session a
// opened (both are linked with each other).
func TestDrainOverAOneWayLink(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.peers.set([]PeerConfig{{Name: "b", ID: "b-id", Addresses: []string{"mem"}, Direction: "outbound"}})
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	startAll(c, "b", "a")

	if res, err := setDrain(t, a, "b", true, false); err != nil || !res.Mesh {
		t.Fatalf("drain b from a over a one-way link: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeDraining, "drained from a")
	if res, err := setDrain(t, a, "b", false, false); err != nil || res.Draining {
		t.Fatalf("resume b from a: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")

	if res, err := setDrain(t, b, "a", true, false); err != nil || !res.Mesh {
		t.Fatalf("drain a from b over a's session: %+v %v", res, err)
	}
	waitView(t, a, "a", proto.NodeDraining, "drained from b")
}

// TestDrainNeedsALink: a machine with no link to b, and no link to a
// machine that links b, cannot drain it: the name is unknown to its
// daemon, and a session to b that is not linked gets nothing past hello.
// (One hop through a linked machine is allowed: TestDrainThroughThePeerThatLinksIt.)
func TestDrainNeedsALink(t *testing.T) {
	c := newCluster(t, "a", "b", "y", "z")
	b, z := c.nodes["b"], c.nodes["z"]
	linkOnly(c, [2]string{"a", "b"}, [2]string{"z", "y"})
	startAll(c, "a", "b")
	startAll(c, "z", "y")
	time.Sleep(5 * z.timing.MeshEvery) // z's mesh view has settled: it shows y only

	if _, err := setDrain(t, z, "b", true, false); !client.IsNotFound(err) {
		t.Fatalf("z drains b without a link: %v", err)
	}
	// By hand over the network: before hello, and as an unlinked node.
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	s, err := c.net.Dial(ctx, "z", "b")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := peerOneShot(ctx, s, proto.PeerNodeDrain, "", nodeDrainBody{On: true}, nil); peerCode(err) != codeHelloFirst {
		t.Fatalf("node.drain before hello: %v", err)
	}
	h := proto.Hello{Node: proto.NodeInfo{Name: "z", ID: "z-id"}, Protocol: protocolString()}
	if err := peerOneShot(ctx, s, proto.PeerHello, "", h, nil); peerCode(err) != codeNotLinked {
		t.Fatalf("hello of an unlinked node: %v", err)
	}
	if err := peerOneShot(ctx, s, proto.PeerNodeDrain, "", nodeDrainBody{On: true}, nil); peerCode(err) != codeHelloFirst {
		t.Fatalf("node.drain after a refused hello: %v", err)
	}
	if own := viewOf(b, "b"); own.Status != proto.NodeOnline {
		t.Fatalf("b drained by an unlinked node: %+v", own)
	}
}

// TestDrainSurvivesARestartOfTheDrainedMachine: a forwarded drain is b's
// own and outlives b's restart, with who asked; so does the resume.
func TestDrainSurvivesARestartOfTheDrainedMachine(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	startAll(c, "a", "b")

	if _, err := setDrain(t, a, "b", true, false); err != nil {
		t.Fatal(err)
	}
	before := waitView(t, b, "b", proto.NodeDraining, "drained from a")
	b.stop()
	b.start()
	after := waitView(t, b, "b", proto.NodeDraining, "drained from a")
	if after.DrainedBy != "a" || !after.DrainedAt.Equal(before.DrainedAt) {
		t.Fatalf("after b's restart: %+v (before %+v)", after, before)
	}
	c.waitOnlineOrDraining("a", "b")
	waitView(t, a, "b", proto.NodeDraining, "drained from a")
	if _, err := setDrain(t, a, "b", false, false); err != nil {
		t.Fatal(err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")
	b.stop()
	b.start()
	waitView(t, b, "b", proto.NodeOnline, "")
}

// TestStartDrainedHoldsUntilResumedAndResumeHolds: accept.start_drained
// makes a machine join drained; a resume from another machine lets it take
// jobs, and that holds across restarts until the next drain.
func TestStartDrainedHoldsUntilResumedAndResumeHolds(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.cfg.Accept.StartDrained = true
	b.start()
	a.start()
	own := waitView(t, b, "b", proto.NodeDraining, "since it started")
	if own.DrainedBy != drainedByConfig || !strings.Contains(own.Reason, "accept.start_drained") {
		t.Fatalf("b at its first start: %+v", own)
	}
	waitView(t, a, "b", proto.NodeDraining, "since it started")
	b.stop()
	b.start()
	waitView(t, b, "b", proto.NodeDraining, "since it started")

	c.waitOnlineOrDraining("a", "b")
	if res, err := setDrain(t, a, "b", false, false); err != nil || res.Draining {
		t.Fatalf("resume b from a: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")
	b.stop()
	b.start()
	waitView(t, b, "b", proto.NodeOnline, "")
	waitView(t, a, "b", proto.NodeOnline, "")

	if _, err := setDrain(t, a, "b", true, false); err != nil {
		t.Fatal(err)
	}
	b.stop()
	b.start()
	waitView(t, b, "b", proto.NodeDraining, "drained from a")
}

// waitOnlineOrDraining waits until origin has a live session to peer.
func (c *cluster) waitOnlineOrDraining(origin, peer string) {
	c.t.Helper()
	n := c.nodes[origin]
	waitFor(c.t, 10*time.Second, peer+" connected at "+origin, func() bool {
		ns := viewOf(n, peer)
		return ns.Link.Connected && (ns.Status == proto.NodeOnline || ns.Status == proto.NodeDraining)
	})
}

// TestResumeOfItselfSaysWhoStillHoldsIt: a drained b while b was down,
// so the drain is held on a only. b, back, resumes itself: the call fails
// and names a. After a lifts it, b's resume succeeds; a peer that cannot
// say (it does not answer mesh.nodes) is named as unknown.
func TestResumeOfItselfSaysWhoStillHoldsIt(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	startAll(c, "a", "b")
	b.stop()
	waitFor(t, 10*time.Second, "b offline at a", func() bool { return viewOf(a, "b").Status == proto.NodeOffline })
	if _, err := setDrain(t, a, "b", true, false); err == nil {
		t.Fatal("drain of an unreachable b succeeded")
	}
	b.start()
	c.waitOnlineOrDraining("a", "b") // a shows b draining: its own hold
	waitFor(t, 10*time.Second, "b knows a's hold", func() bool {
		h, _ := b.daemon().heldBy("b")
		return len(h) == 1
	})
	_, err := setDrain(t, b, "b", false, false)
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "b takes jobs again, but a still holds it with a drain of its own (drained from a only)") {
		t.Fatalf("b resumes itself while a holds it: %v", err)
	}
	if _, err := setDrain(t, a, "b", false, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "b sees a's hold gone", func() bool {
		h, _ := b.daemon().heldBy("b")
		return len(h) == 0
	})
	if res, err := setDrain(t, b, "b", false, false); err != nil || len(res.HeldBy) != 0 || len(res.Unknown) != 0 {
		t.Fatalf("b resumes itself: %+v %v", res, err)
	}

	// a cannot say (an older kran: no mesh.nodes).
	a.stop()
	a.methodsOff = map[string]bool{proto.PeerMeshNodes: true}
	a.start()
	waitLinked(c, "a", "b")
	time.Sleep(5 * b.timing.MeshEvery)
	res, err := setDrain(t, b, "b", false, false)
	if err != nil || len(res.Unknown) != 1 || res.Unknown[0] != "a" {
		t.Fatalf("b resumes itself, a cannot say: %+v %v", res, err)
	}
}

// TestPauseFromLimitsWhoMayPause: b takes a drain or resume only from a
// (accept.pause_from). c's drain and resume are refused, nothing is held
// on c; a's work; b's own user always may.
func TestPauseFromLimitsWhoMayPause(t *testing.T) {
	cl := newCluster(t, "a", "b", "c")
	a, b, c := cl.nodes["a"], cl.nodes["b"], cl.nodes["c"]
	b.cfg.Accept.PauseFrom = []string{"a"}
	startAll(cl, "a", "b", "c")
	_, err := setDrain(t, c, "b", true, false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "b takes a drain or resume only from a (its accept.pause_from); c may not") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("c drains b: %v", err)
	}
	if c.daemon().peers.isDrained("b") || viewOf(b, "b").Status != proto.NodeOnline {
		t.Fatal("c's refused drain changed something")
	}
	if res, err := setDrain(t, a, "b", true, false); err != nil || !res.Mesh {
		t.Fatalf("a drains b: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeDraining, "drained from a")
	if _, err := setDrain(t, c, "b", false, false); err == nil {
		t.Fatal("c resumed b")
	}
	if res, err := setDrain(t, b, "b", false, false); err != nil || res.Draining {
		t.Fatalf("b resumes itself: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")
}

// TestMeshDrainNeverDrainsTheRelayItself: a mesh.drain that names the
// relay itself (no stock kran sends one) is refused, so it cannot get
// past the relay's pause_from (review R2).
func TestMeshDrainNeverDrainsTheRelayItself(t *testing.T) {
	cl := newCluster(t, "a", "b", "c")
	b, c := cl.nodes["b"], cl.nodes["c"]
	b.cfg.Accept.PauseFrom = []string{"a"}
	startAll(cl, "a", "b", "c")
	sess, err := c.daemon().peers.session("b")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	err = peerOneShot(ctx, sess, proto.PeerMeshDrain, "", meshDrainBody{On: true, Node: "b"}, nil)
	if peerCode(err) != codeDrainRefused || !strings.Contains(err.Error(), "is not passed on") {
		t.Fatalf("mesh.drain naming the relay: %v", err)
	}
	if on, _, _ := b.daemon().peers.selfDrain(); on {
		t.Fatal("b drained itself on a mesh.drain from c")
	}
}
