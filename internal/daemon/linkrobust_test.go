package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/store"
	"github.com/hafencity-dev/kran/internal/transport"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// hintSession records the load hints the daemon gives a session.
type hintSession struct {
	transport.Session
	stressed atomic.Bool
}

func (h *hintSession) SetPeerStressed(on bool) {
	h.stressed.Store(on)
	if lh, ok := h.Session.(transport.LoadHinter); ok {
		lh.SetPeerStressed(on)
	}
}

type hintDialer struct {
	inner PeerDialer
	mu    sync.Mutex
	last  *hintSession
}

func (d *hintDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	h := &hintSession{Session: s}
	d.mu.Lock()
	d.last = h
	d.mu.Unlock()
	return h, nil
}

func (d *hintDialer) session() *hintSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last
}

// A peer that reports heavy load (or this node being overloaded itself)
// makes the link tolerate longer silences; the hint goes away with the load.
func TestLoadHintReachesPeerSessions(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	hd := &hintDialer{inner: memDialer{c.net, "a"}}
	a.dialer = hd
	b.start()
	a.start()
	c.waitOnline("a", "b")
	waitFor(t, 2*time.Second, "outbound session", func() bool { return hd.session() != nil })
	if hd.session().stressed.Load() {
		t.Fatal("calm peer marked stressed")
	}

	b.prober.mu.Lock()
	// Heavy on either scale: Linux PSI (share of time stalled on memory) and
	// the macOS memorystatus level the test daemon reports on a Mac.
	b.prober.m.MemPressure = 95
	b.prober.mu.Unlock()
	waitFor(t, 3*time.Second, "stress hint for a loaded peer", func() bool { return hd.session().stressed.Load() })

	b.prober.mu.Lock()
	b.prober.m.MemPressure = 0
	b.prober.mu.Unlock()
	waitFor(t, 3*time.Second, "hint cleared", func() bool { return !hd.session().stressed.Load() })

	a.prober.mu.Lock()
	a.prober.m.Load1 = 64 // 16 CPUs: this node itself is overloaded
	a.prober.mu.Unlock()
	waitFor(t, 3*time.Second, "stress hint for an overloaded self", func() bool { return hd.session().stressed.Load() })
}

// failingDialer fails while down is set and counts attempts.
type failingDialer struct {
	inner    PeerDialer
	down     atomic.Bool
	attempts atomic.Int64
}

func (d *failingDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	d.attempts.Add(1)
	if d.down.Load() {
		return nil, transport.ErrUnreachable
	}
	return d.inner.Dial(ctx, p)
}

// An unreachable peer is retried with exponential backoff, and the log says
// so on state changes only, plus a periodic "still unreachable" summary,
// never one line per attempt.
func TestReconnectBacksOffAndLogsStateChanges(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.timing.BackoffMin = 20 * time.Millisecond
	a.timing.BackoffMax = 400 * time.Millisecond
	a.timing.UnreachableLog = 700 * time.Millisecond
	fd := &failingDialer{inner: memDialer{c.net, "a"}}
	fd.down.Store(true)
	a.dialer = fd
	a.logs = &logCapture{}
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}}) // b does not dial a
	b.start()
	a.start()
	time.Sleep(2 * time.Second)
	n := fd.attempts.Load()
	// Without backoff 2 s at a 20 ms floor would be ~100 attempts.
	if n < 3 || n > 20 {
		t.Fatalf("%d dial attempts in 2 s", n)
	}
	if got := a.logs.count("b is unreachable"); got != 1 {
		t.Fatalf("logged the same failure %d times:\n%s", got, a.logs.all())
	}
	if got := a.logs.count("still unreachable after"); got < 1 || got > 3 {
		t.Fatalf("%d summaries:\n%s", got, a.logs.all())
	}
	fd.down.Store(false)
	waitFor(t, 3*time.Second, "reconnected", func() bool { return a.daemon().peers.get("b").active() != nil })
	waitFor(t, time.Second, "recovery logged", func() bool { return a.logs.count("failed attempts") == 1 })
}

