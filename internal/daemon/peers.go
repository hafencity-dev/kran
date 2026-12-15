package daemon

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/metrics"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/transport"
)

// peerManager keeps one connection per peer from peers.toml, learns each
// peer's status over metrics.subscribe, applies the circuit breaker and
// feeds the scheduler.
type peerManager struct {
	d *Daemon

	mu      sync.Mutex
	peers   map[string]*peer
	stamp   string
	drained map[string]bool // peers drained from this node (persisted)
	// This node's own drain (d.draining): who asked, when, and whether a
	// drain or resume ever set it (else accept.start_drained applies).
	selfBy  string
	selfAt  time.Time
	selfSet bool
	loadErr string
}

type peer struct {
	drops  evictCount // lost outbound sessions today (LinkInfo.DropsToday)
	m      *peerManager
	cfg    PeerConfig
	ctx    context.Context
	cancel context.CancelFunc
	kick   chan struct{}

	// pushMu orders push's snapshot and its reading by the node watch.
	pushMu sync.Mutex
	// subApplyMu serializes applying metrics/live updates from subscribe so a
	// superseded subscriber goroutine can never overwrite newer live job usage.
	subApplyMu sync.Mutex
	// snap: tests replace the snapshot (nil: nodeState).
	snap func() proto.NodeState

	mu            sync.Mutex
	out, in       transport.Session
	outRun, inRun time.Time           // the peer daemon's start time each session's hello gave
	prevIn        []transport.Session // replaced same-run inbound sessions kept open for fallback/draining
	pendingIn     []pendingInbound    // same-run inbound sessions waiting for first post-hello stream
	uses          map[transport.Session]int
	useDone       map[transport.Session]chan struct{}
	subscribed    transport.Session
	subGen        uint64 // monotonic generation of active subscribe goroutine
	subClose      func() // closes the active metrics.subscribe stream when superseded
	st            peerStatus
	hasStatus     bool
	lastSeen      time.Time
	lastErr       string
	incompatible  string
	bandwidth     float64
	failures      int
	degradedUntil time.Time
	lastFailure   string        // the last failed start counted against the node (recordFailure)
	changed       chan struct{} // closed when sessions change
	lastSig       string        // last published status signature
	clock         clockSample   // last offset measurement (zero: none)
	clockAt       time.Time
	clockBusy     bool
	resetBackoff  bool // the next kick retries with a fresh backoff
	// away: the peer's daemon said it stops on purpose and is back by
	// away.until (proto.PeerNodeRestarting); sess is the session it said
	// it on. It counts while no newer session exists and until the hold
	// is over.
	away awayNote
	// helloLease: the lease (seconds) the peer's hello published; 0 for a
	// kran that publishes none.
	helloLease float64
	// loopbackAsked: the closed-port reading the peer answered when asked
	// on demand (proto.PeerNodeLoopback); it stands until the peer's state
	// carries one as new.
	loopbackAsked *proto.LoopbackRefusal
}

type awayNote struct {
	until time.Time
	sess  transport.Session
}

type pendingInbound struct {
	s   transport.Session
	run time.Time
}

var errIncompatible = errors.New("incompatible kran version")

func newPeerManager(d *Daemon) *peerManager {
	return &peerManager{d: d, peers: map[string]*peer{}, drained: map[string]bool{}}
}

func (m *peerManager) run(ctx context.Context) {
	if m.d.deps.Peers == nil {
		<-ctx.Done()
		return
	}
	if m.d.deps.Peers.Stamp() != m.stamp {
		m.reload()
	}
	t := time.NewTicker(m.d.t.PeerPoll)
	defer t.Stop()
	seen := ""
	net := m.d.deps.NetSignature()
	for {
		select {
		case <-ctx.Done():
			m.stopAll()
			return
		case <-t.C:
		}
		// Apply a change once the file stood still for a poll: a writer
		// that truncates and then writes (an editor, a non-atomic tool)
		// must not unlink every peer for a moment.
		if st := m.d.deps.Peers.Stamp(); st != m.stamp {
			if st == seen {
				m.reload()
			}
			seen = st
		}
		// A changed network (Wi-Fi, VPN, a laptop waking up) is the moment
		// an unreachable peer may have become reachable: retry now.
		netChanged := false
		if sig := m.d.deps.NetSignature(); sig != net {
			net, netChanged = sig, true
		}
		self := metrics.Stressed(m.d.deps.Prober.Sample(), m.d.nodeInfo())
		for _, p := range m.list() {
			p.push(false)
			p.maybeMeasureClock()
			p.applyLoadHint(self)
			if netChanged && p.outbound() == nil {
				p.retryNow()
			}
		}
	}
}

func (m *peerManager) reload() {
	src := m.d.deps.Peers
	stamp := src.Stamp()
	cfgs, err := src.Load()
	m.mu.Lock()
	if err != nil {
		// Keep the current peers: a half-written or broken file must not
		// disconnect the mesh.
		if m.loadErr != err.Error() {
			m.d.logf("peers: %v", err)
		}
		m.loadErr = err.Error()
		m.stamp = stamp
		m.mu.Unlock()
		return
	}
	m.loadErr = ""
	m.stamp = stamp
	want := map[string]PeerConfig{}
	for _, c := range cfgs {
		if c.Name == m.d.self {
			continue
		}
		want[c.Name] = c
	}
	var stop []*peer
	var start []PeerConfig
	for name, p := range m.peers {
		c, ok := want[name]
		if !ok || !c.sameConnection(p.cfg) {
			stop = append(stop, p)
			delete(m.peers, name)
		}
	}
	for name, c := range want {
		if _, ok := m.peers[name]; !ok {
			start = append(start, c)
		}
	}
	var started []*peer
	for _, c := range start {
		p := m.newPeer(c)
		m.peers[c.Name] = p
		started = append(started, p)
	}
	m.mu.Unlock()

	changed := false
	for _, p := range stop {
		_, still := want[p.cfg.Name]
		// A changed entry keeps the connection the peer opened to us; only
		// an unlinked peer loses it.
		p.mu.Lock()
		run := p.inRun
		p.mu.Unlock()
		in := p.stop(!still)
		if !still {
			m.d.deps.Sched.RemoveNode(p.cfg.Name)
			m.d.history.remove(p.cfg.Name)
			m.d.watch.forget(p.cfg.Name)
			m.d.logf("peers: %s removed", p.cfg.Name)
		} else if in != nil {
			defer m.attachInbound(p.cfg.Name, in, run)
		}
		changed = true
	}
	for _, p := range started {
		m.d.logf("peers: connecting to %s (%s)", p.cfg.Name, strings.Join(p.cfg.Addresses, ", "))
		m.d.goLoop(func(context.Context) { p.connectLoop() })
		p.push(true)
		changed = true
	}
	if changed {
		m.d.publishState()
	}
}

