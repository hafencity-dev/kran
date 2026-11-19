package daemon

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Room a machine keeps free, set from any linked machine (SPEC §6.13).

// setReserve asks n's daemon through its API, as `kran reserve` does.
func setReserve(t *testing.T, n *testNode, name string, b reserveBody) (proto.ReserveResult, error) {
	t.Helper()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, n.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	return cl.SetReserve(ctx, name, proto.ReserveRequest{CPUs: b.CPUs, Mem: b.Mem, Clear: b.Clear})
}

func cpus(v float64) *float64 { return &v }
func mem(v int64) *int64      { return &v }

func waitReserve(t *testing.T, n *testNode, name string, want proto.Resources, by string) proto.NodeState {
	t.Helper()
	var ns proto.NodeState
	waitFor(t, 10*time.Second, n.name+" shows "+name+"'s reserve", func() bool {
		ns = viewOf(n, name)
		return ns.Reserve == want && ns.ReserveBy == by
	})
	return ns
}

// TestReserveSetFromAPeer: a sets b's reserve; b keeps it as its own, every
// machine sees it with who set it, b's capacity follows, it outlives b's
// restart, and --clear returns b to its configuration.
func TestReserveSetFromAPeer(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	startAll(c, "a", "b", "c")
	conf := proto.Resources{CPUs: 2, Mem: 8 << 30}
	waitReserve(t, a, "b", conf, "")

	res, err := setReserve(t, a, "b", reserveBody{CPUs: cpus(4), Mem: mem(12 << 30)})
	want := proto.Resources{CPUs: 4, Mem: 12 << 30}
	if err != nil || res.Reserve != want || res.By != "a" {
		t.Fatalf("a sets b's reserve: %+v %v", res, err)
	}
	own := waitReserve(t, b, "b", want, "a")
	if own.Capacity.CPUs != 16-4 || own.Capacity.Mem != 64<<30-12<<30 {
		t.Fatalf("b's capacity %+v does not follow its reserve", own.Capacity)
	}
	waitReserve(t, cc, "b", want, "a")

	// One part alone changes only that part.
	if res, err := setReserve(t, cc, "b", reserveBody{CPUs: cpus(6)}); err != nil || res.Reserve != (proto.Resources{CPUs: 6, Mem: 12 << 30}) || res.By != "c" {
		t.Fatalf("c sets b's CPUs: %+v %v", res, err)
	}
	before := waitReserve(t, b, "b", proto.Resources{CPUs: 6, Mem: 12 << 30}, "c")
	b.stop()
	b.start()
	after := waitReserve(t, b, "b", proto.Resources{CPUs: 6, Mem: 12 << 30}, "c")
	if !after.ReserveAt.Equal(before.ReserveAt) {
		t.Fatalf("after b's restart set at %v, before %v", after.ReserveAt, before.ReserveAt)
	}
	c.waitOnline("a", "b")
	if res, err := setReserve(t, a, "b", reserveBody{Clear: true}); err != nil || res.Reserve != conf || res.By != "" {
		t.Fatalf("clear: %+v %v", res, err)
	}
	waitReserve(t, b, "b", conf, "")
	waitReserve(t, a, "b", conf, "")
	b.stop()
	b.start()
	waitReserve(t, b, "b", conf, "")
}

// TestReserveOfItselfAndBadRequests: a machine sets its own reserve;
// nonsense is refused before anything changes.
func TestReserveOfItselfAndBadRequests(t *testing.T) {
	c := newCluster(t, "a", "b")
	a := c.nodes["a"]
	startAll(c, "a", "b")
	if res, err := setReserve(t, a, "a", reserveBody{Mem: mem(20 << 30)}); err != nil || res.Reserve != (proto.Resources{CPUs: 2, Mem: 20 << 30}) || res.By != "a" {
		t.Fatalf("a sets its own: %+v %v", res, err)
	}
	waitReserve(t, c.nodes["b"], "a", proto.Resources{CPUs: 2, Mem: 20 << 30}, "a")
	for _, b := range []reserveBody{{}, {Clear: true, CPUs: cpus(1)}, {CPUs: cpus(-1)}, {Mem: mem(-1)}} {
		if err := b.validate(); err == nil {
			t.Errorf("%+v accepted", b)
		}
	}
	if _, err := setReserve(t, a, "nobody", reserveBody{CPUs: cpus(1)}); err == nil || !strings.Contains(err.Error(), "no machine named nobody") {
		t.Fatalf("unknown machine: %v", err)
	}
	var ae *client.APIError
	if _, err := setReserve(t, a, "b", reserveBody{}); !errors.As(err, &ae) || ae.Status != 400 {
		t.Fatalf("an empty request: %v", err)
	}
}

