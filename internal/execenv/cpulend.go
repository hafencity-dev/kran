package execenv

import (
	"math"
	"path/filepath"
	"time"
)

// Lending the share (SPEC §6.8, accept.cpu_cap = "share", on unless
// accept.cpu_share_lend = false). A ceiling held by a job that uses far
// less of it is room nobody else may use: on 2026-11-30 a mostly idle 4-ask
// job beside a job alone on mariuspc's pool of 18 cut the second one's
// ceiling to 9 (29.7 s against 18.4 s truly alone). So a job whose use
// stayed well below its share for a whole window (15 s, counted only while
// its command runs, after its sync and setup) lends the part of its
// ceiling it does not use: its ceiling goes down to what it used in the
// window plus a margin, never below its ask, and what it frees is added to
// the ceilings of the jobs that do not lend, in proportion to their asks;
// the ceilings still sum to the pool. A job that lends and presses on its
// lowered ceiling gets its whole share back at the next pass (every
// second). Only the part above the ask is ever lent: a job's ceiling never
// goes below its ask, so a job whose threads sleep and wake keeps its ask
// at once, whatever any loop does, and waits at most one pass plus one
// reading (about 2 s, plus the docker updates) for the part above it.

const (
	// lendMin: less than this is not worth lending (or the churn).
	lendMin = 1.0
	// lendMargin: the margin above the most a lending job used in the
	// window, at least lendMarginMin CPUs.
	lendMargin    = 0.25
	lendMarginMin = 1.0
	// lendStep: a raise of a borrower's ceiling smaller than this waits
	// (fewer docker updates; lowering is never held back).
	lendStep = 0.5
	// lendFresh: a reading older than this does not count (a supervisor
	// that stopped writing).
	lendFresh = 3 * time.Second
	// lendWindowDefault: how long a job's use must stay low before it
	// lends. Longer than common pauses (measured 2026-11-30, case (v): with
	// 5 s, a job pausing 10 s between bursts lent and paid about 2 s at its
	// ask at each next burst, 4 % slower overall); a lender pays that only
	// after an idle stretch longer than this, which the others used.
	lendWindowDefault = 15 * time.Second
)

// lendIn is what lending knows of one job.
type lendIn struct {
	ask  float64 // its ask
	base float64 // its share without lending (shareCeilings)
	cur  float64 // the ceiling its container has now (shareUnknown: not known)
	// known: readings cover the whole window and the latest is fresh;
	// peak the most it used in the window, last the latest reading.
	known      bool
	peak, last float64
}

// lendMarginFor is the room a lending job keeps above its use.
func lendMarginFor(peak float64) float64 {
	return math.Max(lendMarginMin, lendMargin*peak)
}

// shareLend turns the base ceilings into lent ones: who lends, at what
// ceiling, and the others' ceilings with the lent room added. Without a
// job that lends, or without one to lend to, every job keeps its base.
func shareLend(in map[string]lendIn, pool float64) (out map[string]float64, lenders map[string]bool) {
	out = make(map[string]float64, len(in))
	lenders = map[string]bool{}
	var freed float64
	for id, j := range in {
		out[id] = j.base
		if !j.known {
			continue
		}
		if j.cur < 0 { // its own ceiling is not known: nothing is lent from it
			continue
		}
		ask := math.Min(math.Max(j.ask, shareMinAsk), pool)
		m := lendMarginFor(j.peak)
		// Pressing on a lowered ceiling: it wants its share back now.
		if j.cur > 0 && j.cur < j.base-shareUnit/2 && j.last >= j.cur-m/2 {
			continue
		}
		want := math.Ceil((j.peak+m)*2) / 2 // whole half CPUs: less churn
		t := math.Max(math.Min(ask, j.base), want)
		t = math.Ceil(t/shareUnit-1e-9) * shareUnit // on docker's grid, never below the ask
		if j.base-t < lendMin {
			continue
		}
		lenders[id] = true
		out[id] = t
		freed += j.base - t
	}
	var sumS float64
	for id, j := range in {
		if !lenders[id] {
			sumS += math.Max(math.Min(math.Max(j.ask, shareMinAsk), pool), 1)
		}
	}
	if len(lenders) == 0 || sumS == 0 {
		for id, j := range in {
			out[id] = j.base
		}
		return out, map[string]bool{}
	}
	for id, j := range in {
		if lenders[id] {
			continue
		}
		s := math.Max(math.Min(math.Max(j.ask, shareMinAsk), pool), 1)
		c := j.base + freed*s/sumS
		out[id] = math.Min(pool, math.Floor(c/shareUnit+1e-9)*shareUnit)
	}
	return out, lenders
}

// useSample is one reading of a job's CPU use (its supervisor's live.json).
type useSample struct {
	at   time.Time
	cpus float64
}

// shareSample reads every tracked share job's latest use into its history
// and reports how many jobs count.
func (m *manager) shareSample(now time.Time) int {
	m.share.mu.Lock()
	members := m.shareMembersLocked()
	if m.share.hist == nil {
		m.share.hist = map[string][]useSample{}
	}
	for id := range m.share.hist {
		if _, ok := members[id]; !ok {
			delete(m.share.hist, id)
		}
	}
	m.share.mu.Unlock()
	window := m.lendWindow()
	for id, mm := range members {
		if !mm.tracked || mm.dir == "" {
			continue
		}
		var s liveSample
		if readJSON(filepath.Join(mm.dir, fileLive), &s) != nil || s.Time.IsZero() {
			continue
		}
		m.share.mu.Lock()
		h := m.share.hist[id]
		if len(h) == 0 || s.Time.After(h[len(h)-1].at) {
			h = append(h, useSample{s.Time, s.CPUs})
		}
		cut := 0
		for cut < len(h)-1 && h[cut+1].at.Before(now.Add(-window)) {
			cut++ // keep one reading at or before the window's start
		}
		m.share.hist[id] = h[cut:]
		m.share.mu.Unlock()
	}
	return len(members)
}

// lendInputs builds lending's view of the members (m.share.mu held).
func (m *manager) lendInputsLocked(members map[string]shareMember, base map[string]float64, now time.Time) map[string]lendIn {
	window := m.lendWindow()
	in := make(map[string]lendIn, len(members))
	for id, mm := range members {
		j := lendIn{ask: mm.ask, base: base[id], cur: shareUnknown}
		if c, ok := m.share.applied[id]; ok {
			j.cur = c
		}
		h := m.share.hist[id]
		// Known only for a job that has run its command for a whole window:
		// before that its readings miss its sync and its setup container,
		// and it would lend just before its work begins.
		running := !mm.since.IsZero() && !mm.since.After(now.Add(-window))
		if mm.tracked && running && len(h) > 0 && !h[0].at.After(now.Add(-window)) && now.Sub(h[len(h)-1].at) <= lendFresh {
			j.known, j.last = true, h[len(h)-1].cpus
			for _, s := range h {
				if !s.at.Before(now.Add(-window)) || s == h[0] {
					j.peak = math.Max(j.peak, s.cpus)
				}
			}
		}
		in[id] = j
	}
	return in
}

func (m *manager) lendWindow() time.Duration {
	if m.tun.lendWindow > 0 {
		return m.tun.lendWindow
	}
	return lendWindowDefault
}

// lendOn reports whether this daemon lends shares.
func (m *manager) lendOn() bool {
	return effectiveCPUCap(m.opts.CPUCap) == "share" && !m.opts.ShareNoLend
}