func (m *peerManager) newPeer(c PeerConfig) *peer {
	ctx, cancel := context.WithCancel(m.d.lifetime())
	return &peer{m: m, cfg: c, ctx: ctx, cancel: cancel, kick: make(chan struct{}, 1), changed: make(chan struct{}),
		lastErr: "connecting"}
}

func (m *peerManager) stopAll() {
	m.mu.Lock()
	ps := make([]*peer, 0, len(m.peers))
	for _, p := range m.peers {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	for _, p := range ps {
		p.stop(true)
	}
}

func (m *peerManager) get(name string) *peer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers[name]
}

// linkedName maps a hello's node name or ID to the name the peer is linked
// under in peers.toml ("" when it is not linked).
func (m *peerManager) linkedName(name, id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.peers[name]; p != nil {
		return p.cfg.Name
	}
	for _, p := range m.peers {
		if id != "" && p.cfg.ID == id {
			return p.cfg.Name
		}
	}
	return ""
}

func (m *peerManager) list() []*peer {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*peer, 0, len(m.peers))
	for _, p := range m.peers {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].cfg.Name < out[j].cfg.Name })
	return out
}

func (m *peerManager) names() []string {
	var out []string
	for _, p := range m.list() {
		out = append(out, p.cfg.Name)
	}
	return out
}

// session returns a live session to name (our own if up, else theirs).
func (m *peerManager) session(name string) (transport.Session, error) {
	p := m.get(name)
	if p == nil {
		return nil, fmt.Errorf("%s is not a linked node", name)
	}
	if s := p.active(); s != nil {
		return s, nil
	}
	p.mu.Lock()
	reason := p.lastErr
	p.mu.Unlock()
	return nil, &transportError{fmt.Errorf("%s is not connected (%s)", name, reason)}
}

// borrowSession atomically acquires a live session to name and records a
// local user against it under p.mu so fast-link retirement will not close the
// session while this caller is still using it.
func (m *peerManager) borrowSession(name string) (transport.Session, func(), error) {
	p := m.get(name)
	if p == nil {
		return nil, nil, fmt.Errorf("%s is not a linked node", name)
	}
	p.mu.Lock()
	if s := p.activeLocked(); s != nil {
		rel := p.acquireLocked(s)
		p.mu.Unlock()
		return s, rel, nil
	}
	reason := p.lastErr
	p.mu.Unlock()
	return nil, nil, &transportError{fmt.Errorf("%s is not connected (%s)", name, reason)}
}

// retainSession adds an extra borrower reference on an already-borrowed
// session (e.g. for an asynchronous cancel goroutine spawned from a borrower).
func (m *peerManager) retainSession(name string, s transport.Session) func() {
	p := m.get(name)
	if p == nil || s == nil {
		return func() {}
	}
	p.mu.Lock()
	rel := p.acquireLocked(s)
	p.mu.Unlock()
	return rel
}

// waitSession waits for a live session to name, asking the connector to
// retry right away.
func (m *peerManager) waitSession(ctx context.Context, name string) (transport.Session, error) {
	s, rel, err := m.borrowWaitSession(ctx, name)
	if err != nil {
		return nil, err
	}
	rel()
	return s, nil
}

