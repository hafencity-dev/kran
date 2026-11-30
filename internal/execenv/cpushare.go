package execenv

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The CPU share (SPEC §6.8, accept.cpu_cap = "share"): the pool, with a
// ceiling per job that the kernel enforces whatever the job's threads do.
// Weights alone ("pool") divide CPU time only among threads that are
// runnable at the same moment: a job whose threads sleep and wake through
// pipes (a build, a test runner, `head | sha256sum`) loses its share to a
// neighbour of busy loops, measured 2026-11-30 on mariuspc (an 8-ask job
// got 3.3-5.0 of its 10.3 CPUs) and devmac (a 4-ask job 2.6× slower beside a
// 2-ask neighbour). With "share" each container job's cpu.max is
//
//	max(min(ask, pool), pool × ask / Σ asks of the running container jobs)
//
// rewritten for every running job whenever one starts or ends. A job alone
// gets the whole pool; while the asks fit the pool (kran books by ask) the
// ceilings sum to the pool and each is at least its ask, so no neighbour
// can hold a job below its share; when lent CPUs let the asks exceed the
// pool every job keeps its ask as its ceiling, exactly as "ask" does. A
// share one job leaves idle is not used by another until the next start or
// end: the price of a guarantee that holds for every kind of thread.

// shareUnit rounds a ceiling down to what docker --cpus takes (1/100 CPU),
// so the ceilings never sum above the pool.
const shareUnit = 0.01

// shareAsk is the ask a job counts with: at least one CPU, as for its
// weight (cpuWeightFor), so a job without an ask is never squeezed to
// nothing.
func shareAsk(ask float64) float64 {
	if math.IsNaN(ask) || ask < 1 {
		return 1
	}
	return ask
}

