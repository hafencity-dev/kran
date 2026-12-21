package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/estimate"
	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/loopback"
	"github.com/hafencity-dev/kran/internal/metrics"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/store"
	"github.com/hafencity-dev/kran/internal/transport"
	"github.com/hafencity-dev/kran/internal/version"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// PeerDialer opens a session to a peer daemon.
type PeerDialer interface {
	Dial(ctx context.Context, p PeerConfig) (transport.Session, error)
}

// Dirs are the node's directories (SPEC §4).
type Dirs struct {
	Config  string
	State   string
	Runtime string
}

func (d Dirs) socket() string     { return filepath.Join(d.Runtime, "kran.sock") }
func (d Dirs) peerSocket() string { return filepath.Join(d.Runtime, "kran-peer.sock") }
func (d Dirs) tokenFile() string  { return filepath.Join(d.State, "ui.token") }
func (d Dirs) spoolDir() string   { return filepath.Join(d.State, "spool") }

// LinkSilenceLimit is how long a job stream may stay silent before the
// session is dropped as half-open. Both sides send a heartbeat every 2 s,
// so the limit only fires when the link itself is gone. It tolerates a
// ~30 s Wi-Fi gap (a node on Wi-Fi over Tailscale dropped its session four
// times a day at the earlier 10 s) and stays under the 45 s the session's own
// keepalive (transport.DefaultKeepalive) allows. The heartbeats, one every
// Heartbeat per job stream and a ping every 5 s per session, keep NAT and
// Tailscale mappings from idling out.
const LinkSilenceLimit = 40 * time.Second

// Timing holds every interval the daemon uses; tests shrink them.
type Timing struct {
	Heartbeat        time.Duration // origin↔target and daemon→CLI heartbeats (2 s)
	StreamSilence    time.Duration // a job stream silent this long is dead (LinkSilenceLimit, 40 s)
	LeaseTTL         time.Duration // target lease (execenv.LeaseTTL)
	LeaseGrace       time.Duration // extra time before giving up a reattach (5 s)
	HandoverTTL      time.Duration // lease of a job whose daemon stopped on purpose (execenv.HandoverTTL, 10 min)
	ReservationTTL   time.Duration // admit without job.start expires (30 s)
	BreakerThreshold int           // consecutive pre-start failures (3)
	BreakerCooldown  time.Duration // degraded period (60 s)
	PeerPoll         time.Duration // peers.toml mtime poll (2 s)
	BackoffMin       time.Duration // reconnect backoff (1 s)
	BackoffMax       time.Duration // (20 s)
	UnreachableLog   time.Duration // "still unreachable" summary while a peer keeps failing (10 min)
	MetricsEvery     time.Duration // self/peer status (2 s)
	SliceEvery       time.Duration // kran.slice refresh (20 s)
	CLIReattachWait  time.Duration // restored job that has not started waits for its CLI (20 s)
	CLIReconnectWait time.Duration // restored job already running on its target waits for its CLI (110 s, the CLI's whole redial window)
	CLIDropGrace     time.Duration // a live CLI that dropped its session may reattach (12 s)
	StdinWindow      int64         // input in flight to a remote job, kran run to target (8 MiB)
	StdinQueue       int64         // input a target holds for a job before refusing more (64 MiB)
	ClockEvery       time.Duration // peer clock offset measurement (5 min)
	SlotWait         time.Duration // waiting for a free slot on a target (60 s)
	PrestartTimeout  time.Duration // one remote prestart RPC (2 min)
	SyncRetryWait    time.Duration // how long a job that may run only on one node is started there again after its sync steps ran out their deadline (10 min)
	KillGrace        time.Duration // TERM→KILL (5 s)
	// HoldVictimWait: how long a job of the held class waits for the loans
	// it ended before its start fails as busy (30 s; SPEC §6.12).
	HoldVictimWait  time.Duration
	ShutdownTimeout time.Duration // graceful shutdown bound (5 s)
	// MeshEvery: how often each linked peer is asked for the machines it
	// links (the one-hop mesh view, 5 s); MeshAsk bounds one such ask
	// (3 s). A peer's answer older than 3 MeshEvery is not shown as live.
	MeshEvery time.Duration
	MeshAsk   time.Duration
	// LoopbackEvery: how often the closed-loopback-port probe runs again
	// after the one at start (30 min, SPEC §6.14).
	LoopbackEvery time.Duration
	// RootlessRetry: how soon the rootless-engine probe runs again while
	// it reads "unknown" (SPEC §6.15).
	RootlessRetry time.Duration
	// FastLinkProbe: how often a peer connected over an overlay/public address
	// (tier 1) checks whether a configured direct LAN address (tier 0) is
	// reachable so it can switch back without waiting for a link drop (2 min).
	FastLinkProbe time.Duration
}