// borrowWaitSession waits for a live session to name and borrows it atomically
// under p.mu so retirement cannot close it before the caller finishes.
func (m *peerManager) borrowWaitSession(ctx context.Context, name string) (transport.Session, func(), error) {
	for {
		p := m.get(name)
		if p == nil {
			return nil, nil, fmt.Errorf("%s is not a linked node", name)
		}
		p.mu.Lock()
		s := p.activeLocked()
		if s != nil {
			rel := p.acquireLocked(s)
			p.mu.Unlock()
			return s, rel, nil
		}
		ch := p.changed
		p.mu.Unlock()
		select {
		case p.kick <- struct{}{}:
		default:
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (m *peerManager) setHelloLease(name string, secs float64) {
	if p := m.get(name); p != nil {
		p.mu.Lock()
		p.helloLease = secs
		p.mu.Unlock()
	}
}

// originLease is the lease the jobs we run for origin get: the one it
// publishes, and the legacy 15 s with no hand-over for an origin that
// publishes none (an older kran gives a job up after its own lease and never
// says it is coming back).
func (m *peerManager) originLease(name string) (ttl time.Duration, old bool) {
	p := m.get(name)
	if p == nil {
		return execenv.LegacyLeaseTTL, true
	}
	p.mu.Lock()
	secs := p.helloLease
	if secs == 0 {
		secs = p.st.Info.LeaseTTLSeconds
	}
	p.mu.Unlock()
	if secs <= 0 {
		return execenv.LegacyLeaseTTL, true
	}
	return time.Duration(secs * float64(time.Second)), false
}

// markAway records that name's daemon stops on purpose and is back by
// until (it said so on session s).
func (m *peerManager) markAway(name string, s transport.Session, until time.Time) {
	p := m.get(name)
	if p == nil {
		return
	}
	p.mu.Lock()
	p.away = awayNote{until: until, sess: s}
	p.notifyLocked()
	p.mu.Unlock()
	p.push(true)
}

// awayUntil is when name's daemon said it would be back by, if that is
// still to come; zero otherwise.
func (m *peerManager) awayUntil(name string) time.Time {
	p := m.get(name)
	if p == nil {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.away.until
}

// clearAway ends the hold a node announced: an attach to it succeeded, so
// it is back and its supervisors renewed the lease. A session alone does
// not: the node may be up and still not know the job yet.
func (m *peerManager) clearAway(name string) {
	if p := m.get(name); p != nil {
		p.mu.Lock()
		p.away = awayNote{}
		p.mu.Unlock()
	}
}

// attachInbound registers a session a peer opened to us (after its hello);
// run is the peer daemon's start time from that hello.
//
// When we already hold a live inbound session from the same peer daemon run
// (e.g. a fast-link promotion candidate), s stays pending until the peer sends
// a post-hello stream on s (confirmInbound), confirming it received our hello
// response. A lost or timed-out hello response therefore leaves the existing
// session untouched. Returns true if s was installed as p.in immediately.
func (m *peerManager) attachInbound(name string, s transport.Session, run time.Time) bool {
	p := m.get(name)
	if p == nil {
		return false
	}
	p.mu.Lock()
	oldIn := p.in
	restarted := !p.inRun.IsZero() && run.After(p.inRun)
	sameRun := oldIn != nil && oldIn != s && oldIn.Err() == nil && !restarted
	if sameRun {
		p.pendingIn = append(p.pendingIn, pendingInbound{s: s, run: run})
		p.mu.Unlock()
		p.watchInboundDone(s)
		return false
	}
	var toClose []transport.Session
	if oldIn != nil && oldIn != s {
		toClose = append(toClose, oldIn)
	}
	toClose = append(toClose, p.prevIn...)
	for _, pi := range p.pendingIn {
		toClose = append(toClose, pi.s)
	}
	p.prevIn = nil
	p.pendingIn = nil
	p.in, p.inRun = s, run
	p.notifyLocked()
	stale := p.staleLocked(p.out, p.outRun, run)
	outDown := p.out == nil || stale != nil
	p.mu.Unlock()
	for _, old := range toClose {
		if old != s {
			old.Close()
		}
	}
	if stale != nil {
		m.d.logf("peers: %s restarted; closing the connection to its previous run", name)
		stale.Close()
	}
	if outDown {
		// The peer reached us, so it is up: try our own direction now
		// instead of waiting out a long backoff.
		p.retryNow()
	}
	p.ensureSubscription()
	p.push(true)
	p.watchInboundDone(s)
	return true
}

// confirmInbound promotes a pending same-run inbound session to p.in on the
// peer's first post-hello stream. The replaced session is kept open in
// p.prevIn (so the dialer retires it only after draining active work, and we
// can fall back to it if s drops while oldIn is still alive).
func (m *peerManager) confirmInbound(name string, s transport.Session) {
	p := m.get(name)
	if p == nil {
		return
	}
	p.mu.Lock()
	idx := -1
	for i, cand := range p.pendingIn {
		if cand.s == s {
			idx = i
			break
		}
	}
	if idx < 0 || s.Err() != nil {
		p.mu.Unlock()
		return
	}
	cand := p.pendingIn[idx]
	p.pendingIn = append(p.pendingIn[:idx], p.pendingIn[idx+1:]...)
	if p.in != nil && p.in != s && p.in.Err() == nil {
		p.prevIn = append(p.prevIn, p.in)
	}
	p.in = s
	if !cand.run.IsZero() && p.inRun.IsZero() {
		p.inRun = cand.run
	}
	p.notifyLocked()
	p.mu.Unlock()
	p.ensureSubscription()
	p.push(true)
}

func (p *peer) watchInboundDone(s transport.Session) {
	go func() {
		<-s.Done()
		p.mu.Lock()
		changed := false
		restored := false
		if p.in == s {
			p.in = p.popLivePrevInLocked()
			restored = p.in != nil
			changed = true
			p.notifyLocked()
		} else {
			p.prevIn = removeSession(p.prevIn, s)
			p.pendingIn = removePendingInbound(p.pendingIn, s)
		}
		p.mu.Unlock()
		if restored && p.ctx.Err() == nil {
			p.ensureSubscription()
		}
		if changed && p.ctx.Err() == nil { // an unlinked peer must not reappear
			p.push(true)
		}
	}()
}

func (p *peer) popLivePrevInLocked() transport.Session {
	for len(p.prevIn) > 0 {
		last := p.prevIn[len(p.prevIn)-1]
		p.prevIn = p.prevIn[:len(p.prevIn)-1]
		if last != nil && last.Err() == nil {
			return last
		}
	}
	return nil
}

func removeSession(list []transport.Session, target transport.Session) []transport.Session {
	for i, s := range list {
		if s == target {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

func removePendingInbound(list []pendingInbound, target transport.Session) []pendingInbound {
	for i, pi := range list {
		if pi.s == target {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

func (m *peerManager) recordFailure(name string, err error) {
	p := m.get(name)
	if p == nil {
		return
	}
	p.mu.Lock()
	p.failures++
	p.lastFailure = err.Error()
	tripped := false
	if p.failures >= m.d.t.BreakerThreshold {
		p.failures = 0
		p.degradedUntil = m.d.now().Add(m.d.t.BreakerCooldown)
		tripped = true
	}
	p.mu.Unlock()
	if tripped {
		m.d.notable("warn", name, "", "%s failed %d jobs in a row before they started (last: %v); not using it for %s",
			name, m.d.t.BreakerThreshold, err, m.d.t.BreakerCooldown)
	}
	p.push(true)
}

func (m *peerManager) recordSuccess(name string) {
	if p := m.get(name); p != nil {
		p.mu.Lock()
		// A start that worked ends a degradation at once: it was the probe.
		p.failures, p.degradedUntil = 0, time.Time{}
		p.mu.Unlock()
	}
}

func (m *peerManager) recordBandwidth(name string, bps float64) {
	if p := m.get(name); p != nil && bps > 0 {
		p.mu.Lock()
		if p.bandwidth == 0 {
			p.bandwidth = bps
		} else {
			p.bandwidth = 0.7*p.bandwidth + 0.3*bps
		}
		p.mu.Unlock()
	}
}

// --- peer ---

// stop ends the peer's connector and its own session. It returns the
// inbound session when it is kept open (closeInbound false).
func (p *peer) stop(closeInbound bool) transport.Session {
	p.cancel()
	p.mu.Lock()
	out, in := p.out, p.in
	prevIn, pendingIn := p.prevIn, p.pendingIn
	prevSubClose := p.subClose
	p.out, p.in, p.prevIn, p.pendingIn = nil, nil, nil, nil
	p.subscribed, p.subClose = nil, nil
	p.subGen++
	p.notifyLocked()
	p.mu.Unlock()
	if prevSubClose != nil {
		prevSubClose()
	}
	if out != nil {
		out.Close()
	}
	for _, s := range prevIn {
		s.Close()
	}
	for _, pi := range pendingIn {
		pi.s.Close()
	}
	if in != nil && closeInbound {
		in.Close()
		in = nil
	}
	if in != nil && in.Err() != nil {
		in = nil
	}
	return in
}

func (p *peer) acquireLocked(s transport.Session) func() {
	if p.uses == nil {
		p.uses = map[transport.Session]int{}
	}
	p.uses[s]++
	var once sync.Once
	return func() {
		once.Do(func() { p.releaseSession(s) })
	}
}

func (p *peer) releaseSession(s transport.Session) {
	p.mu.Lock()
	if n := p.uses[s]; n <= 1 {
		delete(p.uses, s)
		if ch, ok := p.useDone[s]; ok {
			close(ch)
			delete(p.useDone, s)
		}
	} else {
		p.uses[s] = n - 1
	}
	p.mu.Unlock()
}

func (p *peer) borrowActive() (transport.Session, func()) {
	p.mu.Lock()
	s := p.activeLocked()
	if s == nil {
		p.mu.Unlock()
		return nil, func() {}
	}
	rel := p.acquireLocked(s)
	p.mu.Unlock()
	return s, rel
}

func (p *peer) sessionUses(s transport.Session) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.uses[s]
}

// staleLocked returns s when it belongs to an earlier run of the peer
// daemon than the run a newer session reported: after a reboot that cut the
// network first, the old session would otherwise look alive until its
// keepalive gives up (most of a minute).
func (p *peer) staleLocked(s transport.Session, sRun, run time.Time) transport.Session {
	if s == nil || sRun.IsZero() || !run.After(sRun) {
		return nil
	}
	return s
}

func (p *peer) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *peer) activeLocked() transport.Session {
	if p.out != nil && p.out.Err() == nil {
		return p.out
	}
	if p.in != nil && p.in.Err() == nil {
		return p.in
	}
	return nil
}

func (p *peer) active() transport.Session {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.activeLocked()
}

// outbound is our own session to the peer (nil when down).
func (p *peer) outbound() transport.Session {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.out != nil && p.out.Err() == nil {
		return p.out
	}
	return nil
}

// retryNow makes the connector try again at once with a fresh backoff.
func (p *peer) retryNow() {
	p.mu.Lock()
	p.resetBackoff = true
	p.mu.Unlock()
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *peer) takeReset() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.resetBackoff
	p.resetBackoff = false
	return r
}

// applyLoadHint tells the sessions to the peer whether slow answers are to
// be expected: the peer last reported heavy load, or this node is
// overloaded itself (then our own reads lag too). The link then tolerates
// a longer silence before it is declared dead.
func (p *peer) applyLoadHint(self bool) {
	p.mu.Lock()
	stressed := self || (p.hasStatus && metrics.Stressed(p.st.Metrics, p.st.Info))
	ss := [2]transport.Session{p.out, p.in}
	p.mu.Unlock()
	for _, s := range ss {
		if h, ok := s.(transport.LoadHinter); ok {
			h.SetPeerStressed(stressed)
		}
	}
}

// waitRetry waits before the next dial: the backoff, or less when kicked.
// A plain kick (a job waiting for this peer) still keeps BackoffMin between
// attempts; a reset (the peer dialed in, the network changed) also starts
// the backoff over. It returns the next attempt number and false when the
// peer was stopped.
func (p *peer) waitRetry(wait time.Duration, attempt int, lastTry time.Time) (int, bool) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.ctx.Done():
		return attempt, false
	case <-t.C:
		return attempt, true
	case <-p.kick:
	}
	if p.takeReset() {
		return 0, true
	}
	if rest := p.m.d.t.BackoffMin - time.Since(lastTry); rest > 0 {
		select {
		case <-p.ctx.Done():
			return attempt, false
		case <-time.After(rest):
		}
	}
	return attempt, true
}

func (p *peer) backoff(attempt int) time.Duration {
	t := p.m.d.t
	d := t.BackoffMin
	for i := 0; i < attempt && d < t.BackoffMax; i++ {
		d *= 2
	}
	if d > t.BackoffMax {
		d = t.BackoffMax
	}
	// Jitter in [d/2, d] keeps a mesh of daemons from reconnecting in lockstep.
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1))
}

func (p *peer) connectLoop() {
	d := p.m.d
	if !p.cfg.dials() || d.deps.Dialer == nil {
		p.mu.Lock()
		if d.deps.Dialer == nil && p.cfg.dials() {
			p.lastErr = "no kran key on this node (run kran setup)"
		} else {
			p.lastErr = "waiting for " + p.cfg.Name + " to connect"
		}
		p.mu.Unlock()
		<-p.ctx.Done()
		return
	}
	attempt := 0
	// failures counts attempts since the last success; the log says when
	// the state changes and then only sums up now and then.
	failures := 0
	var failingSince, lastLog time.Time
	for p.ctx.Err() == nil {
		lastTry := time.Now()
		dctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		sess, err := d.deps.Dialer.Dial(dctx, p.cfg)
		var hello proto.Hello
		if err == nil {
			hello, err = d.hello(dctx, sess)
			if err != nil {
				sess.Close()
			}
		}
		cancel()
		if err != nil {
			if p.ctx.Err() != nil {
				return
			}
			wait := p.backoff(attempt)
			attempt++
			failures++
			now := time.Now()
			if failures == 1 {
				failingSince = now
			}
			p.mu.Lock()
			msg := humanDialError(p.cfg.Name, err)
			switch {
			case p.lastErr != msg:
				d.logf("peers: %s: %s", p.cfg.Name, msg)
				lastLog = now
			case now.Sub(lastLog) >= d.t.UnreachableLog:
				d.logf("peers: %s: %s", p.cfg.Name, stillFailing(p.cfg.Name, msg, failures, failingSince))
				lastLog = now
			}
			p.lastErr = msg
			p.incompatible = ""
			if errors.Is(err, errIncompatible) {
				p.incompatible = msg
				wait = d.t.BackoffMax
			}
			p.mu.Unlock()
			p.push(true)
			var ok bool
			if attempt, ok = p.waitRetry(wait, attempt, lastTry); !ok {
				return
			}
			continue
		}
		attempt = 0
		connected := d.now()
		if hello.Node.Name != "" && hello.Node.Name != p.cfg.Name {
			d.logf("peers: %s calls itself %q; using the linked name", p.cfg.Name, hello.Node.Name)
		}
		untrack := d.trackSession(sess)
		p.mu.Lock()
		p.out, p.outRun = sess, hello.Node.StartedAt
		p.helloLease = hello.Node.LeaseTTLSeconds
		p.lastErr = ""
		p.incompatible = ""
		p.notifyLocked()
		var staleIn []transport.Session
		if stale := p.staleLocked(p.in, p.inRun, hello.Node.StartedAt); stale != nil {
			staleIn = append(staleIn, stale)
		}
		if !p.inRun.IsZero() && hello.Node.StartedAt.After(p.inRun) {
			staleIn = append(staleIn, p.prevIn...)
			for _, pi := range p.pendingIn {
				staleIn = append(staleIn, pi.s)
			}
			p.prevIn = nil
			p.pendingIn = nil
		}
		p.mu.Unlock()
		if len(staleIn) > 0 {
			d.logf("peers: %s restarted; closing the connection from its previous run", p.cfg.Name)
			for _, stale := range staleIn {
				stale.Close()
			}
		}
		after := ""
		if failures > 1 {
			after = fmt.Sprintf(" after %d failed attempts over %s", failures, time.Since(failingSince).Round(time.Second))
		}
		failures = 0
		d.notable("info", p.cfg.Name, "", "connected to %s via %s (rtt %s)%s", p.cfg.Name, sess.RemoteAddr(), sess.RTT().Round(time.Millisecond), after)
		go d.servePeerSession(sess, p.cfg.Name)
		p.ensureSubscription()
		p.applyLoadHint(metrics.Stressed(d.deps.Prober.Sample(), d.nodeInfo()))
		p.push(true)

		canPromote := hello.ConfirmPromotion
		for {
			newSess, newHello, promoted := p.waitSessionOrPromote(sess, canPromote)
			if !promoted {
				break
			}
			canPromote = newHello.ConfirmPromotion
			oldSess, oldUntrack := sess, untrack
			untrack = d.trackSession(newSess)
			sess = newSess
			p.mu.Lock()
			if p.ctx.Err() != nil {
				p.mu.Unlock()
				newSess.Close()
				untrack()
				sess, untrack = oldSess, oldUntrack
				break
			}
			if p.out == oldSess {
				p.out, p.outRun = newSess, newHello.Node.StartedAt
				p.helloLease = newHello.Node.LeaseTTLSeconds
				p.lastErr = ""
				p.incompatible = ""
				p.notifyLocked()
			}
			p.mu.Unlock()
			connected = d.now()
			d.notable("info", p.cfg.Name, "", "connected to %s via %s (rtt %s) (promoted from %s)", p.cfg.Name, newSess.RemoteAddr(), newSess.RTT().Round(time.Millisecond), oldSess.RemoteAddr())
			go d.servePeerSession(newSess, p.cfg.Name)
			p.ensureSubscription()
			p.applyLoadHint(metrics.Stressed(d.deps.Prober.Sample(), d.nodeInfo()))
			p.push(true)
			go p.retireSession(oldSess, oldUntrack)
		}
		untrack()
		p.mu.Lock()
		if p.out == sess {
			p.out = nil
			p.notifyLocked()
		}
		reason := "connection lost"
		if err := sess.Err(); err != nil && p.ctx.Err() == nil {
			reason = "connection lost: " + err.Error()
		}
		p.lastErr = reason
		p.mu.Unlock()
		if p.ctx.Err() != nil {
			return
		}
		p.drops.record(d.now())
		d.notable("warn", p.cfg.Name, "", "%s: %s", p.cfg.Name, reason)
		p.push(true)
		if d.now().Sub(connected) < 30*time.Second {
			attempt = 1 // a flapping link backs off; a long-lived one retries at once
		}
		var ok bool
		if attempt, ok = p.waitRetry(p.backoff(attempt), attempt, time.Now()); !ok {
			return
		}
	}
}

// probeTCPAddr checks whether addr accepts a TCP connection within 500 ms.
func probeTCPAddr(ctx context.Context, addr string) bool {
	pctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var nd net.Dialer
	c, err := nd.DialContext(pctx, "tcp", addr)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// betterTierAddresses returns configured addresses strictly better (lower
// locality tier, e.g. direct RFC1918 LAN) than current.
func betterTierAddresses(addrs []string, current string) []string {
	curTier := transport.AddressTier(current)
	if curTier == 0 {
		return nil
	}
	var out []string
	for _, a := range addrs {
		if transport.AddressTier(a) < curTier {
			out = append(out, a)
		}
	}
	return out
}

// peerIdleForPromote reports whether no active jobs are using peer name in
// either direction, so switching its session to a faster direct link disturbs
// zero running or syncing jobs.
func (d *Daemon) peerIdleForPromote(name string) bool {
	for _, e := range d.jobs.list() {
		snap := e.snapshot()
		if !snap.State.Terminal() && snap.Node == name {
			return false
		}
	}
	d.target.mu.Lock()
	defer d.target.mu.Unlock()
	for _, j := range d.target.jobs {
		if !j.ended && j.Origin == name {
			return false
		}
	}
	return true
}

// retireSession closes an already-replaced outbound peer session once every
// active local borrower, target job/reservation, and non-subscribe server RPC
// on s has finished. It atomically seals s against new server RPCs before
// closing and imposes no hard cutoff so long-running jobs or slow workspace
// scans that already acquired s complete undisturbed.
func (p *peer) retireSession(s transport.Session, untrack func()) {
	d := p.m.d
	defer func() {
		s.Close()
		<-s.Done()
		d.clearRetiringSession(s)
		if untrack != nil {
			untrack()
		}
	}()
	// Give the peer a brief window to receive our post-hello confirmation on
	// the replacement session and deliver any RPCs already in flight on s.
	quiesce := max(2*s.RTT(), 100*time.Millisecond)
	if quiesce > 2*time.Second {
		quiesce = 2 * time.Second
	}
	qt := time.NewTimer(quiesce)
	select {
	case <-qt.C:
	case <-s.Done():
		qt.Stop()
		return
	case <-p.ctx.Done():
		qt.Stop()
		return
	}

	tk := time.NewTicker(50 * time.Millisecond)
	defer tk.Stop()
	for {
		p.mu.Lock()
		uses := p.uses[s]
		var waitCh chan struct{}
		if uses > 0 {
			if p.useDone == nil {
				p.useDone = map[transport.Session]chan struct{}{}
			}
			waitCh = p.useDone[s]
			if waitCh == nil {
				waitCh = make(chan struct{})
				p.useDone[s] = waitCh
			}
		}
		p.mu.Unlock()
		if uses == 0 && d.trySealSessionForRetire(s) {
			return
		}
		if waitCh != nil {
			select {
			case <-waitCh:
			case <-s.Done():
				return
			case <-p.ctx.Done():
				return
			}
			continue
		}
		select {
		case <-s.Done():
			return
		case <-p.ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// waitSessionOrPromote waits for sess or p.ctx to end. When connected over a
// non-direct address (e.g. Tailscale/Wi-Fi) while a direct LAN address is also
// configured and the existing peer's hello advertised ConfirmPromotion, it
// periodically checks whether the direct address is reachable and, while idle,
// dials AND hello-validates the direct candidate before swapping. If TCP, SSH,
// bridge, or hello fails, sess stays completely untouched.
func (p *peer) waitSessionOrPromote(sess transport.Session, canPromote bool) (transport.Session, proto.Hello, bool) {
	d := p.m.d
	interval := d.t.FastLinkProbe
	if !canPromote || interval <= 0 || d.deps.FastLinkProbeFn == nil || d.deps.Dialer == nil {
		select {
		case <-sess.Done():
		case <-p.ctx.Done():
			sess.Close()
		}
		return nil, proto.Hello{}, false
	}
	p.mu.Lock()
	addrs := append([]string(nil), p.cfg.Addresses...)
	name := p.cfg.Name
	p.mu.Unlock()
	curAddr := sess.RemoteAddr()
	if len(betterTierAddresses(addrs, curAddr)) == 0 {
		select {
		case <-sess.Done():
		case <-p.ctx.Done():
			sess.Close()
		}
		return nil, proto.Hello{}, false
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-sess.Done():
			return nil, proto.Hello{}, false
		case <-p.ctx.Done():
			sess.Close()
			return nil, proto.Hello{}, false
		case <-tk.C:
			p.mu.Lock()
			cfg := p.cfg
			cfg.Addresses = append([]string(nil), p.cfg.Addresses...)
			p.mu.Unlock()
			better := betterTierAddresses(cfg.Addresses, curAddr)
			if len(better) == 0 || p.sessionUses(sess) > 0 || !d.peerIdleForPromote(name) {
				continue
			}
			for _, addr := range better {
				if !d.deps.FastLinkProbeFn(p.ctx, addr) {
					continue
				}
				if p.sessionUses(sess) > 0 || !d.peerIdleForPromote(name) {
					break
				}
				candCfg := cfg
				candCfg.Addresses = []string{addr}
				candCfg.PreferredAddress = addr
				dctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
				candSess, err := d.deps.Dialer.Dial(dctx, candCfg)
				var hello proto.Hello
				if err == nil {
					hello, err = d.hello(dctx, candSess)
					if err != nil {
						candSess.Close()
					}
				}
				cancel()
				if err != nil {
					// Direct candidate failed SSH/bridge/hello: keep healthy sess untouched!
					continue
				}
				return candSess, hello, true
			}
		}
	}
}

// stillFailing sums up a peer that keeps failing to connect.
func stillFailing(name, msg string, n int, since time.Time) string {
	state := "failing (" + firstLine(msg) + ")"
	if msg == name+" is unreachable" {
		state = "unreachable"
	}
	return fmt.Sprintf("still %s after %d attempts since %s; retrying with backoff", state, n, since.Format("15:04:05"))
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

func humanDialError(name string, err error) string {
	switch {
	case errors.Is(err, errIncompatible):
		return err.Error()
	case errors.Is(err, transport.ErrDaemonDown):
		return fmt.Sprintf("kran daemon on %s is not running", name)
	case errors.Is(err, transport.ErrHostKey):
		return fmt.Sprintf("%s presented a different host key than at link time; if it was reinstalled, run kran link %s again", name, name)
	case errors.Is(err, transport.ErrAuth):
		return fmt.Sprintf("%s refused kran's key; run kran link %s again", name, name)
	case errors.Is(err, transport.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("%s is unreachable", name)
	}
	return err.Error()
}

// ensureSubscription keeps one metrics subscription on the active session.
func (p *peer) ensureSubscription() {
	p.mu.Lock()
	s := p.activeLocked()
	if s == nil || p.subscribed == s {
		p.mu.Unlock()
		return
	}
	p.subGen++
	gen := p.subGen
	prevClose := p.subClose
	p.subClose = nil
	p.subscribed = s
	p.mu.Unlock()
	if prevClose != nil {
		prevClose()
	}
	go p.subscribe(s, gen)
}

func (p *peer) isActiveSub(s transport.Session, gen uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.subGen == gen && p.activeLocked() == s
}

func (p *peer) subscribe(s transport.Session, gen uint64) {
	d := p.m.d
	defer func() {
		p.mu.Lock()
		if p.subGen == gen {
			p.subscribed = nil
			p.subClose = nil
		}
		p.mu.Unlock()
		if p.ctx.Err() == nil {
			p.ensureSubscription()
		}
	}()
	for p.ctx.Err() == nil && s.Err() == nil {
		if !p.isActiveSub(s, gen) {
			return
		}
		ctx, cancel := context.WithTimeout(p.ctx, 15*time.Second)
		pc, err := peerCall(ctx, s, proto.PeerMetricsSubscribe, "", nil, nil)
		cancel()
		if err != nil {
			select {
			case <-p.ctx.Done():
				return
			case <-s.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		p.mu.Lock()
		if p.subGen != gen || p.activeLocked() != s {
			p.mu.Unlock()
			pc.Close()
			return
		}
		p.subClose = func() { pc.Close() }
		p.mu.Unlock()
		stop := context.AfterFunc(p.ctx, func() { pc.Close() })
		for {
			pc.SetReadDeadline(time.Now().Add(3*d.t.MetricsEvery + 5*time.Second))
			var st peerStatus
			if err := pc.readJSON(&st); err != nil {
				break
			}
			p.subApplyMu.Lock()
			p.mu.Lock()
			if p.subGen != gen || p.activeLocked() != s {
				p.mu.Unlock()
				p.subApplyMu.Unlock()
				break
			}
			p.st = st
			p.hasStatus = true
			p.lastSeen = d.now()
			p.mu.Unlock()
			p.push(false)
			d.history.add(p.cfg.Name, st.Metrics)
			d.applyRemoteLive(p.cfg.Name, st.Allocs)
			p.subApplyMu.Unlock()
		}
		stop()
		pc.Close()
		p.mu.Lock()
		if p.subGen == gen {
			p.subClose = nil
		}
		p.mu.Unlock()
	}
}

func (p *peer) snapshot() proto.NodeState {
	if p.snap != nil {
		return p.snap()
	}
	return p.nodeState()
}

// nodeState is this peer as the scheduler and the UI see it.
func (p *peer) nodeState() proto.NodeState {
	d := p.m.d
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.st
	ns := proto.NodeState{
		Info:     st.Info,
		Metrics:  st.Metrics,
		Reserve:  st.Reserve,
		Accepts:  st.Accepts,
		LastSeen: p.lastSeen,

		AcceptRule: st.AcceptRule,
	}
	held := p.m.isDrained(p.cfg.Name)
	ns.HeldHere = &held
	ns.Info.Name = p.cfg.Name
	if ns.Info.ID == "" {
		ns.Info.ID = p.cfg.ID
	}
	s := p.activeLocked()
	now := d.now()
	switch {
	case p.incompatible != "":
		ns.Status, ns.Reason = proto.NodeOffline, p.incompatible
	case !p.away.until.IsZero() && now.Before(p.away.until) && (s == nil || s == p.away.sess):
		ns.Status, ns.Reason = proto.NodeOffline, fmt.Sprintf("restarting: it said it is back by %s", p.away.until.UTC().Format("15:04:05Z"))
	case s == nil:
		ns.Status, ns.Reason = proto.NodeOffline, p.lastErr
	case !p.hasStatus:
		ns.Status, ns.Reason = proto.NodeOffline, "connecting"
	case st.Draining:
		ns.Status, ns.Reason = proto.NodeDraining, drainReason(p.cfg.Name, st.DrainedBy, st.DrainedAt)
		ns.DrainedBy, ns.DrainedAt = st.DrainedBy, st.DrainedAt
	case p.m.isDrained(p.cfg.Name):
		ns.Status, ns.Reason = proto.NodeDraining, "drained from "+d.self+" only: "+d.self+" sends it no new jobs (undo: kran resume "+p.cfg.Name+")"
	case now.Before(p.degradedUntil):
		ns.Status = proto.NodeDegraded
		// The cause, and the time in UTC with how long: a local clock
		// time without its zone was read as an hour by another machine.
		ns.Reason = fmt.Sprintf("%d jobs in a row failed before they started, for a cause of the machine's own (last: %s); trying again at %s (in %s)",
			d.t.BreakerThreshold, p.lastFailure, p.degradedUntil.UTC().Format("15:04:05Z"), p.degradedUntil.Sub(now).Round(time.Second))
	case st.Degraded != "":
		ns.Status, ns.Reason = proto.NodeDegraded, st.Degraded
	default:
		ns.Status = proto.NodeOnline
	}
	// The node's own totals; AllocatedJobs lets the scheduler skip what it
	// already counts itself (C's contract).
	ns.Capacity = st.Capacity
	ns.Allocated = st.Allocated
	ns.AllocatedJobs = append([]string{}, st.AllocatedJobs...)
	ns.Running = st.Running
	ns.Free = st.Free
	ns.FreeByRuntime = st.FreeByRuntime
	ns.MaxJobs = st.MaxJobs
	ns.HoldInUse = st.HoldInUse
	ns.Slots = st.Slots
	ns.InUse, ns.MeasuredBooking = st.InUse, st.MeasuredBooking
	ns.Lends, ns.Booked, ns.AskLimit, ns.MemByUse = st.Lends, st.Booked, st.AskLimit, st.MemByUse
	ns.CPULend = st.CPULend
	ns.IOGate = st.IOGate
	ns.BookedByAsk = st.BookedByAsk
	ns.EvictedToday, ns.RuntimeOOMToday, ns.OwnCapToday = st.EvictedToday, st.RuntimeOOMToday, st.OwnCapToday
	ns.HoldLoans, ns.KnowsHoldLoans = st.HoldLoans, st.KnowsHoldLoans
	ns.ReserveBy, ns.ReserveAt = st.ReserveBy, st.ReserveAt
	ns.LoopbackRefusal = st.LoopbackRefusal
	ns.RootlessEngine = st.RootlessEngine
	if len(st.Unread) > 0 {
		ns.Unread = append([]string(nil), st.Unread...)
	}
	if a := p.loopbackAsked; a != nil && (st.LoopbackRefusal == nil || st.LoopbackRefusal.At.Before(a.At)) {
		ns.LoopbackRefusal = a
	}
	for _, g := range st.Guests {
		if g.Origin != d.self {
			ns.Guests = append(ns.Guests, g)
		}
	}
	ns.Link = proto.LinkInfo{Direction: p.cfg.Direction, BandwidthBps: p.bandwidth, Connected: s != nil, DropsToday: p.drops.today(d.now())}
	if s != nil && p.clock.rtt > 0 {
		ns.Link.ClockOffsetMillis = float64(p.clock.offset.Microseconds()) / 1000
		ns.Link.ClockRTTMillis = float64(p.clock.rtt.Microseconds()) / 1000
	}
	if s != nil {
		ns.Link.Address = s.RemoteAddr()
		ns.Link.RTTMillis = float64(s.RTT().Microseconds()) / 1000
	}
	d.watch.annotate(&ns)
	return ns
}

// push sends the peer's state to the scheduler and, when something visible
// changed, to the UI. Metrics alone go out throttled.
func (p *peer) push(force bool) {
	d := p.m.d
	// One push at a time takes the snapshot and shows it to the watch: pushes
	// of a peer run concurrently (poll, session end, failure, status), and
	// an older snapshot that reached the watch second would log a state
	// that is already over, and the change back.
	p.pushMu.Lock()
	ns := p.snapshot()
	d.watch.observe(ns, p.cfg.Addresses)
	d.watch.annotate(&ns)
	p.pushMu.Unlock()
	d.deps.Sched.UpdateNode(ns)
	sig := fmt.Sprintf("%s|%s|%v|%v|%d", ns.Status, ns.Reason, ns.Link.Connected, ns.Accepts, ns.Running)
	p.mu.Lock()
	changed := sig != p.lastSig
	p.lastSig = sig
	p.mu.Unlock()
	if changed || force {
		d.bus.publish(proto.EventNode, ns)
	} else if !ns.Metrics.Time.IsZero() {
		d.bus.publishMetrics(ns.Info.Name, ns.Metrics)
	}
	if changed {
		d.deps.Sched.Kick()
	}
}

// hello performs the version handshake on a fresh session.
func (d *Daemon) hello(ctx context.Context, s transport.Session) (proto.Hello, error) {
	var theirs proto.Hello
	err := peerOneShot(ctx, s, proto.PeerHello, "", d.helloBody(), &theirs)
	if err != nil {
		if peerCode(err) == codeVersion {
			return theirs, fmt.Errorf("%w: %v", errIncompatible, err)
		}
		return theirs, fmt.Errorf("hello: %w", err)
	}
	if !compatibleProtocol(theirs.Protocol) {
		return theirs, fmt.Errorf("%w: %s runs kran %s (protocol %s), this node runs %s (protocol %s); run kran upgrade",
			errIncompatible, theirs.Node.Name, theirs.Node.Version, theirs.Protocol, d.nodeInfo().Version, protocolString())
	}
	return theirs, nil
}

func (d *Daemon) helloBody() proto.Hello {
	return proto.Hello{
		Node:             d.target.offeredInfo(),
		Protocol:         protocolString(),
		Peers:            d.peers.names(),
		ConfirmPromotion: !d.omitConfirmPromotion,
	}
}

// applyRemoteLive copies the live usage a target reports into our jobs.
func (d *Daemon) applyRemoteLive(node string, allocs []allocInfo) {
	for _, a := range allocs {
		if a.Origin != d.self || a.Live == nil {
			continue
		}
		// A restarted attempt has its own ID there (proto.AttemptJobID).
		e := d.jobs.byRemoteID(a.JobID)
		if e == nil {
			continue
		}
		live := *a.Live
		e.mu.Lock()
		same := e.job.Live != nil && *e.job.Live == live
		onNode := e.job.Node == node
		running := e.job.State == proto.JobRunning && onNode
		e.mu.Unlock()
		if !onNode { // only the job's own node reports its usage
			continue
		}
		d.deps.Sched.UpdateJobUsage(e.id, live)
		if running && !same {
			e.update(func(j *proto.Job) { j.Live = &live })
		}
	}
}
