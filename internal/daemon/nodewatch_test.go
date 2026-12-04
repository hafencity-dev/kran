package daemon

import (
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// watchRig is a nodeWatch over a clock the test moves and a log it reads.
type watchRig struct {
	w     *nodeWatch
	mu    sync.Mutex
	now   time.Time
	lines []string
}

func newWatchRig() *watchRig {
	r := &watchRig{now: time.Date(2026, 12, 3, 23, 0, 0, 0, time.UTC)}
	r.w = newNodeWatch(func(f string, a ...any) {
		r.mu.Lock()
		r.lines = append(r.lines, fmt.Sprintf(f, a...))
		r.mu.Unlock()
	}, func() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.now })
	return r
}

func (r *watchRig) advance(d time.Duration) { r.mu.Lock(); r.now = r.now.Add(d); r.mu.Unlock() }
func (r *watchRig) log() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

func containerState(available bool, reason string) proto.NodeState {
	return proto.NodeState{
		Info: proto.NodeInfo{Name: "devmac", Runtimes: []proto.Runtime{
			{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", Available: true},
			{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", Available: available, Reason: reason},
		}},
		Status: proto.NodeOnline,
		Link:   proto.LinkInfo{Connected: true, Address: "100.64.0.7:47946"},
	}
}

// polls reads the same state n times, as the daemon does every few seconds.
func (r *watchRig) polls(ns proto.NodeState, n int) {
	for i := 0; i < n; i++ {
		r.advance(3 * time.Second)
		r.w.observe(ns, []string{"100.64.0.7:47946"})
	}
}

// A runtime flips available false/true/false: one line per flip, with the
// duration of the state it ended, and none while a state holds over many
// polls (also while only the wording of the reason changes).
func TestNodeWatchOneLinePerRuntimeFlip(t *testing.T) {
	r := newWatchRig()
	up := containerState(true, "")
	r.polls(up, 40)
	if got := r.log(); len(got) != 0 {
		t.Fatalf("a runtime that stays available logged: %q", got)
	}

	r.advance(3*time.Hour + 12*time.Minute)
	down := containerState(false, "Cannot connect to the Docker daemon at unix:///colima.sock. Is the docker daemon running?")
	r.polls(down, 1)
	got := r.log()
	if len(got) != 1 {
		t.Fatalf("after the first flip want 1 line, got %q", got)
	}
	want := "nodes: devmac: runtime container/linux available true -> false: Cannot connect to the Docker daemon at unix:///colima.sock. Is the docker daemon running? (was available for 3h14m0s)"
	if got[0] != want {
		t.Fatalf("first flip:\n got %q\nwant %q", got[0], want)
	}

	r.polls(down, 50)
	reworded := containerState(false, "docker info: timeout")
	r.polls(reworded, 50) // another reason, same state: no line
	if got := r.log(); len(got) != 1 {
		t.Fatalf("an unchanged state (or only its reason) logged more: %q", got)
	}

	r.advance(15*time.Minute + 30*time.Second)
	r.polls(up, 1)
	got = r.log()
	if len(got) != 2 {
		t.Fatalf("after the second flip want 2 lines, got %q", got)
	}
	// 50+50 polls of 3 s stood between, plus the 15m30s, plus the flip's own poll.
	if m := regexp.MustCompile(`^nodes: devmac: runtime container/linux available false -> true \(was unavailable for 2[0-9]m[0-9]+s: docker info: timeout\)$`).MatchString(got[1]); !m {
		t.Fatalf("recovery line: %q", got[1])
	}

	r.polls(up, 30)
	r.advance(time.Minute)
	r.polls(down, 1)
	got = r.log()
	if len(got) != 3 || !strings.Contains(got[2], "available true -> false") || !strings.Contains(got[2], "(was available for ") {
		t.Fatalf("third flip: %q", got)
	}
	r.polls(down, 100)
	if got := r.log(); len(got) != 3 {
		t.Fatalf("polls after the last flip logged: %q", got)
	}
}

// The duration the line gives is the previous state's, exactly.
func TestNodeWatchDurationIsThePreviousStates(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(false, "Docker is not running"), nil) // baseline: unavailable
	r.advance(16*time.Minute + 35*time.Second)
	r.w.observe(containerState(true, ""), nil)
	got := r.log()
	if len(got) != 2 {
		t.Fatalf("want the first-reading line and the recovery, got %q", got)
	}
	if got[0] != "nodes: devmac: runtime container/linux available false on first reading: Docker is not running" {
		t.Fatalf("first reading: %q", got[0])
	}
	if got[1] != "nodes: devmac: runtime container/linux available false -> true (was unavailable for 16m35s: Docker is not running)" {
		t.Fatalf("recovery: %q", got[1])
	}
}

// A node is read for the first time available: nothing to say. A node whose
// list of runtimes is empty (no status yet) is no change either.
func TestNodeWatchFirstReadingAvailableIsSilent(t *testing.T) {
	r := newWatchRig()
	noStatus := proto.NodeState{Info: proto.NodeInfo{Name: "devmac"}, Link: proto.LinkInfo{Connected: true, Address: "x:1"}}
	r.w.observe(noStatus, nil)
	r.w.observe(containerState(true, ""), nil)
	r.w.observe(noStatus, nil)
	r.w.observe(containerState(true, ""), nil)
	if got := r.log(); len(got) != 0 {
		t.Fatalf("logged: %q", got)
	}
}

// The link: one line per change with the address that failed or succeeded
// and the duration of the state before; a connection that has never been up
// names the configured addresses.
func TestNodeWatchLinkChanges(t *testing.T) {
	r := newWatchRig()
	off := func(reason string) proto.NodeState {
		ns := containerState(true, "")
		ns.Status, ns.Reason, ns.Link = proto.NodeOffline, reason, proto.LinkInfo{}
		return ns
	}
	addrs := []string{"mac.lan:47946", "100.64.0.7:47946"}
	r.w.observe(off("waiting for devmac"), addrs) // baseline, silent
	r.advance(2 * time.Second)
	r.w.observe(containerState(true, ""), addrs)
	r.polls(containerState(true, ""), 40)
	r.advance(2*time.Hour + 3*time.Minute)
	r.w.observe(off("connection lost: EOF"), addrs)
	for i := 0; i < 40; i++ {
		r.advance(time.Second)
		r.w.observe(off("devmac is unreachable"), addrs)
	}
	r.advance(2 * time.Minute)
	r.w.observe(containerState(true, ""), addrs)
	got := r.log()
	want := []string{
		"nodes: devmac: link not connected -> connected, address 100.64.0.7:47946 (was not connected for 2s: waiting for devmac)",
		"nodes: devmac: link connected -> not connected, address 100.64.0.7:47946: connection lost: EOF (was connected for 2h5m0s)",
		"nodes: devmac: link not connected -> connected, address 100.64.0.7:47946 (was not connected for 2m40s: devmac is unreachable)",
	}
	if len(got) != len(want) {
		t.Fatalf("want %d lines, got %d: %q", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d:\n got %q\nwant %q", i, got[i], want[i])
		}
	}

	// Never connected before: the failed addresses are the configured ones.
	r2 := newWatchRig()
	r2.w.observe(containerState(true, ""), addrs)
	r2.advance(time.Minute)
	r2.w.observe(off("devmac is unreachable"), addrs)
	if got := r2.log(); len(got) != 1 || !strings.Contains(got[0], "link connected -> not connected, address 100.64.0.7:47946") {
		// The address of the session that was up wins over the configured ones.
		t.Fatalf("link down line: %q", got)
	}
	r3 := newWatchRig()
	noAddr := containerState(true, "")
	noAddr.Link.Address = ""
	r3.w.observe(noAddr, addrs)
	r3.advance(time.Minute)
	r3.w.observe(off("devmac is unreachable"), addrs)
	if got := r3.log(); len(got) != 1 || !strings.Contains(got[0], "address mac.lan:47946, 100.64.0.7:47946: devmac is unreachable (was connected for 1m0s)") {
		t.Fatalf("link down line without a known address: %q", got)
	}
}

// The last change of each kind is on the node state (kran status --json).
func TestNodeWatchKeepsTheLastChangePerNode(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(true, ""), nil)
	var ns proto.NodeState = containerState(true, "")
	r.w.annotate(&ns)
	if ns.RuntimeChanged != nil || ns.LinkChanged != nil {
		t.Fatalf("no change yet: %+v %+v", ns.RuntimeChanged, ns.LinkChanged)
	}
	r.advance(time.Minute)
	r.w.observe(containerState(false, "VM stopped"), nil)
	flip := r.now
	r.advance(10 * time.Minute)
	r.polls(containerState(false, "VM stopped"), 20)
	r.w.annotate(&ns)
	if ns.RuntimeChanged == nil || !ns.RuntimeChanged.At.Equal(flip) ||
		ns.RuntimeChanged.Why != "runtime container/linux available true -> false: VM stopped (was available for 1m0s)" {
		t.Fatalf("runtime change: %+v", ns.RuntimeChanged)
	}
	if ns.LinkChanged != nil {
		t.Fatalf("the link did not change: %+v", ns.LinkChanged)
	}
	other := proto.NodeState{Info: proto.NodeInfo{Name: "gx10"}}
	r.w.annotate(&other)
	if other.RuntimeChanged != nil {
		t.Fatalf("another node: %+v", other.RuntimeChanged)
	}
}

