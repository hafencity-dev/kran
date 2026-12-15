package execenv

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The CPU share (SPEC §6.8, accept.cpu_cap = "share"): the pool, with a
// ceiling per job that the kernel enforces whatever the job's threads do.
// Weights alone ("pool") divide CPU time only among threads that are
// runnable at the same moment: a job whose threads sleep and wake through
// pipes (a build, a test runner, `head | sha256sum`) loses its share to a
// neighbour of busy loops, measured 2026-11-30 on mariuspc (an 8-ask job
// got 3.3-5.0 of its 10.3 CPUs) and devmac (a 4-ask job 2.6× slower beside a
// 2-ask neighbour). With "share" each container job's cpu.max is its ask
// plus a part of what the asks leave of the pool, the part in proportion
// to the ask (an ask under one CPU weighs one), rewritten for every
// running job whenever one starts or ends. A job alone gets the whole
// pool; while the asks fit the pool (kran books by ask) the ceilings sum to
// it and each is at least its ask, so no neighbour can hold a job below
// its share; when lent CPUs let the asks exceed the pool every job keeps
// its ask (at least one CPU, at most the pool) as its ceiling, as "ask"
// does. A share one job leaves idle is not used by another until the next
// start or end: the price of a guarantee that holds for every kind of
// thread.

const (
	// shareUnit: docker --cpus takes 1/100 CPU; ceilings are rounded down
	// to it, so they never sum above the pool.
	shareUnit = 0.01
	// shareMinAsk: the least a job counts as asking (an estimate never
	// books less, estimate.minGroupCPUs), so no ceiling is near zero.
	shareMinAsk = 0.5
	// shareUnknown: an applied ceiling not known (an update that failed);
	// it equals no target.
	shareUnknown = -1
	// shareStartGrace: how long a freshly started container may return 404
	// ("No such container") while Docker finishes creating it before the
	// rebalance loop logs a "not set yet" line. Retries still happen cleanly.
	shareStartGrace = 15 * time.Second
)

// shareCeilings computes every job's ceiling (CPUs) from the asks of the
// container jobs running or starting and the pool's size.
func shareCeilings(asks map[string]float64, pool float64) map[string]float64 {
	out := make(map[string]float64, len(asks))
	if pool <= 0 || math.IsNaN(pool) || math.IsInf(pool, 0) {
		return out
	}
	real := func(a float64) float64 {
		if math.IsNaN(a) || a < shareMinAsk {
			return shareMinAsk
		}
		return math.Min(a, pool)
	}
	var sumA, sumS float64
	for _, a := range asks {
		a = real(a)
		sumA += a
		sumS += math.Max(a, 1)
	}
	for id, a := range asks {
		a = real(a)
		s := math.Max(a, 1)
		if sumA > pool+1e-9 { // past the pool: the ask, as "ask" caps
			out[id] = math.Min(s, pool)
			continue
		}
		c := a + (pool-sumA)*s/sumS
		out[id] = math.Max(shareUnit, math.Floor(c/shareUnit+1e-9)*shareUnit)
	}
	return out
}

// cpuShare is the manager's record of the share: who counts, and what
// ceiling each job's container has.
type cpuShare struct {
	mu sync.Mutex
	// pool: the pool's size at the latest start (0: no share start since
	// the daemon started; restored jobs then use their own record).
	pool float64
	// starting: jobs counted from their start's CPU plan until they are
	// tracked (or their start failed), with their asks.
	starting map[string]float64
	// applied: the ceiling each job's container was given (at its run, or
	// by the last update that worked).
	applied map[string]float64
	// pending: an update failed (the container did not exist yet, say);
	// the loop tries again.
	pending bool
	// note: the last line logged, so a pass that changes nothing is quiet.
	note string
	// kick asks the loop (shareLoop, owned by Run) for a pass; one pending
	// kick is enough, so bursts of starts and ends make one pass.
	kick chan struct{}
	// hist: each share job's recent CPU readings (cpulend.go).
	hist map[string][]useSample
	// lenders: the jobs lending part of their share at the last pass;
	// loggedAt, loggedJobs and loggedFail: when a line was last logged, for
	// which jobs, and whether it named a failure (lending's own changes are
	// logged at most once a minute).
	lenders    map[string]bool
	loggedAt   time.Time
	loggedJobs string
	loggedFail bool
	unlogged   bool // a change was held back since the last line
	// retriedAt: when updates that had failed were last sent again (the
	// lending tick does not resend them more often than shareEvery).
	retriedAt time.Time
	// setupGone: jobs whose own container took a ceiling, so their setup
	// container has ended and is no longer updated.
	setupGone map[string]bool
	// trackedAt: when each job joined/started tracking in the share (used to
	// suppress transient startup 404 log noise while Docker creates containers).
	trackedAt map[string]time.Time
}