// When the peer dials in, or the network changes, the next outbound
// attempt starts at once with a fresh backoff instead of waiting it out.
func TestReconnectRetriesAtOnceOnInboundOrNetworkChange(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.timing.BackoffMin = 8 * time.Second // a natural retry comes after 4–8 s
	a.timing.BackoffMax = 30 * time.Second
	fd := &failingDialer{inner: memDialer{c.net, "a"}}
	fd.down.Store(true)
	a.dialer = fd
	var sig atomic.Value
	sig.Store("net-1")
	a.netSig = func() string { return sig.Load().(string) }
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	b.start()
	a.start()
	waitFor(t, 2*time.Second, "first attempt", func() bool { return fd.attempts.Load() >= 1 })
	time.Sleep(200 * time.Millisecond)
	before := fd.attempts.Load()

	// The network changes: retry now, not in 4–8 s.
	start := time.Now()
	sig.Store("net-2")
	waitFor(t, time.Second, "retry after a network change", func() bool { return fd.attempts.Load() > before })
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("retried %s after the network changed", d)
	}
	if time.Sleep(100 * time.Millisecond); fd.attempts.Load() > before+1 {
		t.Fatalf("network change caused %d attempts", fd.attempts.Load()-before)
	}

	// b dials in: a retries its own direction at once too.
	before = fd.attempts.Load()
	fd.down.Store(false)
	start = time.Now()
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "both"}})
	waitFor(t, 1500*time.Millisecond, "outbound retried after b connected", func() bool {
		return fd.attempts.Load() > before && a.daemon().peers.get("b").outbound() != nil
	})
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("outbound came back %s after b connected", d)
	}
}

// Connections that close before sending anything (the bridge probing
// whether the daemon is up) are not worth a log line.
func TestPeerSocketProbeIsQuiet(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	a.logs = &logCapture{}
	a.start()
	for i := 0; i < 3; i++ {
		conn, err := net.Dial("unix", a.dirs.peerSocket())
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
	}
	// A broken first line is still worth a line.
	conn, err := net.Dial("unix", a.dirs.peerSocket())
	if err != nil {
		t.Fatal(err)
	}
	conn.Write([]byte("kran-peer BAD NAME\n"))
	conn.Close()
	waitFor(t, 2*time.Second, "bad peer line logged", func() bool { return a.logs.count("invalid peer name") == 1 })
	if n := a.logs.count("EOF"); n != 0 {
		t.Fatalf("probe connections logged:\n%s", a.logs.all())
	}
}

// halfOpen hides the far end going away, as a reboot that takes the network
// down before the daemon does: the session ends only when a closes it.
type halfOpen struct {
	transport.Session
	once sync.Once
	done chan struct{}
}

func (h *halfOpen) Close() error {
	h.once.Do(func() { close(h.done) })
	return h.Session.Close()
}
func (h *halfOpen) Done() <-chan struct{} { return h.done }
func (h *halfOpen) Err() error {
	select {
	case <-h.done:
		return transport.ErrKeepalive
	default:
		return nil
	}
}

type halfOpenDialer struct {
	inner PeerDialer
	mu    sync.Mutex
	all   []*halfOpen
}

func (d *halfOpenDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	h := &halfOpen{Session: s, done: make(chan struct{})}
	d.mu.Lock()
	d.all = append(d.all, h)
	d.mu.Unlock()
	return h, nil
}

func (d *halfOpenDialer) first() *halfOpen {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.all) == 0 {
		return nil
	}
	return d.all[0]
}