// DefaultTiming are the production values.
func DefaultTiming() Timing {
	return Timing{
		Heartbeat:        2 * time.Second,
		StreamSilence:    LinkSilenceLimit,
		LeaseTTL:         execenv.LeaseTTL,
		LeaseGrace:       5 * time.Second,
		HandoverTTL:      execenv.HandoverTTL,
		ReservationTTL:   30 * time.Second,
		BreakerThreshold: 3,
		BreakerCooldown:  60 * time.Second,
		PeerPoll:         2 * time.Second,
		BackoffMin:       time.Second,
		BackoffMax:       20 * time.Second,
		UnreachableLog:   10 * time.Minute,
		MetricsEvery:     2 * time.Second,
		SliceEvery:       20 * time.Second,
		CLIReattachWait:  proto.ReattachWait,
		CLIReconnectWait: proto.ClientReconnect,
		CLIDropGrace:     12 * time.Second,
		StdinWindow:      8 << 20,
		StdinQueue:       64 << 20,
		ClockEvery:       5 * time.Minute,
		SlotWait:         60 * time.Second,
		PrestartTimeout:  2 * time.Minute,
		SyncRetryWait:    10 * time.Minute,
		KillGrace:        5 * time.Second,
		HoldVictimWait:   30 * time.Second,
		ShutdownTimeout:  5 * time.Second,
		MeshEvery:        5 * time.Second,
		MeshAsk:          3 * time.Second,
		LoopbackEvery:    30 * time.Minute,
		RootlessRetry:    2 * time.Minute,
		FastLinkProbe:    2 * time.Minute,
	}
}

// Deps are the daemon's collaborators. Every interface may be faked.
type Deps struct {
	Config  NodeConfig
	Dirs    Dirs
	Store   store.Store         // required (use the memory store when the db is unavailable)
	Sched   scheduler.Scheduler // required
	Est     estimate.Estimator  // required
	Prober  metrics.Prober      // required
	Exec    execenv.Manager     // nil: this node accepts no remote jobs
	Scanner workspace.Scanner   // nil: remote placement fails over to local
	Peers   PeerSource          // nil: no peers
	Dialer  PeerDialer          // nil: no outbound connections
	UI      http.Handler        // nil: placeholder page
	Slice   SliceController     // nil: no kran.slice management
	// Session configures server-side peer sessions (keepalives).
	Session transport.SessionConfig
	// Debug serves GET /api/v1/debug/goroutines on the unix socket
	// (KRAN_DEBUG=1; used by the chaos suite).
	Debug bool
	// KillLocal kills a local job's process tree (default: scope or process
	// group kill with KillGrace).
	KillLocal func(pid, pgid int, scope string)
	// ScopeCgroup finds the cgroup v2 directory of a local job's systemd
	// scope from its main process ("" when it is not in that scope; nil:
	// /proc/<pid>/cgroup on Linux, nothing elsewhere).
	ScopeCgroup func(pid int, scope string) string
	// ClientAlive reports whether the process of a CLI that dropped its run
	// session still exists (nil: signal 0 to its pid).
	ClientAlive func(pid int) bool
	// Supervisor names the service manager running this daemon ("" = on
	// demand or by hand); reported by GET /api/v1/daemon.
	Supervisor string
	// NoListen skips the unix sockets and the UI listener (in-process tests
	// that drive Handler and ServePeerConn directly).
	NoListen bool
	// NetSignature summarizes this machine's network addresses; a change
	// makes disconnected peers retry at once (nil: the real interfaces).
	NetSignature func() string
	// LoopbackProbe reads how a closed loopback port answers here (SPEC
	// §6.14; nil: this machine's network).
	LoopbackProbe func(context.Context) proto.LoopbackRefusal
	// RootlessProbe reads whether a job of the --needs rootless-engine
	// class can start a rootless engine here (SPEC §6.15; nil: the
	// executor's probe). Run only where the owner opted in (config.RootlessOptInFile).
	RootlessProbe func(context.Context) proto.RootlessEngine
	Now           func() time.Time
	Logf          func(format string, args ...any)
	// FastLinkProbeFn tests whether a higher-tier direct peer address accepts
	// TCP connections (nil: 500 ms net.DialTimeout).
	FastLinkProbeFn func(ctx context.Context, addr string) bool
	Timing          Timing
}