// TestReserveFollowsPauseFrom: a machine that names who may pause it takes
// a reserve only from them; anyone else changes nothing.
func TestReserveFollowsPauseFrom(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	b.cfg.Accept.PauseFrom = []string{"a"}
	startAll(c, "a", "b", "c")
	_, err := setReserve(t, cc, "b", reserveBody{CPUs: cpus(8)})
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "only from a") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("c sets b's reserve: %v", err)
	}
	if r := viewOf(b, "b"); r.Reserve.CPUs != 2 || r.ReserveBy != "" {
		t.Fatalf("b changed: %+v", r.Reserve)
	}
	if _, err := setReserve(t, a, "b", reserveBody{CPUs: cpus(8)}); err != nil {
		t.Fatalf("a, which b names: %v", err)
	}
	waitReserve(t, b, "b", proto.Resources{CPUs: 8, Mem: 8 << 30}, "a")
}

// TestReserveOfAnOlderOrUnreachablePeerChangesNothing: a peer that does
// not know node.reserve, or cannot be asked, keeps its reserve, and the
// call says why (409).
func TestReserveOfAnOlderOrUnreachablePeerChangesNothing(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.methodsOff = map[string]bool{proto.PeerNodeReserve: true}
	startAll(c, "a", "b")
	_, err := setReserve(t, a, "b", reserveBody{CPUs: cpus(4)})
	msg, ok := conflict(err)
	if !ok || !strings.Contains(msg, "does not know this yet") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("older b: %v", err)
	}
	if r := viewOf(b, "b"); r.Reserve.CPUs != 2 {
		t.Fatalf("b changed: %+v", r.Reserve)
	}
	b.stop()
	waitFor(t, 10*time.Second, "b offline at a", func() bool { return viewOf(a, "b").Status == proto.NodeOffline })
	_, err = setReserve(t, a, "b", reserveBody{CPUs: cpus(4)})
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "could not be asked") || !strings.Contains(msg, "nothing changed") {
		t.Fatalf("unreachable b: %v", err)
	}
}

// TestReserveThroughARelay: a links c only, c links b: a sets b's reserve
// through c, recorded as "a through c"; a relay older than this passes
// nothing on, and a mesh.reserve naming the relay itself is refused.
func TestReserveThroughARelay(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
	startAll(c, "b", "c")
	a, b, cc := c.nodes["a"], c.nodes["b"], c.nodes["c"]
	a.start()
	waitLinked(c, "a", "c")
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	res, err := setReserve(t, a, "b", reserveBody{Mem: mem(16 << 30)})
	if err != nil || res.Reserve.Mem != 16<<30 || res.By != "a through c" {
		t.Fatalf("through c: %+v %v", res, err)
	}
	waitReserve(t, b, "b", proto.Resources{CPUs: 2, Mem: 16 << 30}, "a through c")

	sess, err := a.daemon().peers.session("c")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	err = peerOneShot(ctx, sess, proto.PeerMeshReserve, "", reserveBody{Node: "c", CPUs: cpus(9)}, nil)
	if peerCode(err) != codeDrainRefused || !strings.Contains(err.Error(), "is not passed on") {
		t.Fatalf("mesh.reserve naming the relay: %v", err)
	}
	if r := viewOf(cc, "c"); r.Reserve.CPUs != 2 {
		t.Fatalf("the relay changed its own reserve: %+v", r.Reserve)
	}

	cc.stop()
	cc.methodsOff = map[string]bool{proto.PeerMeshReserve: true}
	cc.start()
	waitLinked(c, "a", "c")
	waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
	_, err = setReserve(t, a, "b", reserveBody{Clear: true})
	if msg, ok := conflict(err); !ok || !strings.Contains(msg, "cannot pass a reserve on yet") {
		t.Fatalf("through an older relay: %v", err)
	}
	if r := viewOf(b, "b"); r.Reserve.Mem != 16<<30 {
		t.Fatalf("b changed through an older relay: %+v", r.Reserve)
	}
}