// shareCeilings computes every job's ceiling (CPUs) from the asks of the
// running container jobs and the pool's size.
func shareCeilings(asks map[string]float64, pool float64) map[string]float64 {
	out := make(map[string]float64, len(asks))
	if pool <= 0 {
		return out
	}
	var sum float64
	for _, a := range asks {
		sum += shareAsk(a)
	}
	for id, a := range asks {
		a = shareAsk(a)
		share := math.Floor(pool*a/sum/shareUnit+1e-9) * shareUnit
		out[id] = math.Max(math.Min(a, pool), share)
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
	// the periodic pass tries again.
	pending bool
	// note: the last line logged, so a pass that changes nothing is quiet.
	note string

	runMu sync.Mutex // one pass at a time, so updates never interleave
}

// shareMember is one job that counts in the share.
type shareMember struct {
	ask     float64
	pool    float64 // the pool its start was planned with
	tracked bool    // its container may exist (else: still starting)
}

// shareMembers lists the container jobs that count: tracked ones that have
// not ended and run under the share, and the ones starting.
func (m *manager) shareMembers() map[string]shareMember {
	out := map[string]shareMember{}
	m.jobsMu.Lock()
	for id, js := range m.jobs {
		if js.spec.CPUShare && !js.isDone() {
			out[id] = shareMember{ask: js.spec.CPUs, pool: js.spec.CPUSharePool, tracked: true}
		}
	}
	m.jobsMu.Unlock()
	m.share.mu.Lock()
	for id, a := range m.share.starting {
		if _, ok := out[id]; !ok {
			out[id] = shareMember{ask: a, pool: m.share.pool}
		}
	}
	m.share.mu.Unlock()
	return out
}

// shareJoin counts a starting job and returns the ceiling its container
// starts with: its share beside every job running or starting now.
func (m *manager) shareJoin(id string, ask, pool float64) float64 {
	members := m.shareMembers()
	m.share.mu.Lock()
	defer m.share.mu.Unlock()
	if m.share.starting == nil {
		m.share.starting, m.share.applied = map[string]float64{}, map[string]float64{}
	}
	m.share.pool = pool
	m.share.starting[id] = ask
	asks := map[string]float64{id: ask}
	for mid, mm := range members {
		if mid != id {
			asks[mid] = mm.ask
		}
	}
	c := shareCeilings(asks, pool)[id]
	m.share.applied[id] = c
	return c
}

// shareTracked: the job is tracked now (its own record counts); the others
// shrink to make room.
func (m *manager) shareTracked(id string) {
	m.share.mu.Lock()
	delete(m.share.starting, id)
	m.share.mu.Unlock()
	go m.shareRebalance(context.Background())
}

// shareLeave: the job's start failed, or it ended; the others grow.
func (m *manager) shareLeave(id string) {
	m.share.mu.Lock()
	_, s := m.share.starting[id]
	_, a := m.share.applied[id]
	delete(m.share.starting, id)
	delete(m.share.applied, id)
	m.share.mu.Unlock()
	if s || a {
		go m.shareRebalance(context.Background())
	}
}

// shareRebalance gives every tracked share job its ceiling: lower ones
// first, so the ceilings never sum above the pool while they change. A job
// restored after a restart under another cap mode gets its whole pool back
// (never a stale small ceiling); the same after a restart in "share" mode
// before any start: the pool its own start was planned with.
func (m *manager) shareRebalance(ctx context.Context) {
	m.share.runMu.Lock()
	defer m.share.runMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	members := m.shareMembers()
	m.share.mu.Lock()
	if m.share.applied == nil {
		m.share.starting, m.share.applied = map[string]float64{}, map[string]float64{}
	}
	pool := m.share.pool
	for id := range m.share.applied { // jobs that ended: forget them
		if _, ok := members[id]; !ok {
			delete(m.share.applied, id)
		}
	}
	m.share.mu.Unlock()
	if len(members) == 0 {
		m.share.mu.Lock()
		m.share.pending = false
		m.share.mu.Unlock()
		return
	}
	var target map[string]float64
	if m.opts.CPUCap == "share" {
		if pool <= 0 {
			for _, mm := range members {
				pool = math.Max(pool, mm.pool)
			}
		}
		asks := make(map[string]float64, len(members))
		for id, mm := range members {
			asks[id] = mm.ask
		}
		target = shareCeilings(asks, pool)
	} else {
		target = make(map[string]float64, len(members))
		for id, mm := range members {
			target[id] = mm.pool
		}
	}
	type change struct {
		id       string
		from, to float64
	}
	var changes []change
	m.share.mu.Lock()
	for id, mm := range members {
		t, ok := target[id]
		if !mm.tracked || !ok || t <= 0 {
			continue
		}
		if from, ok := m.share.applied[id]; !ok || math.Abs(from-t) >= shareUnit/2 {
			changes = append(changes, change{id, from, t})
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
	var done, failed []string
	for _, c := range changes {
		if err := m.cpuUpdate(ctx, c.id, c.to); err != nil {
			pending = true
			failed = append(failed, c.id+": "+err.Error())
			continue
		}
		m.share.mu.Lock()
		m.share.applied[c.id] = c.to
		m.share.mu.Unlock()
		done = append(done, c.id+" "+strconv.FormatFloat(c.to, 'f', 2, 64))
	}
	m.share.mu.Lock()
	m.share.pending = pending
	var note string
	if len(done) > 0 {
		note = "CPU share: " + strconv.Itoa(len(members)) + " jobs on a pool of " + strconv.FormatFloat(pool, 'f', -1, 64) + " CPUs; ceilings now " + strings.Join(done, ", ")
	}
	if len(failed) > 0 {
		note = strings.TrimPrefix(note+"; not set yet (tried again): "+strings.Join(failed, "; "), "; ")
	}
	changed := note != "" && note != m.share.note
	if note != "" {
		m.share.note = note
	}
	m.share.mu.Unlock()
	if changed && m.logf != nil {
		m.logf("%s", note)
	}
}

// shareDue reports whether the periodic pass has work: a failed update to
// retry, or share jobs whose ceilings may have drifted (a container that
// did not exist yet when its update was tried).
func (m *manager) shareDue() bool {
	m.share.mu.Lock()
	defer m.share.mu.Unlock()
	return m.share.pending
}

// cpuUpdate sets a running job container's ceiling.
func (m *manager) cpuUpdate(ctx context.Context, id string, cpus float64) error {
	if m.tun.cpuUpdate != nil {
		return m.tun.cpuUpdate(ctx, id, cpus)
	}
	dk, why := m.docker()
	if dk == nil {
		return &shareErr{why}
	}
	_, err := dk.run(ctx, nil, "update", "--cpus", strconv.FormatFloat(cpus, 'f', 2, 64), m.ns+"-job-"+id)
	return err
}

type shareErr struct{ why string }

func (e *shareErr) Error() string { return "the container runtime is not usable: " + e.why }