// Daemon is one node's daemon.
type Daemon struct {
	// onFrame: tests, told of each frame a job's CLI is sent, before it is.
	onFrame atomic.Pointer[func(job string, t proto.FrameType)]
	// originOver: the origin's final spools stay over their budget by the
	// last day's (logged once per stretch, janitorOrigin).
	originOver atomic.Bool
	// originSpool: the last pass's count, for the node's state (doctor).
	originSpool atomic.Pointer[proto.OriginSpoolStatus]
	// loopback: the last closed-port reading (nil until one ran).
	loopback atomic.Pointer[proto.LoopbackRefusal]
	// rootless: the last rootless-engine reading (nil: the owner did not
	// opt in, SPEC §6.15).
	rootless atomic.Pointer[proto.RootlessEngine]
	// insideSeen: the runtimes with memory of their own whose kernel this
	// daemon has read from inside at least once (proto.NodeState.Unread).
	insideSeen sync.Map // proto.RuntimeKind → true
	// strayAsks counts reattach requests that were unreadable or for a job
	// this daemon does not hold (restored jobs' wait-end log).
	strayAsks atomic.Int64
	// peerMethodsOff: peer methods this daemon answers as unknown, as a
	// kran older than them does (tests of mixed versions; set before Run).
	peerMethodsOff map[string]bool
	// mesh: the machines linked peers link (one hop, meshview.go).
	mesh *meshView
	// admitHidesLabels: admit says it sends the job's facts but leaves the
	// labels out, as a misbehaving origin could (tests of the job-start
	// check; set before Run).
	admitHidesLabels bool

	deps   Deps
	cfg    NodeConfig
	self   string
	t      Timing
	now    func() time.Time
	logf   func(format string, args ...any)
	bus    *bus
	ids    idGen
	jobs   *jobTable
	peers  *peerManager
	watch  *nodeWatch // one log line per change of a node's runtime or link (nodewatch.go)
	target *targetSide
	// manifests: what this origin synced where (peer protocol 1.1).
	manifests *originManifests
	stats     *statsTracker
	// evictions counts the jobs kran's memory lending ended on this
	// machine today (NodeState.EvictedToday); runtimeOOMs those the machine
	// running out as a whole ended (NodeState.RuntimeOOMToday).
	evictions   evictCount
	runtimeOOMs evictCount
	ownCaps     evictCount // jobs that ended at their own cap (NodeState.OwnCapToday)
	history     metricsHistory
	ioGate      *ioGate // accept.io_pressure_max (SPEC §6.3)
	token       string

	draining atomic.Bool
	// resRec is the reserve `kran reserve` set (nil: the configured one;
	// reserve.go).
	resMu  sync.Mutex
	resRec *selfReserveRecord
	hold   holdState // new jobs kept out of the queue while a restart waits (hold.go)

	startedAt time.Time
	stopOnce  sync.Once
	// omitLeaseInfo: tests: publish no lease, as a kran older than it.
	omitLeaseInfo bool
	// omitConfirmPromotion: tests: omit Hello.ConfirmPromotion, as an older peer.
	omitConfirmPromotion bool
	stopReq              chan struct{} // closed when asked to stop (handover to a managed daemon)
	// testBeforeAccept and testAfterAccept: tests: run around the moment a
	// job's placement is taken (acceptPlacement), to hold a job there.
	testBeforeAccept, testAfterAccept atomic.Pointer[func(id string)]

	ctx      context.Context // daemon lifetime
	cancel   context.CancelFunc
	stopping atomic.Bool // graceful shutdown in progress: CLI drops are not cancels
	wg       sync.WaitGroup

	connMu       sync.Mutex
	conns        map[net.Conn]struct{} // hijacked run sessions and peer conns
	sessions     map[transport.Session]struct{}
	sessRPCs     map[transport.Session]int  // active non-subscribe server RPCs per session
	retiringSess map[transport.Session]bool // sessions sealed for retirement (no new RPCs admitted)

	infoMu   sync.Mutex
	info     proto.NodeInfo
	infoTime time.Time

	unixHandler http.Handler
	tcpHandler  http.Handler
	uiAddr      string
}