// shareMember is one job that counts in the share.
type shareMember struct {
	ask     float64
	pool    float64 // the pool its start was planned with
	tracked bool    // its container may exist (else: still starting)
	dir     string  // its job dir (its supervisor's readings), when tracked
	// since: when its command started running (zero: still syncing or in
	// its setup, whose container its readings do not cover).
	since time.Time
}

// shareTrackedJobs lists the tracked container jobs that count: those
// running under the share, and (when this daemon runs "share") jobs a
// previous daemon started under the plain pool, which would otherwise
// crowd the share's jobs until they end.
func (m *manager) shareTrackedJobs() map[string]shareMember {
	out := map[string]shareMember{}
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	for id, js := range m.jobs {
		if js.isDone() {
			continue
		}
		js.mu.Lock()
		since := js.runningAt
		js.mu.Unlock()
		switch {
		case js.spec.CPUShare:
			out[id] = shareMember{ask: js.spec.CPUs, pool: js.spec.CPUSharePool, tracked: true, dir: js.dir, since: since}
		case effectiveCPUCap(m.opts.CPUCap) == "share" && js.spec.Runtime == proto.RuntimeContainer && !js.spec.CPUAskCap && js.spec.CPUPoolMax > 0:
			out[id] = shareMember{ask: js.spec.CPUs, pool: js.spec.CPUPoolMax, tracked: true, dir: js.dir, since: since}
		}
	}
	return out
}

// shareMembersLocked adds the starting jobs; m.share.mu is held (the lock
// order is share.mu, then jobsMu, never the other way).
func (m *manager) shareMembersLocked() map[string]shareMember {
	out := m.shareTrackedJobs()
	for id, a := range m.share.starting {
		if _, ok := out[id]; !ok {
			out[id] = shareMember{ask: a, pool: m.share.pool}
		}
	}
	return out
}

func (m *manager) shareInitLocked() {
	if m.share.starting == nil {
		m.share.starting, m.share.applied = map[string]float64{}, map[string]float64{}
	}
	if m.share.trackedAt == nil {
		m.share.trackedAt = map[string]time.Time{}
	}
}

// shareJobActive reports whether job id is still tracked and not done.
// Callers may hold m.share.mu (maintains lock order share.mu -> jobsMu).
func (m *manager) shareJobActive(id string) bool {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	js := m.jobs[id]
	return js != nil && !js.isDone()
}

func isContainerNotFound(err error) bool {
	if err == nil {
		return false
	}
	return isNotFound(err) || strings.Contains(err.Error(), "No such container")
}

// shareJoin counts a starting job and returns the ceiling its container
// starts with: its share beside every job running or starting now. The
// join reads the others under the same lock its own entry is written
// under, so two starts at once each see the other.
func (m *manager) shareJoin(id string, ask, pool float64) float64 {
	m.share.mu.Lock()
	defer m.share.mu.Unlock()
	m.shareInitLocked()
	m.share.pool = pool
	m.share.starting[id] = ask
	m.share.trackedAt[id] = m.now()
	delete(m.share.setupGone, id)
	asks := map[string]float64{}
	for mid, mm := range m.shareMembersLocked() {
		asks[mid] = mm.ask
	}
	asks[id] = ask
	c := shareCeilings(asks, pool)[id]
	m.share.applied[id] = c
	return c
}

// shareTracked: the job is tracked now (its own record counts); the others
// shrink to make room.
func (m *manager) shareTracked(id string) {
	m.share.mu.Lock()
	m.shareInitLocked()
	delete(m.share.starting, id)
	m.share.trackedAt[id] = m.now()
	m.share.mu.Unlock()
	m.shareKick()
}

// shareLeave: the job's start failed, or it ended; the others grow.
func (m *manager) shareLeave(id string) {
	m.share.mu.Lock()
	_, s := m.share.starting[id]
	_, a := m.share.applied[id]
	delete(m.share.starting, id)
	delete(m.share.applied, id)
	delete(m.share.trackedAt, id)
	delete(m.share.setupGone, id) // the same id may start here again, with a setup of its own
	m.share.mu.Unlock()
	if s || a {
		m.shareKick()
	}
}

// shareKick asks the loop for a pass (a no-op without a loop: tests).
func (m *manager) shareKick() {
	select {
	case m.share.kick <- struct{}{}:
	default:
	}
}

// shareLoop runs the passes: on a kick, and every few seconds while an
// update failed. Run owns it.
func (m *manager) shareLoop(ctx context.Context) {
	every := m.tun.shareEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	// Event-driven rebalancing fires immediately via shareKick() on job
	// admission/completion; the periodic lending sample runs at 2s (matching
	// host metrics cadence) and only sends docker updates on actual changes.
	tick := m.tun.shareTick
	if tick <= 0 {
		tick = 2 * time.Second
	}
	lt := time.NewTicker(tick)
	defer lt.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.share.kick:
			m.shareRebalance(ctx)
		case <-t.C:
			if m.shareDue() {
				m.shareRebalance(ctx)
			}
		case <-lt.C:
			if m.lendOn() && m.shareSample(m.now()) > 0 {
				m.shareRebalanceFrom(ctx, true)
			}
		}
	}
}

