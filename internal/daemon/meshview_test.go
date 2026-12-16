package daemon

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The whole mesh in one view, one hop (SPEC §6.10).

// linkOnly replaces the cluster's full mesh by the given links (both ways).
func linkOnly(c *cluster, pairs ...[2]string) {
	peers := map[string][]PeerConfig{}
	for _, p := range pairs {
		a, b := p[0], p[1]
		peers[a] = append(peers[a], PeerConfig{Name: b, ID: b + "-id", Addresses: []string{"mem"}, Direction: "both"})
		peers[b] = append(peers[b], PeerConfig{Name: a, ID: a + "-id", Addresses: []string{"mem"}, Direction: "both"})
	}
	for name, n := range c.nodes {
		n.peers.set(peers[name])
	}
}

func viewNames(n *testNode) map[string]proto.NodeState {
	out := map[string]proto.NodeState{}
	for _, ns := range n.daemon().State().Nodes {
		if _, dup := out[ns.Info.Name]; dup {
			ns.Reason = "DUPLICATE " + ns.Reason
		}
		out[ns.Info.Name] = ns
	}
	return out
}

func waitVia(t *testing.T, n *testNode, name, via string, want proto.NodeStatus, reason string) proto.NodeState {
	t.Helper()
	var ns proto.NodeState
	waitFor(t, 10*time.Second, n.name+" sees "+name+" through "+via+" "+string(want)+" "+reason, func() bool {
		ns = viewOf(n, name)
		return ns.Via == via && ns.Status == want && strings.Contains(ns.Reason, reason)
	})
	return ns
}

// TestMeshViewShowsMachinesSeenThroughAPeer: a links c only, c links b: a
// shows b, marked as seen through c, with c's figures.
func TestMeshViewShowsMachinesSeenThroughAPeer(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	startAll(c, "b", "c")
	a := c.nodes["a"]
	a.start()
	waitLinked(c, "a", "c")
	b := waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	if b.Info.CPUs == 0 || b.Link.Connected || b.Self {
		t.Fatalf("b through c: %+v", b)
	}
	if v := viewOf(a, "c"); v.Via != "" {
		t.Fatalf("c is linked directly, shown through %q", v.Via)
	}
}

// TestMeshViewNeverPlacesOnAMachineSeenThroughAPeer: the scheduler never
// learns of b; a job pinned to it is refused as for an unknown machine.
func TestMeshViewNeverPlacesOnAMachineSeenThroughAPeer(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	for _, n := range c.nodes {
		n.real = true
	}
	startAll(c, "b", "c")
	a := c.nodes["a"]
	a.start()
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	if _, ok := a.rsched.Snapshot().Free["b"]; ok {
		t.Fatal("a's scheduler knows b")
	}
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo should-not-run")
	spec.Req.Node = "b"
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err == nil || !strings.Contains(err.Error(), `no machine named "b"`) {
		t.Fatalf("pinned to b: %v %+v", err, res)
	}
	for i := 0; i < 3; i++ {
		res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ran"), cliOpts{})
		if err != nil || res.exit == nil || res.exit.Node == "b" {
			t.Fatalf("auto: %v %+v", err, res)
		}
	}
}

// TestMeshViewMarksAMachineNotSeenWhenItsPeerIsOffline: with c down, b is
// "not seen" and offline, never free.
func TestMeshViewMarksAMachineNotSeenWhenItsPeerIsOffline(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	startAll(c, "b", "c")
	a := c.nodes["a"]
	a.start()
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	c.nodes["c"].stop()
	b := waitVia(t, a, "b", "c", proto.NodeOffline, "not seen: only c links it")
	if b.Free != (proto.Resources{}) || b.FreeByRuntime != nil || b.Running != 0 {
		t.Fatalf("b shown with room while not seen: %+v", b)
	}
}