// New builds a daemon; Run starts it.
func New(deps Deps) (*Daemon, error) {
	if deps.Store == nil || deps.Sched == nil || deps.Est == nil || deps.Prober == nil {
		return nil, errors.New("daemon: store, scheduler, estimator and prober are required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logf == nil {
		deps.Logf = func(string, ...any) {}
	}
	if deps.Timing.Heartbeat == 0 {
		deps.Timing = DefaultTiming()
	}
	if deps.Timing.UnreachableLog <= 0 {
		deps.Timing.UnreachableLog = DefaultTiming().UnreachableLog
	}
	if deps.NetSignature == nil {
		deps.NetSignature = netSignature
	}
	if deps.LoopbackProbe == nil {
		deps.LoopbackProbe = loopback.Prober{}.Probe
	}
	if deps.Timing.LoopbackEvery <= 0 {
		deps.Timing.LoopbackEvery = DefaultTiming().LoopbackEvery
	}
	if deps.Timing.RootlessRetry <= 0 {
		deps.Timing.RootlessRetry = DefaultTiming().RootlessRetry
	}
	if deps.Timing.FastLinkProbe <= 0 {
		deps.Timing.FastLinkProbe = DefaultTiming().FastLinkProbe
	}
	if deps.FastLinkProbeFn == nil {
		deps.FastLinkProbeFn = probeTCPAddr
	}
	if deps.RootlessProbe == nil {
		if p, ok := deps.Exec.(execenv.RootlessProber); ok {
			deps.RootlessProbe = p.ProbeRootlessEngine
		}
	}
	if deps.Config.Name == "" {
		deps.Config.Name = defaultNodeName()
	}
	d := &Daemon{
		deps:         deps,
		cfg:          deps.Config,
		self:         deps.Config.Name,
		t:            deps.Timing,
		now:          deps.Now,
		logf:         deps.Logf,
		conns:        map[net.Conn]struct{}{},
		sessions:     map[transport.Session]struct{}{},
		sessRPCs:     map[transport.Session]int{},
		retiringSess: map[transport.Session]bool{},
		stopReq:      make(chan struct{}),
	}
	if d.cfg.Accept.RootlessEngine {
		// Opted in, not read yet: shown and waited for, never placed on.
		d.rootless.Store(&proto.RootlessEngine{State: proto.RootlessUnknown, Why: "not read yet", At: d.now()})
	}
	if d.deps.ClientAlive == nil {
		self := os.Getpid()
		// A client inside this process (tests) is never waited for.
		d.deps.ClientAlive = func(pid int) bool { return pid != self && processAlive(pid) }
	}
	if d.deps.KillLocal == nil {
		d.deps.KillLocal = func(pid, pgid int, scope string) { killLocal(pid, pgid, scope, d.t.KillGrace, d.logf) }
	}
	if d.deps.ScopeCgroup == nil {
		d.deps.ScopeCgroup = scopeCgroup
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.bus = newBus(d.now)
	d.jobs = newJobTable(d)
	d.stats = newStatsTracker(d.now)
	d.ioGate = newIOGate(d.cfg.Accept.IOPressureMax, d.cfg.Accept.IOPressureWindow)
	d.target = newTargetSide(d)
	d.manifests = newOriginManifests()
	d.peers = newPeerManager(d)
	d.watch = newNodeWatch(d.logf, d.now)
	d.mesh = &meshView{seen: map[string]*viaEntry{}, sigs: map[string]string{}}
	d.unixHandler = d.routes(true)
	d.tcpHandler = d.routes(false)
	return d, nil
}

// Name is the node name.
func (d *Daemon) Name() string { return d.self }

// Run serves until ctx ends, then shuts down gracefully.
func (d *Daemon) Run(ctx context.Context) error {
	defer d.cancel()
	d.startedAt = d.now()
	if err := os.MkdirAll(d.deps.Dirs.spoolDir(), 0o700); err != nil {
		return fmt.Errorf("create spool dir: %w", err)
	}
	if err := d.loadToken(); err != nil {
		return err
	}
	d.loadNodeID()
	d.loadDrains()
	d.loadReserve()
	d.refreshInfo(true)

	// Restore before listening: a CLI or origin reattaching right after a
	// restart must find its job.
	d.stats.rebuild(d)
	d.jobs.loadRecent()
	d.target.restore()
	d.jobs.restore()

	// Every linked peer is known to the scheduler (offline until it
	// connects) before the first job arrives, so --node and --gpu checks
	// see the whole mesh.
	if d.deps.Peers != nil {
		d.peers.reload()
	}

	// The scheduler knows this node's capacity before the first admit or
	// submit arrives (otherwise it would see "0 B free" until selfLoop's
	// first pass).
	d.publishSelf()

	var listeners []func()
	if !d.deps.NoListen {
		stop, err := d.listen()
		if err != nil {
			d.cancel()
			d.wg.Wait()
			return err
		}
		listeners = stop
	}

	d.goLoop(d.selfLoop)
	d.goLoop(d.target.sweepLoop)
	d.goLoop(d.peers.run)
	d.goLoop(d.meshLoop)
	d.goLoop(d.janitorLoop)
	d.goLoop(d.loopbackLoop)
	d.goLoop(d.rootlessLoop)
	if d.deps.Slice != nil {
		d.goLoop(d.sliceLoop)
	}
	if d.deps.Exec != nil {
		d.goLoop(d.vmReturnLoop)
		d.goLoop(func(ctx context.Context) {
			if err := d.deps.Exec.Run(ctx); err != nil && ctx.Err() == nil {
				d.logf("execenv: background loops ended: %v", err)
			}
		})
	}
	d.logf("kran daemon %s started on %s (protocol %d.%d)", version.Version, d.self, proto.ProtocolMajor, proto.ProtocolMinor)

	select {
	case <-ctx.Done():
	case <-d.stopReq:
		d.logf("stopping as asked (a managed daemon takes over)")
	}
	d.shutdown(listeners)
	return nil
}

func (d *Daemon) goLoop(fn func(ctx context.Context)) {
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		fn(d.ctx)
	}()
}

// shutdown stops accepting, lets detached supervisors and CLI-owned local
// jobs run on, persists what is active and returns within ShutdownTimeout.
func (d *Daemon) shutdown(listeners []func()) {
	d.logf("shutting down")
	d.stopping.Store(true)
	for _, stop := range listeners {
		stop()
	}
	d.jobs.persistAll()
	d.announceStop()
	d.cancel()
	d.bus.closeAll()
	d.connMu.Lock()
	for c := range d.conns {
		c.Close()
	}
	for s := range d.sessions {
		s.Close()
	}
	d.connMu.Unlock()
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d.t.ShutdownTimeout - 500*time.Millisecond):
		d.logf("shutdown: some goroutines did not finish in time")
	}
	d.jobs.closeSpools()
	d.logf("stopped")
}