// shareRebalance gives every tracked share job its ceiling: lower ones
// first, so the ceilings never sum above the pool while they change. A job
// restored after a restart under another cap mode gets its whole pool back
// (never a stale small ceiling); the same after a restart in "share" mode
// before any start: the pool its own start was planned with. Neither is
// set above the CPUs Docker has now (a VM resized meanwhile).
func (m *manager) shareRebalance(ctx context.Context) { m.shareRebalanceFrom(ctx, false) }

// shareRebalanceFrom is a pass; tick: lending's every-second pass, which
// resends failed updates no more often than shareEvery.
func (m *manager) shareRebalanceFrom(ctx context.Context, tick bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	m.share.mu.Lock()
	m.shareInitLocked()
	members := m.shareMembersLocked()
	pool := m.share.pool
	for id := range m.share.applied { // jobs that ended: forget them
		if _, ok := members[id]; !ok {
			delete(m.share.applied, id)
			delete(m.share.trackedAt, id)
			delete(m.share.setupGone, id)
		}
	}
	m.share.mu.Unlock()
	if len(members) == 0 {
		m.share.mu.Lock()
		m.share.pending = false
		m.share.mu.Unlock()
		return
	}
	ncpu := 0
	if m.tun.cpuUpdate == nil {
		if dk, _ := m.docker(); dk != nil {
			ncpu = dk.info.NCPU
		}
	}
	clamp := func(c float64) float64 {
		if ncpu > 0 {
			return math.Min(c, float64(ncpu))
		}
		return c
	}
	var target map[string]float64
	var lenders map[string]bool
	if effectiveCPUCap(m.opts.CPUCap) == "share" {
		if pool <= 0 {
			for _, mm := range members {
				pool = math.Max(pool, mm.pool)
			}
		}
		pool = clamp(pool)
		asks := make(map[string]float64, len(members))
		for id, mm := range members {
			asks[id] = mm.ask
		}
		target = shareCeilings(asks, pool)
		if m.lendOn() {
			m.share.mu.Lock()
			in := m.lendInputsLocked(members, target, m.now())
			m.share.mu.Unlock()
			target, lenders = shareLend(in, pool)
		}
	} else {
		target = make(map[string]float64, len(members))
		for id, mm := range members {
			target[id] = clamp(mm.pool)
		}
	}
	type change struct {
		id       string
		from, to float64
	}
	var changes []change
	m.share.mu.Lock()
	every := m.tun.shareEvery
	if every <= 0 {
		every = 5 * time.Second
	}
	retryNow := !tick || m.now().Sub(m.share.retriedAt) >= every
	held := false
	for id, mm := range members {
		t, ok := target[id]
		if !mm.tracked || !ok || t <= 0 {
			continue
		}
		from, ok := m.share.applied[id]
		switch {
		case ok && from == shareUnknown && !retryNow:
			held = true // a failed update waits for its retry
		case ok && math.Abs(from-t) < shareUnit/2:
		case ok && from >= 0 && t > from && t-from < lendStep && len(lenders) > 0 && !lenders[id]:
			// A borrower's small raise waits: fewer updates; the ceilings
			// then sum to less than the pool, never more.
		default:
			changes = append(changes, change{id, from, t})
		}
	}
	lendNow := len(lenders) > 0 || len(m.share.lenders) > 0
	for id := range m.share.lenders { // a lender that took its share back
		if !lenders[id] { // needs a whole fresh window before it lends again
			delete(m.share.hist, id)
		}
	}
	m.share.lenders = lenders
	for _, c := range changes {
		if c.from == shareUnknown {
			m.share.retriedAt = m.now()
			break
		}
	}
	m.share.mu.Unlock()
	sort.Slice(changes, func(i, j int) bool {
		di, dj := changes[i].to-changes[i].from, changes[j].to-changes[j].from
		if di != dj {
			return di < dj // the largest decrease first
		}
		return changes[i].id < changes[j].id
	})
	pending := false
	rebalanceSurvivors := false
	var done, failed []string
	for _, c := range changes {
		if err := m.cpuUpdate(ctx, c.id, c.to); err != nil {
			// Check whether the job already ended while cpuUpdate ran: never
			// re-insert an exited job into applied or keep retrying it, and
			// trigger a fresh pass so surviving jobs reclaim its share even if
			// shareLeave runs after applied[c.id] was deleted here.
			m.share.mu.Lock()
			active := m.shareJobActive(c.id)
			if !active {
				delete(m.share.applied, c.id)
				delete(m.share.trackedAt, c.id)
				delete(m.share.setupGone, c.id)
				m.share.mu.Unlock()
				rebalanceSurvivors = true
				continue
			}
			// Still active (e.g. setup container ran while main container has
			// not been created yet): mark unknown so a later pass applies the
			// ceiling once the container appears.
			m.share.applied[c.id] = shareUnknown
			tAt := m.share.trackedAt[c.id]
			inGrace := isContainerNotFound(err) && !tAt.IsZero() && m.now().Sub(tAt) < shareStartGrace
			m.share.mu.Unlock()
			pending = true
			if !inGrace {
				failed = append(failed, c.id+": "+err.Error())
			}
			continue
		}
		m.share.mu.Lock()
		if m.shareJobActive(c.id) {
			m.share.applied[c.id] = c.to
			if m.share.setupGone == nil {
				m.share.setupGone = map[string]bool{}
			}
			m.share.setupGone[c.id] = true // its own container runs: setup has ended
		}
		m.share.mu.Unlock()
		done = append(done, c.id+" "+strconv.FormatFloat(c.to, 'f', 2, 64))
	}
	if rebalanceSurvivors {
		m.shareKick()
	}
	m.share.mu.Lock()
	m.share.pending = pending || held
	var note string
	if len(done) > 0 {
		note = "CPU share: " + strconv.Itoa(len(members)) + " jobs on a pool of " + strconv.FormatFloat(pool, 'f', -1, 64) + " CPUs; ceilings now " + strings.Join(done, ", ")
	}
	if len(failed) > 0 {
		note = strings.TrimPrefix(note+"; not set yet (tried again): "+strings.Join(failed, "; "), "; ")
	}
	if len(lenders) > 0 && note != "" {
		note += "; lending: " + strings.Join(sortedKeys(lenders), ", ")
	}
	changed := note != "" && note != m.share.note
	// Lending's own changes come often: while anyone lends (or just did),
	// a change is logged at once only when the jobs change or a failure
	// appears or clears, else at most once a minute. Without lending every
	// change is logged.
	jobs := strings.Join(sortedKeys(memberSet(members)), ",")
	if changed && lendNow && len(failed) == 0 && !m.share.loggedFail && jobs == m.share.loggedJobs &&
		!m.share.loggedAt.IsZero() && m.now().Sub(m.share.loggedAt) < time.Minute {
		changed = false
		m.share.unlogged = true
	}
	if note == "" && m.share.unlogged && m.now().Sub(m.share.loggedAt) >= time.Minute {
		// A quiet pass after a held-back line: the ceilings in force now.
		note, changed = m.share.note+" (held back, in force since)", true
	}
	if note != "" {
		m.share.note = note
	}
	if changed {
		m.share.loggedAt, m.share.loggedJobs, m.share.loggedFail = m.now(), jobs, len(failed) > 0
		m.share.unlogged = false
	}
	m.share.mu.Unlock()
	if changed && m.logf != nil {
		m.logf("%s", note)
	}
}