// End to end: a linked node's container runtime goes unavailable and comes
// back while the daemons run; the observer logs one line per flip and, over
// a good many polls with nothing changing, no more; the node's own daemon
// logs the same flip; and the last change is in the state a status call shows.
func TestNodeWatchInADaemonMesh(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.logs, b.logs = &logCapture{}, &logCapture{}
	native := proto.Runtime{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 8, Available: true}
	ctr := proto.Runtime{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 8, Mem: 8 << 30, Available: true}
	set := func(avail bool, reason string) {
		rt := ctr
		rt.Available, rt.Reason = avail, reason
		b.exec.mu.Lock()
		b.exec.runtimes = []proto.Runtime{native, rt}
		b.exec.mu.Unlock()
	}
	set(true, "")
	b.start()
	da := a.start()
	c.waitOnline("a", "b")
	settle := func() { time.Sleep(60 * testTiming().MetricsEvery / 10) } // ~6 metrics intervals, many polls
	settle()
	if n := a.logs.count("runtime container/linux"); n != 0 {
		t.Fatalf("an available runtime logged at a: %s", a.logs.all())
	}

	set(false, "Cannot connect to the Docker daemon")
	waitFor(t, 10*time.Second, "a logs the flip", func() bool { return a.logs.count("available true -> false") == 1 })
	waitFor(t, 10*time.Second, "b logs its own flip", func() bool { return b.logs.count("available true -> false") == 1 })
	settle()
	if n := a.logs.count("runtime container/linux"); n != 1 {
		t.Fatalf("a: want exactly one runtime line after the flip and %d polls, got %d:\n%s", 6, n, a.logs.all())
	}
	if !strings.Contains(a.logs.all(), "nodes: b: runtime container/linux available true -> false: Cannot connect to the Docker daemon (was available for ") {
		t.Fatalf("a's line:\n%s", a.logs.all())
	}
	var bNode proto.NodeState
	for _, ns := range da.State().Nodes {
		if ns.Info.Name == "b" {
			bNode = ns
		}
	}
	if bNode.RuntimeChanged == nil || !strings.Contains(bNode.RuntimeChanged.Why, "available true -> false") || bNode.RuntimeChanged.At.IsZero() {
		t.Fatalf("status of b: %+v", bNode.RuntimeChanged)
	}

	set(true, "")
	waitFor(t, 10*time.Second, "a logs the recovery", func() bool { return a.logs.count("available false -> true") == 1 })
	set(false, "docker: timeout")
	waitFor(t, 10*time.Second, "a logs the second drop", func() bool { return a.logs.count("available true -> false") == 2 })
	settle()
	if n := a.logs.count("runtime container/linux"); n != 3 {
		t.Fatalf("a: want 3 runtime lines for 3 flips, got %d:\n%s", n, a.logs.all())
	}
	if n := b.logs.count("runtime container/linux"); n != 3 {
		t.Fatalf("b: want 3 runtime lines for 3 flips, got %d:\n%s", n, b.logs.all())
	}

	// The link: b stops, a logs the link going down once.
	b.stop()
	waitFor(t, 10*time.Second, "a logs the link down", func() bool { return a.logs.count("link connected -> not connected") >= 1 })
	settle()
	if n := a.logs.count("link connected -> not connected"); n != 1 {
		t.Fatalf("a: want one link-down line, got %d:\n%s", n, a.logs.all())
	}
}