// announceStop is the daemon's last act before it closes its sessions
// (SPEC §6.2): it marks every job whose supervisor outlives it as handed
// over (the supervisors then wait HandoverTTL for a heartbeat, not
// LeaseTTL), and tells each connected peer that it stops on purpose and is
// back within HandoverTTL: the peer keeps the leases of the jobs it runs
// for this node and does not give up the jobs it runs here. A peer older
// than the message answers bad_request, which does not matter.
func (d *Daemon) announceStop() {
	hold := d.t.HandoverTTL
	if hold <= 0 {
		return
	}
	if d.deps.Exec != nil {
		if n := d.deps.Exec.HandOverAll(); n > 0 {
			d.logf("shutdown: %d running jobs handed over (their supervisors wait %s for the next daemon)", n, hold.Round(time.Second))
		}
	}
	if d.peers == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), max(time.Second, d.t.ShutdownTimeout/3))
	defer cancel()
	var wg sync.WaitGroup
	for _, p := range d.peers.list() {
		s, release := p.borrowActive()
		if s == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer release()
			peerOneShot(ctx, s, proto.PeerNodeRestarting, "", proto.NodeRestarting{HoldMillis: hold.Milliseconds()}, nil)
		}()
	}
	wg.Wait()
}

func (d *Daemon) trackConn(c net.Conn) func() {
	d.connMu.Lock()
	d.conns[c] = struct{}{}
	d.connMu.Unlock()
	return func() {
		d.connMu.Lock()
		delete(d.conns, c)
		d.connMu.Unlock()
	}
}