// shareDue reports whether an update failed and waits to be tried again.
func (m *manager) shareDue() bool {
	m.share.mu.Lock()
	defer m.share.mu.Unlock()
	return m.share.pending
}

// cpuUpdate sets a running job container's ceiling, and its setup
// container's while that runs (it was created with the job's starting
// ceiling and must follow too). Only the job's own container decides
// success: it is created later with the ceiling in the spec file, so a
// ceiling counts as set only once that one took it.
func (m *manager) cpuUpdate(ctx context.Context, id string, cpus float64) error {
	if m.tun.cpuUpdate != nil {
		return m.tun.cpuUpdate(ctx, id, cpus)
	}
	dk, why := m.docker()
	if dk == nil {
		return &shareErr{why}
	}
	name := m.ns + "-job-" + id
	m.share.mu.Lock()
	gone := m.share.setupGone[id]
	m.share.mu.Unlock()
	if dk.api != nil {
		// Direct Engine API over unix socket: ~1ms and zero CLI process forks.
		if !gone {
			_ = dk.api.updateCPUs(ctx, name+"-setup", cpus) // gone after its setup: not an error
		}
		return dk.api.updateCPUs(ctx, name, cpus)
	}
	fig := strconv.FormatFloat(cpus, 'f', 2, 64)
	if !gone {
		dk.run(ctx, nil, "update", "--cpus", fig, name+"-setup") // gone after its setup: not an error
	}
	_, err := dk.run(ctx, nil, "update", "--cpus", fig, name)
	return err
}

type shareErr struct{ why string }

func (e *shareErr) Error() string { return "the container runtime is not usable: " + e.why }

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func memberSet(m map[string]shareMember) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}