// While Docker is down the container runtime's arch is the daemon's own, not
// Docker's: the drop is still one runtime going down and the recovery one
// coming back, not a "first reading" and silence.
func TestNodeWatchKeyIgnoresArch(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(true, ""), nil) // arm64, as Docker reports
	r.advance(time.Minute)
	down := containerState(false, "Docker is not running")
	down.Info.Runtimes[1].Arch = "amd64" // the fallback while Docker is down
	r.w.observe(down, nil)
	r.advance(time.Minute)
	r.w.observe(containerState(true, ""), nil)
	got := r.log()
	if len(got) != 2 ||
		got[0] != "nodes: devmac: runtime container/linux available true -> false: Docker is not running (was available for 1m0s)" ||
		got[1] != "nodes: devmac: runtime container/linux available false -> true (was unavailable for 1m0s: Docker is not running)" {
		t.Fatalf("lines: %q", got)
	}
}

// A runtime the node stops listing (a Linux node leaves a container runtime
// it never used out while Docker is down) is logged as gone, once, and its
// return once; nothing is said while it stays away.
func TestNodeWatchRuntimeLeavesAndReturns(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(true, ""), nil)
	r.advance(5 * time.Minute)
	gone := containerState(true, "")
	gone.Info.Runtimes = gone.Info.Runtimes[:1] // native only
	r.polls(gone, 40)
	got := r.log()
	if len(got) != 1 || got[0] != "nodes: devmac: runtime container/linux no longer reported (was available for 5m3s)" {
		t.Fatalf("leaving: %q", got)
	}
	r.advance(10 * time.Minute)
	r.polls(containerState(true, ""), 1)
	got = r.log()
	if len(got) != 2 || !regexp.MustCompile(`^nodes: devmac: runtime container/linux reported again, available true \(was not reported for 1[0-9]m[0-9]+s\)$`).MatchString(got[1]) {
		t.Fatalf("return: %q", got)
	}
	r.polls(containerState(true, ""), 40)
	if n := len(r.log()); n != 2 {
		t.Fatalf("polls after the return logged: %q", r.log())
	}
	// It returns unavailable: that is said with the reason.
	r.polls(gone, 1)
	r.polls(containerState(false, "VM stopped"), 1)
	got = r.log()
	if len(got) != 4 || !strings.Contains(got[3], "reported again, available false: VM stopped (was not reported for ") {
		t.Fatalf("return unavailable: %q", got)
	}
}