func (d *Daemon) trackSession(s transport.Session) func() {
	d.connMu.Lock()
	d.sessions[s] = struct{}{}
	d.connMu.Unlock()
	return func() {
		d.connMu.Lock()
		delete(d.sessions, s)
		d.connMu.Unlock()
	}
}

// tryBeginSessionRPC admits a non-subscribe server RPC on s unless s has been
// sealed for retirement or is already closed. Paired with
// trySealSessionForRetire under lock order d.target.mu -> d.connMu.
func (d *Daemon) tryBeginSessionRPC(s transport.Session) (func(), bool) {
	d.connMu.Lock()
	if s.Err() != nil || d.retiringSess[s] {
		d.connMu.Unlock()
		return nil, false
	}
	d.sessRPCs[s]++
	d.connMu.Unlock()
	return func() {
		d.connMu.Lock()
		if n := d.sessRPCs[s]; n <= 1 {
			delete(d.sessRPCs, s)
		} else {
			d.sessRPCs[s] = n - 1
		}
		d.connMu.Unlock()
	}, true
}

// trySealSessionForRetire atomically verifies (under d.target.mu -> d.connMu)
// that s has neither active target reservations/jobs nor in-flight server RPCs.
// When both are zero, it permanently marks s in d.retiringSess before releasing
// either lock, so no new job.admit can succeed on s before s.Close() runs.
func (d *Daemon) trySealSessionForRetire(s transport.Session) bool {
	d.target.mu.Lock()
	defer d.target.mu.Unlock()
	for _, j := range d.target.jobs {
		if !j.ended && j.sess == s {
			return false
		}
	}
	d.connMu.Lock()
	defer d.connMu.Unlock()
	if d.sessRPCs[s] > 0 {
		return false
	}
	d.retiringSess[s] = true
	return true
}

func (d *Daemon) clearRetiringSession(s transport.Session) {
	d.connMu.Lock()
	delete(d.retiringSess, s)
	d.connMu.Unlock()
}

func (d *Daemon) clientAlive(pid int) bool { return d.deps.ClientAlive(pid) }

func (d *Daemon) storeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

func (d *Daemon) kvGet(key string) (string, bool) {
	ctx, cancel := d.storeCtx()
	defer cancel()
	v, ok, err := d.deps.Store.Get(ctx, key)
	if err != nil {
		d.logf("store: get %s: %v", key, err)
		return "", false
	}
	return v, ok
}