// A peer that comes back after a reboot says so in its hello (a later
// start time): the session to its previous run is closed at once instead of
// looking alive until the keepalive gives up.
func TestRestartedPeerReplacesItsHalfOpenSession(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	hd := &halfOpenDialer{inner: memDialer{c.net, "a"}}
	a.dialer = hd
	a.logs = &logCapture{}
	run := time.Now().Add(-time.Hour).UTC()
	b.prober.info.StartedAt = run
	b.start()
	a.start()
	c.waitOnline("a", "b")
	waitFor(t, 2*time.Second, "outbound session", func() bool { return hd.first() != nil })
	old := hd.first()

	b.stop()
	b.prober.mu.Lock()
	b.prober.info.StartedAt = run.Add(time.Hour)
	b.prober.mu.Unlock()
	b.start()
	waitFor(t, 3*time.Second, "old session closed", func() bool {
		select {
		case <-old.Done():
			return true
		default:
			return false
		}
	})
	if a.logs.count("b restarted") == 0 {
		t.Fatalf("restart not logged:\n%s", a.logs.all())
	}
	waitFor(t, 3*time.Second, "new outbound session", func() bool {
		out := a.daemon().peers.get("b").outbound()
		return out != nil && out != transport.Session(old)
	})
}

// The job stream may be silent for ~30 s (Wi-Fi over Tailscale) before the
// link counts as dead, and that stays under the session's own limit.
func TestLinkSilenceLimitToleratesAWiFiGap(t *testing.T) {
	d := DefaultTiming()
	if d.StreamSilence < 30*time.Second || d.StreamSilence >= transport.DefaultKeepalive.DeadAfter {
		t.Fatalf("StreamSilence %s: want at least 30 s and under the session's %s", d.StreamSilence, transport.DefaultKeepalive.DeadAfter)
	}
	if d.Heartbeat*5 > d.StreamSilence || transport.DefaultKeepalive.Interval > 10*time.Second {
		t.Fatalf("heartbeats too rare to keep a NAT mapping alive: %s / %s", d.Heartbeat, transport.DefaultKeepalive.Interval)
	}
}