// Missing relay updates and a current report of an offline machine need
// different explanations in the dashboard. Exercise the wire format too.
func TestMeshViewDistinguishesStaleRelay(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	startAll(c, "a", "c")
	a := c.nodes["a"]
	check := func(b proto.NodeState, want bool) {
		t.Helper()
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"via_stale":true`) != want {
			t.Fatalf("want via_stale=%t for %s", want, b.Reason)
		}
	}
	check(waitVia(t, a, "b", "c", proto.NodeOffline, "seen through c"), false)
	c.nodes["c"].stop()
	check(waitVia(t, a, "b", "c", proto.NodeOffline, "not seen:"), true)
	c.nodes["c"].start()
	check(waitVia(t, a, "b", "c", proto.NodeOffline, "seen through c"), false)
}

// TestMeshViewHasNoLoops: in a ring a–b–c–a with d linked to b and c, a
// shows b and c once each, as direct links, and d once (through b, the
// first peer by name); c, seen through b, is never shown twice.
func TestMeshViewHasNoLoops(t *testing.T) {
	c := newCluster(t, "a", "b", "c", "d")
	linkOnly(c, [2]string{"a", "b"}, [2]string{"b", "c"}, [2]string{"c", "a"}, [2]string{"b", "d"}, [2]string{"c", "d"})
	startAll(c, "a", "b", "c")
	c.nodes["d"].start()
	a := c.nodes["a"]
	waitVia(t, a, "d", "b", proto.NodeOnline, "seen through b")
	// A few more rounds, then count.
	time.Sleep(5 * a.timing.MeshEvery)
	names := viewNames(a)
	if len(names) != 4 || len(a.daemon().State().Nodes) != 4 {
		t.Fatalf("a shows %d machines: %v", len(a.daemon().State().Nodes), names)
	}
	for _, n := range []string{"b", "c"} {
		if names[n].Via != "" {
			t.Fatalf("%s shown through %s", n, names[n].Via)
		}
	}
}

// TestMeshViewOlderPeerContributesNothing: a peer that does not know
// mesh.nodes adds no machine; a drain through a peer that does not know
// mesh.drain changes nothing and says so.
func TestMeshViewOlderPeerContributesNothing(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	c.nodes["c"].methodsOff = map[string]bool{proto.PeerMeshNodes: true}
	startAll(c, "b", "c")
	a := c.nodes["a"]
	a.start()
	waitLinked(c, "a", "c")
	time.Sleep(5 * a.timing.MeshEvery)
	if names := viewNames(a); len(names) != 2 {
		t.Fatalf("a shows %v", names)
	}

	// c knows mesh.nodes but not mesh.drain.
	cn := c.nodes["c"]
	cn.stop()
	cn.methodsOff = map[string]bool{proto.PeerMeshDrain: true}
	cn.start()
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	_, err := setDrain(t, a, "b", true, false)
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "cannot pass a drain on yet") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("drain through an older c: %v", err)
	}
	if own := viewOf(c.nodes["b"], "b"); own.Status != proto.NodeOnline {
		t.Fatalf("b changed: %+v", own)
	}
}

// TestDrainThroughThePeerThatLinksIt: a drains b, which only c links; b
// drains itself, records "a through c", and a shows it draining; the
// resume goes the same way. It never goes a second hop.
func TestDrainThroughThePeerThatLinksIt(t *testing.T) {
	c := newCluster(t, "a", "b", "c", "e")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"}, [2]string{"b", "e"})
	startAll(c, "b", "c")
	c.nodes["e"].start()
	a := c.nodes["a"]
	a.start()
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")

	res, err := setDrain(t, a, "b", true, false)
	if err != nil || !res.Mesh || res.DrainedBy != "a through c" {
		t.Fatalf("drain b through c: %+v %v", res, err)
	}
	own := waitView(t, c.nodes["b"], "b", proto.NodeDraining, "drained from a through c")
	if own.DrainedBy != "a through c" {
		t.Fatalf("b's own state: %+v", own)
	}
	waitVia(t, a, "b", "c", proto.NodeDraining, "drained from a through c")
	waitView(t, c.nodes["e"], "b", proto.NodeDraining, "drained from a through c")

	if res, err := setDrain(t, a, "b", false, false); err != nil || res.Draining {
		t.Fatalf("resume b through c: %+v %v", res, err)
	}
	waitView(t, c.nodes["b"], "b", proto.NodeOnline, "")
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")

	// e is two hops from a: not shown there, unknown, never reached.
	time.Sleep(5 * a.timing.MeshEvery)
	if v := viewOf(a, "e"); v.Info.Name != "" {
		t.Fatalf("a shows e, two hops away: %+v", v)
	}
	if _, err := setDrain(t, a, "e", true, false); err == nil || !strings.Contains(err.Error(), "no machine named e") {
		t.Fatalf("drain of a machine two hops away: %v", err)
	}
	// Asked by hand, c does not pass a drain on to e, which it sees only
	// through b.
	waitVia(t, c.nodes["c"], "e", "b", proto.NodeOnline, "seen through b")
	sess, err := a.daemon().peers.session("c")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	if err := peerOneShot(ctx, sess, proto.PeerMeshDrain, "", meshDrainBody{On: true, Node: "e"}, nil); peerCode(err) != codeDrainRefused {
		t.Fatalf("mesh.drain of a machine c sees through b: %v", err)
	}
	if own := viewOf(c.nodes["e"], "e"); own.Status != proto.NodeOnline {
		t.Fatalf("e changed: %+v", own)
	}
}

// TestMeshViewALiveRelayGoesFirst: c and d both link b, a links c and d.
// With c down (it sorts first), a still shows b live through d, and a
// pause of b goes through d; with both down, the sentence names both.
func TestMeshViewALiveRelayGoesFirst(t *testing.T) {
	c := newCluster(t, "a", "b", "c", "d")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"a", "d"}, [2]string{"c", "b"}, [2]string{"d", "b"})
	for _, n := range []string{"b", "c", "d", "a"} {
		c.nodes[n].start()
	}
	waitLinked(c, "b", "c")
	waitLinked(c, "b", "d")
	waitLinked(c, "a", "c")
	waitLinked(c, "a", "d")
	a := c.nodes["a"]
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	c.nodes["c"].stop()
	waitVia(t, a, "b", "d", proto.NodeOnline, "seen through d")
	res, err := setDrain(t, a, "b", true, false)
	if err != nil || !res.Mesh || res.DrainedBy != "a through d" {
		t.Fatalf("drain b with c down: %+v %v", res, err)
	}
	waitView(t, c.nodes["b"], "b", proto.NodeDraining, "drained from a through d")
	c.nodes["d"].stop()
	waitVia(t, a, "b", "c", proto.NodeOffline, "not seen: c and d link it, and none has answered since")
}

// TestDrainThroughARelayNeverTouchesItsOwnHold: c's user holds b with
// --here; a (linked with c only) drains and resumes b through c: b drains
// and resumes itself, c's own hold stays, and a's resume says so. With b
// down, a's drain through c holds nothing on c.
func TestDrainThroughARelayNeverTouchesItsOwnHold(t *testing.T) {
	cl := newCluster(t, "a", "b", "c")
	linkOnly(cl, [2]string{"a", "c"}, [2]string{"c", "b"})
	startAll(cl, "b", "c")
	a, b, c := cl.nodes["a"], cl.nodes["b"], cl.nodes["c"]
	a.start()
	waitLinked(cl, "a", "c")
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	if _, err := setDrain(t, c, "b", true, true); err != nil {
		t.Fatal(err)
	}
	if res, err := setDrain(t, a, "b", true, false); err != nil || !res.Mesh {
		t.Fatalf("drain b through c: %+v %v", res, err)
	}
	waitView(t, b, "b", proto.NodeDraining, "drained from a through c")
	_, err := setDrain(t, a, "b", false, false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "b takes jobs again, but c still holds it itself") {
		t.Fatalf("resume b through c while c holds it: %v", err)
	}
	waitView(t, b, "b", proto.NodeOnline, "")
	if !c.daemon().peers.isDrained("b") {
		t.Fatal("a's resume lifted c's own hold")
	}

	if _, err := setDrain(t, c, "b", false, true); err != nil {
		t.Fatal(err)
	}
	b.stop()
	waitFor(t, 10*time.Second, "b offline at c", func() bool { return viewOf(c, "b").Status == proto.NodeOffline })
	_, err = setDrain(t, a, "b", true, false)
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("drain of an unreachable b through c: %v", err)
	}
	if c.daemon().peers.isDrained("b") {
		t.Fatal("a's drain through c left a hold on c")
	}
}