func (d *Daemon) kvSet(key, value string) {
	ctx, cancel := d.storeCtx()
	defer cancel()
	if err := d.deps.Store.Set(ctx, key, value); err != nil {
		d.logf("store: set %s: %v", key, err)
	}
}

func (d *Daemon) loadNodeID() {
	if d.cfg.ID != "" {
		return
	}
	if v, ok := d.kvGet("node.id"); ok && v != "" {
		d.cfg.ID = v
		return
	}
	d.cfg.ID = randomHex(16)
	d.kvSet("node.id", d.cfg.ID)
}

// refreshInfo re-probes static info (every 10 minutes, or when forced).
// While a runtime is unavailable it re-probes every 30 s instead: the
// usual causes (Docker or Colima not started yet, the Linux kran binary
// arriving with `kran link`) are fixed from outside, and the node should
// offer the runtime again right away rather than up to 10 minutes later.
// It re-probes at once when a runtime has come back since, and every 30 s
// while the reading inside a runtime reports another memory total than
// the info (a VM resized while kran ran; the engine may report the new
// size only a little later): SPEC §6.2.
func (d *Daemon) refreshInfo(force bool) proto.NodeInfo {
	m := d.deps.Prober.Sample()
	var now []proto.Runtime
	if d.deps.Exec != nil {
		now = d.deps.Exec.Runtimes(d.lifetime())
	}
	d.infoMu.Lock()
	fresh := !force && !d.infoTime.IsZero() && d.now().Sub(d.infoTime) < infoTTL(d.info.Runtimes, m) &&
		!cameBack(d.info.Runtimes, now)
	info := d.info
	d.infoMu.Unlock()
	if fresh {
		return info
	}
	ctx, cancel := context.WithTimeout(d.lifetime(), 30*time.Second)
	defer cancel()
	if !force {
		if err := d.deps.Prober.Refresh(ctx); err != nil {
			d.logf("metrics: refresh: %v", err)
		}
	}
	ni, err := d.deps.Prober.Info(ctx)
	if err != nil {
		d.logf("metrics: node info: %v", err)
	}
	ni.ID = d.cfg.ID
	ni.Name = d.self
	ni.Version = version.Version
	if !d.omitLeaseInfo {
		ni.LeaseTTLSeconds = d.t.LeaseTTL.Seconds()
	}
	if d.deps.Exec != nil {
		if !force {
			if err := d.deps.Exec.Refresh(ctx); err != nil {
				d.logf("execenv: refresh: %v", err)
			}
		}
		ni.Runtimes = d.deps.Exec.Runtimes(ctx)
	}
	d.infoMu.Lock()
	d.info = ni
	d.infoTime = d.now()
	d.infoMu.Unlock()
	return ni
}

// infoTTL is how long probed node info stays fresh (see refreshInfo):
// 30 s while a runtime is unavailable or its size disagrees with the
// reading inside it, else 10 minutes.
func infoTTL(rts []proto.Runtime, m proto.NodeMetrics) time.Duration {
	for _, rt := range rts {
		if !rt.Available || sizeDisagrees(rt, m) {
			return 30 * time.Second
		}
	}
	return 10 * time.Minute
}

// cameBack reports whether a runtime that was unavailable when the info
// was probed is available now (the executor's own view).
func cameBack(probed, now []proto.Runtime) bool {
	for _, p := range probed {
		if p.Available {
			continue
		}
		for _, n := range now {
			if n.Kind == p.Kind && n.Available {
				return true
			}
		}
	}
	return false
}

// sizeDisagrees reports whether a good reading inside the runtime reports
// a memory total more than 5 % (at least 512 MiB) away from the runtime's
// size in the info.
func sizeDisagrees(rt proto.Runtime, m proto.NodeMetrics) bool {
	rm, ok := m.Runtimes[rt.Kind]
	if !ok || rt.Mem <= 0 || !rm.Inside.Good(m.Time) {
		return false
	}
	d := rm.Inside.MemTotal - rt.Mem
	if d < 0 {
		d = -d
	}
	return d > max(rt.Mem/20, 512<<20)
}