// A reason is cut to about 300 characters, in the line and in the status.
func TestNodeWatchCapsTheReason(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(true, ""), nil)
	long := strings.Repeat("ü docker says a lot\n", 100)
	r.w.observe(containerState(false, long), nil)
	got := r.log()
	if len(got) != 1 {
		t.Fatalf("lines: %q", got)
	}
	reason := strings.TrimSuffix(strings.TrimPrefix(got[0], "nodes: devmac: runtime container/linux available true -> false: "), " (was available for 0s)")
	if n := len([]rune(reason)); n != maxWhy || !strings.HasSuffix(reason, "…") || strings.Contains(reason, "\n") {
		t.Fatalf("reason has %d runes: %q", n, reason)
	}
	var ns proto.NodeState
	r.w.annotate(&ns)
	ns = containerState(true, "")
	r.w.annotate(&ns)
	if len([]rune(ns.RuntimeChanged.Why)) > maxWhy+150 {
		t.Fatalf("why is %d runes", len([]rune(ns.RuntimeChanged.Why)))
	}
}

// An unlinked node is forgotten: linked again, it starts from a first
// reading (and a last change of the old link is not shown).
func TestNodeWatchForgetsAnUnlinkedNode(t *testing.T) {
	r := newWatchRig()
	r.w.observe(containerState(true, ""), nil)
	r.advance(time.Minute)
	r.w.observe(containerState(false, "stopped"), nil)
	r.w.forget("devmac")
	if rc, lc := r.w.last("devmac"); rc != nil || lc != nil {
		t.Fatalf("still known: %+v %+v", rc, lc)
	}
	r.advance(time.Hour)
	r.w.observe(containerState(true, ""), nil) // baseline: no "false -> true" for 1h
	if got := r.log(); len(got) != 1 {
		t.Fatalf("lines: %q", got)
	}
}