// Review B3: a reserve of all the machine's memory or CPUs, or more, is
// refused with its figures, from a peer and on the machine itself; nothing
// changes.
func TestReserveLargerThanTheMachineIsRefused(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	startAll(c, "a", "b")
	for _, tc := range []struct {
		on   *testNode
		body reserveBody
	}{
		{a, reserveBody{Mem: mem(64 << 30)}},  // the fake machine has 64 GiB
		{a, reserveBody{CPUs: cpus(16)}},      // and 16 CPUs
		{b, reserveBody{Mem: mem(100 << 30)}}, // on the machine itself
	} {
		_, err := setReserve(t, tc.on, "b", tc.body)
		msg, ok := conflict(err)
		if !ok || !strings.Contains(msg, "b has 16 CPUs and 64 GiB") || !strings.Contains(msg, "nothing changed") {
			t.Fatalf("%+v from %s: %v", tc.body, tc.on.name, err)
		}
	}
	if r := viewOf(b, "b"); r.Reserve != (proto.Resources{CPUs: 2, Mem: 8 << 30}) || r.ReserveBy != "" {
		t.Fatalf("b changed: %+v by %q", r.Reserve, r.ReserveBy)
	}
	// Just below the machine is taken.
	if _, err := setReserve(t, a, "b", reserveBody{CPUs: cpus(15), Mem: mem(63 << 30)}); err != nil {
		t.Fatalf("15 CPUs and 63 GiB: %v", err)
	}
}

// Review D7: a request relayed through c is judged by the machine it came
// from (a), not by the relay: pause_from names a → taken; names only c →
// refused.
func TestReserveThroughARelayIsJudgedByTheAsker(t *testing.T) {
	for _, tc := range []struct {
		from  []string
		taken bool
	}{{[]string{"a"}, true}, {[]string{"c"}, false}} {
		c := newCluster(t, "a", "b", "c")
		linkOnly(c, [2]string{"a", "c"}, [2]string{"c", "b"})
		c.nodes["b"].cfg.Accept.PauseFrom = tc.from
		startAll(c, "b", "c")
		a := c.nodes["a"]
		a.start()
		waitLinked(c, "a", "c")
		waitVia(t, a, "b", "c", proto.NodeOnline, "seen through c")
		_, err := setReserve(t, a, "b", reserveBody{CPUs: cpus(3)})
		if tc.taken && err != nil {
			t.Fatalf("pause_from %v: %v", tc.from, err)
		}
		if !tc.taken {
			if msg, ok := conflict(err); !ok || !strings.Contains(msg, "a may not") {
				t.Fatalf("pause_from %v: %v", tc.from, err)
			}
		}
	}
}

// recSlice is a kran.slice controller that records the reserves it is given.
type recSlice struct {
	mu       sync.Mutex
	reserves []int64
}

func (s *recSlice) Name() string    { return "kran-test.slice" }
func (s *recSlice) Available() bool { return true }
func (s *recSlice) Refresh()        {}
func (s *recSlice) SetReserve(r int64) {
	s.mu.Lock()
	s.reserves = append(s.reserves, r)
	s.mu.Unlock()
}

// Review D5: a reserve set from another machine reaches the machine's
// kran.slice at once, and --clear returns it to the configured one.
func TestReserveReachesTheSlice(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	sl := &recSlice{}
	b.slice = sl
	startAll(c, "a", "b")
	if _, err := setReserve(t, a, "b", reserveBody{Mem: mem(20 << 30)}); err != nil {
		t.Fatal(err)
	}
	if _, err := setReserve(t, a, "b", reserveBody{Clear: true}); err != nil {
		t.Fatal(err)
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if len(sl.reserves) != 2 || sl.reserves[0] != 20<<30 || sl.reserves[1] != 8<<30 {
		t.Fatalf("the slice got reserves %v, want [20 GiB, 8 GiB]", sl.reserves)
	}
}