func (d *Daemon) nodeInfo() proto.NodeInfo {
	d.infoMu.Lock()
	info := d.info
	d.infoMu.Unlock()
	if d.deps.Exec != nil && info.Runtimes != nil {
		// Cheap (execenv caches them) and changes between refreshes, e.g.
		// when the first container job has built the runtime image.
		info.Runtimes = d.deps.Exec.Runtimes(d.lifetime())
	}
	return info
}

// lifetime is the daemon context: canceled at shutdown.
func (d *Daemon) lifetime() context.Context { return d.ctx }

func (d *Daemon) janitorLoop(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	d.janitor()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.janitor()
		}
	}
}

// notable logs a line and shows it in the UI's event feed.
func (d *Daemon) notable(level, node, jobID, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	d.logf("%s", msg)
	d.bus.publish(proto.EventLog, proto.LogEvent{Level: level, Msg: msg, Time: d.now().UTC(), Node: node, JobID: jobID})
}

// singleCoreScore is a node's benchmark score (0 when unknown).
func (d *Daemon) singleCoreScore(node string) float64 {
	if node == d.self {
		return d.nodeInfo().SingleCoreScore
	}
	if p := d.peers.get(node); p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.st.Info.SingleCoreScore
	}
	return 0
}

// janitor prunes history and deletes spools older than 7 days.
func (d *Daemon) janitor() {
	ctx, cancel := context.WithTimeout(d.lifetime(), time.Minute)
	if n, err := d.deps.Store.PruneJobs(ctx, d.now().Add(-7*24*time.Hour)); err != nil {
		d.logf("store: prune: %v", err)
	} else if n > 0 {
		d.logf("store: pruned %d jobs older than 7 days", n)
	}
	cancel()
	dir := d.deps.Dirs.spoolDir()
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := d.now().Add(-7 * 24 * time.Hour)
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if d.jobs.get(e.Name()) != nil {
			continue
		}
		os.Remove(filepath.Join(dir, e.Name()))
	}
	d.janitorOrigin()
}

// janitorOrigin keeps the origin's spools within their budget and prunes
// the sync hash cache (SPEC §6.2), and says so in the log.
func (d *Daemon) janitorOrigin() {
	ctx, cancel := context.WithTimeout(d.lifetime(), 5*time.Minute)
	defer cancel()
	r := d.trimOriginSpools(ctx, false)
	if r.Removed > 0 {
		d.logf("origin spools: removed the output of %d final jobs, oldest first (%s), to keep them within runtime.origin_spool_budget %s (%s → %s)",
			r.Removed, humanBytes(r.Freed), humanBytes(r.Budget), humanBytes(r.Before), humanBytes(r.After))
	}
	if r.TombFailed > 0 {
		d.logf("origin spools: %d of the removed outputs got no note of their removal (the disk refused the small file); kran logs of them says no output is kept", r.TombFailed)
	}
	d.originSpool.Store(&proto.OriginSpoolStatus{Kept: r.After, Budget: r.Budget, Day: r.Day, At: d.now().UTC()})
	over := r.YoungOver > 0
	if over && !d.originOver.Load() {
		d.logf("origin spools: %s of final jobs' output, over runtime.origin_spool_budget %s: %s of it is from the last day, which stays (kran logs of the last day)",
			humanBytes(r.After), humanBytes(r.Budget), humanBytes(r.YoungOver))
	}
	d.originOver.Store(over)
	if p, ok := d.deps.Scanner.(workspace.CachePruner); ok && p != nil {
		if c := p.PruneCache(d.now(), workspace.HashCacheMaxAge, false); c.Files > 0 {
			d.logf("hash cache: removed %d files unused for 7 days (%s); their trees hash in full at their next sync", c.Files, humanBytes(c.Bytes))
		}
	}
}