// A link that drops and heals mid-job loses neither output nor the verdict,
// the caller reads one "link to b dropped for N s, reattached" notice (info,
// never a warning), and the node's drop count shows in its link state.
func TestLinkDropReattachesWithOneNoticeAndNoLoss(t *testing.T) {
	c, a, _ := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	script, want := counterScript(60, "0.05")
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	res, err := runCLI(ctx, a.sock(), shSpec(ws, script), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && reachedLine(r, p, "3") {
				once.Do(func() {
					c.net.SetDown("a", true)
					time.AfterFunc(900*time.Millisecond, func() { c.net.SetDown("a", false) })
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.out() != want || res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("out %q exit %+v", res.out(), res.exit)
	}
	var lines []proto.Notice
	for _, n := range res.notices {
		if strings.Contains(n.Message, "link to b dropped for") {
			lines = append(lines, n)
		}
		if strings.Contains(n.Message, "lost connection") {
			t.Fatalf("the old error line is back: %+v", n)
		}
	}
	if len(lines) == 1 && strings.Contains(lines[0].Message, "dropped for 0 s") {
		t.Fatalf("the gap must count from the last contact: %q", lines[0].Message)
	}
	if len(lines) != 1 || lines[0].Kind != "info" || !strings.HasSuffix(lines[0].Message, " s, reattached") {
		t.Fatalf("notices %+v: want one info line", res.notices)
	}
	if got := a.daemon().peers.get("b").nodeState().Link.DropsToday; got < 1 {
		t.Fatalf("DropsToday %d, want at least 1", got)
	}
}

func TestLinkDropLineWording(t *testing.T) {
	if got := linkDropLine("pc", 18400*time.Millisecond); got != "link to pc dropped for 18 s, reattached" {
		t.Fatal(got)
	}
}

type addrSess struct {
	transport.Session
	addr string
}

func (s addrSess) RemoteAddr() string { return s.addr }

type promoteDialer struct {
	inner     PeerDialer
	lanUp     *atomic.Bool
	dialCount atomic.Int64
}

func (d *promoteDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	d.dialCount.Add(1)
	if d.lanUp.Load() {
		return addrSess{Session: s, addr: "10.77.0.2:22"}, nil
	}
	return addrSess{Session: s, addr: "100.90.84.115:22"}, nil
}

// When connected over a Tier-1 overlay/Tailscale address while a direct Tier-0
// LAN address is configured, connectLoop periodically probes the direct address
// and promotes immediately once reachable and idle, without recording a drop.
func TestFastLinkPromotionSwitchesFromTailscaleToDirectLANWhenIdle(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	var lanUp atomic.Bool
	a.timing.FastLinkProbe = 40 * time.Millisecond
	a.fastLinkProbe = func(_ context.Context, addr string) bool {
		return addr == "10.77.0.2:22" && lanUp.Load()
	}
	pd := &promoteDialer{inner: memDialer{c.net, "a"}, lanUp: &lanUp}
	a.dialer = pd
	a.peers.set([]PeerConfig{{
		Name: "b", ID: "b-id",
		Addresses: []string{"10.77.0.2:22", "100.90.84.115:22"},
		Direction: "outbound",
	}})
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	b.start()
	a.start()

	waitFor(t, 3*time.Second, "initial Tailscale link", func() bool {
		s := a.daemon().peers.get("b").active()
		return s != nil && s.RemoteAddr() == "100.90.84.115:22"
	})

	// Hold an active job entry targeting b: promotion must wait until idle.
	fakeEntry := &jobEntry{id: "0jholdpromote", job: proto.Job{Node: "b", State: proto.JobRunning}}
	a.daemon().jobs.add(fakeEntry)
	lanUp.Store(true)
	time.Sleep(150 * time.Millisecond)
	if s := a.daemon().peers.get("b").active(); s == nil || s.RemoteAddr() != "100.90.84.115:22" {
		t.Fatalf("promoted while job active on b: addr=%v", s)
	}

	// Release active job: promotion must switch cleanly to 10.77.0.2:22 with 0 drops.
	a.daemon().jobs.mu.Lock()
	delete(a.daemon().jobs.active, fakeEntry.id)
	a.daemon().jobs.mu.Unlock()
	waitFor(t, 3*time.Second, "promoted to direct LAN 10.77.0.2:22", func() bool {
		s := a.daemon().peers.get("b").active()
		return s != nil && s.RemoteAddr() == "10.77.0.2:22"
	})
	if drops := a.daemon().peers.get("b").nodeState().Link.DropsToday; drops != 0 {
		t.Fatalf("intentional fast-link promotion counted %d drops, want 0", drops)
	}
}

type brokenHelloSess struct {
	transport.Session
	addr string
}

func (s brokenHelloSess) RemoteAddr() string { return s.addr }
func (s brokenHelloSess) Open(ctx context.Context) (net.Conn, error) {
	return nil, errors.New("bridge hello stream failed")
}

type stagedPromoteDialer struct {
	inner    PeerDialer
	lanMode  atomic.Int32 // 0=tailscale, 1=dial fails (SSH/bridge), 2=hello fails, 3=direct succeeds
	lanTries atomic.Int64
	tsDials  atomic.Int64
}

func (d *stagedPromoteDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	wantLAN := len(p.Addresses) == 1 && p.Addresses[0] == "10.77.0.2:22"
	if wantLAN {
		d.lanTries.Add(1)
		switch d.lanMode.Load() {
		case 1:
			return nil, errors.New("ssh handshake failed on stale private IP")
		case 2:
			s, err := d.inner.Dial(ctx, p)
			if err != nil {
				return nil, err
			}
			return brokenHelloSess{Session: s, addr: "10.77.0.2:22"}, nil
		case 3:
			s, err := d.inner.Dial(ctx, p)
			if err != nil {
				return nil, err
			}
			return addrSess{Session: s, addr: "10.77.0.2:22"}, nil
		}
	}
	d.tsDials.Add(1)
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	return addrSess{Session: s, addr: "100.90.84.115:22"}, nil
}

// Review BLOCK 2: fast-link promotion must validate TCP + SSH + bridge + hello
// on the direct candidate BEFORE touching the healthy overlay session.
func TestFastLinkPromotionPreservesHealthyLinkOnDialOrHelloFailure(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.timing.FastLinkProbe = 30 * time.Millisecond
	a.fastLinkProbe = func(_ context.Context, addr string) bool {
		return addr == "10.77.0.2:22"
	}
	sd := &stagedPromoteDialer{inner: memDialer{c.net, "a"}}
	sd.lanMode.Store(1) // TCP probe succeeds, SSH/bridge dial fails
	a.dialer = sd
	a.peers.set([]PeerConfig{{
		Name: "b", ID: "b-id",
		Addresses: []string{"10.77.0.2:22", "100.90.84.115:22"},
		Direction: "outbound",
	}})
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	b.start()
	a.start()

	waitFor(t, 3*time.Second, "initial Tailscale session", func() bool {
		s := a.daemon().peers.get("b").active()
		return s != nil && s.RemoteAddr() == "100.90.84.115:22"
	})
	origSess := a.daemon().peers.get("b").active()

	// Phase 1: SSH/bridge fails on direct IP -> healthy Tailscale session stays untouched.
	waitFor(t, 2*time.Second, "direct dial tried in mode 1", func() bool { return sd.lanTries.Load() >= 2 })
	if cur := a.daemon().peers.get("b").active(); cur != origSess {
		t.Fatalf("healthy overlay session replaced when direct dial failed")
	}
	if sd.tsDials.Load() != 1 {
		t.Fatalf("overlay redialed %d times during failed direct dial, want 1", sd.tsDials.Load())
	}

	// Phase 2: Dial succeeds, hello fails -> healthy Tailscale session STILL untouched.
	triesBefore := sd.lanTries.Load()
	sd.lanMode.Store(2)
	waitFor(t, 2*time.Second, "direct hello tried in mode 2", func() bool { return sd.lanTries.Load() >= triesBefore+2 })
	if cur := a.daemon().peers.get("b").active(); cur != origSess {
		t.Fatalf("healthy overlay session replaced when direct hello failed")
	}

	// Phase 3: Direct dial + hello succeed -> live swap to 10.77.0.2:22 with 0 drops.
	sd.lanMode.Store(3)
	waitFor(t, 3*time.Second, "promoted to validated direct LAN", func() bool {
		s := a.daemon().peers.get("b").active()
		return s != nil && s.RemoteAddr() == "10.77.0.2:22"
	})
	if drops := a.daemon().peers.get("b").nodeState().Link.DropsToday; drops != 0 {
		t.Fatalf("DropsToday = %d after validated promotion, want 0", drops)
	}
}

type slowPutStore struct {
	store.Store
	delay time.Duration
	once  sync.Once
}

func (s *slowPutStore) PutJob(ctx context.Context, j *proto.Job) error {
	s.once.Do(func() {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
		}
	})
	return s.Store.PutJob(ctx, j)
}

// Review BLOCK 3: when job submission persistence blocks longer than the CLI's
// initial silence timeout (client.RecvTimeout), pre-submit heartbeats keep the
// run session alive so the CLI receives the job ID instead of timing out.
func TestSubmitSendsHeartbeatsWhilePersistenceSlow(t *testing.T) {
	origRecv := client.RecvTimeout
	client.RecvTimeout = 200 * time.Millisecond
	t.Cleanup(func() { client.RecvTimeout = origRecv })

	c := newCluster(t, "a")
	a := c.nodes["a"]
	a.timing.Heartbeat = 40 * time.Millisecond
	a.customStore = &slowPutStore{Store: a.store, delay: 450 * time.Millisecond}
	a.start()

	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	var heartbeats int
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ok"), cliOpts{
		hook: func(_ client.RunSession, ft proto.FrameType, _ []byte, r *cliResult) error {
			if ft == proto.FrameHeartbeat && r.jobID == "" {
				heartbeats++
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("runCLI timed out or failed during slow submit persistence: %v", err)
	}
	if heartbeats == 0 {
		t.Fatal("expected at least one pre-submit heartbeat before job ID arrived")
	}
	if res.exit == nil || res.exit.Code != 0 || strings.TrimSpace(res.out()) != "ok" {
		t.Fatalf("unexpected result: exit=%+v out=%q", res.exit, res.out())
	}
}

// dropHelloReplyConn lets the peer receive hello and write its full JSON reply
// line (so the receiver runs attachInbound), then drops the reply before the
// dialer reads it.
type dropHelloReplyConn struct {
	net.Conn
	onDropped func()
	once      sync.Once
}

func (c *dropHelloReplyConn) Read(p []byte) (int, error) {
	c.once.Do(func() {
		// Drain the receiver's response line first so we know pc.respond
		// succeeded and attachInbound executed on the receiver.
		br := bufio.NewReader(c.Conn)
		_, _ = br.ReadBytes('\n')
		if c.onDropped != nil {
			c.onDropped()
		}
	})
	return 0, io.EOF
}

type dropHelloReplySess struct {
	transport.Session
	addr      string
	onDropped func()
}

func (s dropHelloReplySess) RemoteAddr() string { return s.addr }
func (s dropHelloReplySess) Open(ctx context.Context) (net.Conn, error) {
	c, err := s.Session.Open(ctx)
	if err != nil {
		return nil, err
	}
	return &dropHelloReplyConn{Conn: c, onDropped: s.onDropped}, nil
}

type dropReplyPromoteDialer struct {
	inner     PeerDialer
	dropReply atomic.Bool
	dropped   atomic.Int64
	tsDials   atomic.Int64
}

func (d *dropReplyPromoteDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	wantLAN := len(p.Addresses) == 1 && p.Addresses[0] == "10.77.0.2:22"
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	if wantLAN {
		if d.dropReply.Load() {
			return dropHelloReplySess{
				Session:   s,
				addr:      "10.77.0.2:22",
				onDropped: func() { d.dropped.Add(1) },
			}, nil
		}
		return addrSess{Session: s, addr: "10.77.0.2:22"}, nil
	}
	d.tsDials.Add(1)
	return addrSess{Session: s, addr: "100.90.84.115:22"}, nil
}

// Review Round-2 BLOCK 1: if a promotion candidate's hello response is lost
// AFTER the receiver has accepted hello and called attachInbound, neither side
// may close or disturb the existing healthy overlay session.
func TestFastLinkPromotionLostHelloResponsePreservesHealthyOverlay(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.prober.info.StartedAt = time.Now().Add(-time.Hour).UTC()
	b.prober.info.StartedAt = time.Now().Add(-time.Hour).UTC()
	a.place = preferRemote("b")
	a.timing.FastLinkProbe = 30 * time.Millisecond
	a.fastLinkProbe = func(_ context.Context, addr string) bool {
		return addr == "10.77.0.2:22"
	}
	dd := &dropReplyPromoteDialer{inner: memDialer{c.net, "a"}}
	dd.dropReply.Store(true)
	a.dialer = dd
	a.peers.set([]PeerConfig{{
		Name: "b", ID: "b-id",
		Addresses: []string{"10.77.0.2:22", "100.90.84.115:22"},
		Direction: "outbound",
	}})
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	b.start()
	a.start()

	waitFor(t, 3*time.Second, "initial overlay connected on both sides", func() bool {
		sa := a.daemon().peers.get("b").active()
		sb := b.daemon().peers.get("a").active()
		return sa != nil && sa.RemoteAddr() == "100.90.84.115:22" && sb != nil
	})
	origA := a.daemon().peers.get("b").active()
	origB := b.daemon().peers.get("a").active()

	// Let at least 2 promotion attempts reach b's handleHello + attachInbound
	// and then lose the hello response on the wire.
	waitFor(t, 3*time.Second, "hello responses dropped after receiver attachInbound", func() bool {
		return dd.dropped.Load() >= 2
	})
	time.Sleep(150 * time.Millisecond)

	if origA.Err() != nil || a.daemon().peers.get("b").active() != origA {
		t.Fatalf("healthy overlay destroyed on dialer after lost hello reply: err=%v active=%v", origA.Err(), a.daemon().peers.get("b").active())
	}
	if origB.Err() != nil || b.daemon().peers.get("a").active() != origB {
		t.Fatalf("healthy overlay destroyed on receiver after lost hello reply: err=%v active=%v", origB.Err(), b.daemon().peers.get("a").active())
	}
	if dd.tsDials.Load() != 1 {
		t.Fatalf("overlay redialed %d times, want 1", dd.tsDials.Load())
	}
	if drops := a.daemon().peers.get("b").nodeState().Link.DropsToday; drops != 0 {
		t.Fatalf("DropsToday = %d, want 0", drops)
	}

	// Verify real remote work still runs seamlessly over the intact overlay.
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo still-alive"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || strings.TrimSpace(res.out()) != "still-alive" {
		t.Fatalf("remote job failed on intact overlay: err=%v exit=%+v out=%q", err, res.exit, res.out())
	}

	// Once hello responses get through, promotion completes cleanly on both sides.
	dd.dropReply.Store(false)
	waitFor(t, 3*time.Second, "promoted to direct LAN 10.77.0.2:22", func() bool {
		sa := a.daemon().peers.get("b").active()
		sb := b.daemon().peers.get("a").active()
		return sa != nil && sa.RemoteAddr() == "10.77.0.2:22" && sb != nil && sb != origB
	})
	waitFor(t, 3*time.Second, "old overlay session retired cleanly", func() bool {
		return origA.Err() != nil
	})
	if drops := a.daemon().peers.get("b").nodeState().Link.DropsToday; drops != 0 {
		t.Fatalf("DropsToday = %d after clean promotion, want 0", drops)
	}
}

type blockingPromoteDialer struct {
	inner       PeerDialer
	dialEntered chan struct{}
	unblockDial chan struct{}
	blockOnce   sync.Once
}

func (d *blockingPromoteDialer) Dial(ctx context.Context, p PeerConfig) (transport.Session, error) {
	wantLAN := len(p.Addresses) == 1 && p.Addresses[0] == "10.77.0.2:22"
	if wantLAN {
		d.blockOnce.Do(func() {
			close(d.dialEntered)
			select {
			case <-d.unblockDial:
			case <-ctx.Done():
			}
		})
		s, err := d.inner.Dial(ctx, p)
		if err != nil {
			return nil, err
		}
		return addrSess{Session: s, addr: "10.77.0.2:22"}, nil
	}
	s, err := d.inner.Dial(ctx, p)
	if err != nil {
		return nil, err
	}
	return addrSess{Session: s, addr: "100.90.84.115:22"}, nil
}

type blockingScanner struct {
	workspace.Scanner
	entered chan struct{}
	unblock chan struct{}
	once    sync.Once
}

func (s *blockingScanner) Scan(ctx context.Context, ws proto.Workspace, inc, exc []string) (*proto.Manifest, error) {
	s.once.Do(func() {
		close(s.entered)
		select {
		case <-s.unblock:
		case <-ctx.Done():
		}
	})
	return s.Scanner.Scan(ctx, ws, inc, exc)
}

// Review Round-2 BLOCK 2: a job that acquires the existing session during a
// blocked promotion dial and is still scanning its workspace (before job.admit
// reaches the target) must NOT have its session retired under it; it completes
// cleanly without link-drop notices and the old session retires once it finishes.
func TestFastLinkPromotionDoesNotInterruptJobStartedDuringBlockedDial(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.prober.info.StartedAt = time.Now().Add(-time.Hour).UTC()
	b.prober.info.StartedAt = time.Now().Add(-time.Hour).UTC()
	a.place = preferRemote("b")
	var lanUp atomic.Bool
	a.timing.FastLinkProbe = 25 * time.Millisecond
	a.fastLinkProbe = func(_ context.Context, addr string) bool {
		return addr == "10.77.0.2:22" && lanUp.Load()
	}
	bd := &blockingPromoteDialer{
		inner:       memDialer{c.net, "a"},
		dialEntered: make(chan struct{}),
		unblockDial: make(chan struct{}),
	}
	a.dialer = bd
	bs := &blockingScanner{
		Scanner: a.scanner,
		entered: make(chan struct{}),
		unblock: make(chan struct{}),
	}
	a.realScan = bs
	a.peers.set([]PeerConfig{{
		Name: "b", ID: "b-id",
		Addresses: []string{"10.77.0.2:22", "100.90.84.115:22"},
		Direction: "outbound",
	}})
	b.peers.set([]PeerConfig{{Name: "a", ID: "a-id", Addresses: []string{"mem"}, Direction: "inbound"}})
	b.start()
	a.start()

	waitFor(t, 3*time.Second, "initial overlay link", func() bool {
		sa := a.daemon().peers.get("b").active()
		sb := b.daemon().peers.get("a").active()
		return sa != nil && sa.RemoteAddr() == "100.90.84.115:22" && sb != nil
	})
	origA := a.daemon().peers.get("b").active()
	origB := b.daemon().peers.get("a").active()

	// Trigger promotion and wait until connectLoop is past the idle check and
	// blocked inside direct Dial.
	lanUp.Store(true)
	select {
	case <-bd.dialEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("promotion dial did not start")
	}

	// Start a real remote job while promotion is blocked in Dial. It borrows
	// origA and blocks inside workspace Scan before job.admit reaches b.
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(15 * time.Second)
	defer cancel()
	type jobOut struct {
		res *cliResult
		err error
	}
	doneCh := make(chan jobOut, 1)
	go func() {
		res, err := runCLI(ctx, a.sock(), shSpec(ws, "sleep 0.2 && echo finished-on-old"), cliOpts{})
		doneCh <- jobOut{res: res, err: err}
	}()

	select {
	case <-bs.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("job did not enter workspace scan")
	}

	// Unblock promotion while the job is still scanning (zero reservations on b).
	close(bd.unblockDial)
	waitFor(t, 3*time.Second, "promotion swapped active session to direct LAN", func() bool {
		sa := a.daemon().peers.get("b").active()
		return sa != nil && sa.RemoteAddr() == "10.77.0.2:22"
	})

	// Wait past the retirement quiesce period while the job is still scanning:
	// origA and origB MUST stay open for the in-flight job!
	time.Sleep(250 * time.Millisecond)
	if origA.Err() != nil || origB.Err() != nil {
		close(bs.unblock)
		t.Fatalf("old session closed while in-flight job was still scanning: origA=%v origB=%v", origA.Err(), origB.Err())
	}

	// Let workspace scan finish and verify the job runs to exit 0 cleanly with
	// zero link-drop notices.
	close(bs.unblock)
	got := <-doneCh
	if got.err != nil || got.res.exit == nil || got.res.exit.Code != 0 || strings.TrimSpace(got.res.out()) != "finished-on-old" {
		t.Fatalf("in-flight job failed across promotion: err=%v exit=%+v out=%q", got.err, got.res.exit, got.res.out())
	}
	for _, n := range got.res.notices {
		if strings.Contains(n.Message, "dropped") || strings.Contains(n.Message, "reattached") {
			t.Fatalf("unexpected link-drop notice during promotion: %+v", n)
		}
	}

	// Once the job ends, origA must retire cleanly and the peer stays on 10.77.0.2:22.
	waitFor(t, 3*time.Second, "old session retired after job completion", func() bool {
		return origA.Err() != nil
	})
	if cur := a.daemon().peers.get("b").active(); cur == nil || cur.RemoteAddr() != "10.77.0.2:22" {
		t.Fatalf("expected active direct LAN session after retirement, got %v", cur)
	}
	if drops := a.daemon().peers.get("b").nodeState().Link.DropsToday; drops != 0 {
		t.Fatalf("DropsToday = %d, want 0", drops)
	}
}