// Unlinking a peer in a running daemon drops what the watch knows of it.
func TestNodeWatchForgetsAPeerUnlinkedInADaemon(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.start()
	d := a.start()
	c.waitOnline("a", "b")
	waitFor(t, 5*time.Second, "b is watched", func() bool { return d.watch.knows("b") })
	a.peers.set(nil)
	waitFor(t, 10*time.Second, "b is forgotten", func() bool { return !d.watch.knows("b") })
}

func (w *nodeWatch) knows(node string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.nodes[node]
	return ok
}

// Pushes of one peer run concurrently. A snapshot taken before the link went
// down that reaches the watch after the one taken once it was down must not
// log "not connected -> connected (0s)" and the drop a second time: the
// watch reads the snapshots in the order they were taken.
func TestNodeWatchPushesAreReadInSnapshotOrder(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	a.logs = &logCapture{}
	d := a.start()
	var mu sync.Mutex
	connected, calls := true, 0
	entered, release := make(chan struct{}), make(chan struct{})
	p := &peer{m: d.peers, cfg: PeerConfig{Name: "x", Addresses: []string{"x.lan:1"}}}
	p.snap = func() proto.NodeState {
		mu.Lock()
		calls++
		n := calls
		ns := containerState(true, "")
		ns.Info.Name = "x"
		if !connected {
			ns.Status, ns.Reason, ns.Link = proto.NodeOffline, "connection lost", proto.LinkInfo{}
		}
		mu.Unlock()
		if n == 2 { // the older snapshot stalls after it was taken
			close(entered)
			<-release
		}
		return ns
	}
	p.push(false) // baseline: connected
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); p.push(false) }() // snapshot: connected, stalled
	<-entered
	mu.Lock()
	connected = false
	mu.Unlock()
	wg.Add(1)
	go func() { defer wg.Done(); p.push(false) }() // snapshot: not connected
	time.Sleep(200 * time.Millisecond)             // without the ordering this one has been read by now
	close(release)
	wg.Wait()
	if n := a.logs.count("nodes: x: link"); n != 1 || a.logs.count("nodes: x: link connected -> not connected, address 100.64.0.7:47946") != 1 {
		t.Fatalf("want exactly one line, the drop; log:\n%s", a.logs.all())
	}
}
