package estimate

import (
	"context"
	"encoding/json"
	"math"
	"time"

	"github.com/hafencity-dev/kran/internal/store"
)

// How fast the machines are, compared with each other (SPEC §6.6).
//
// A run's time is modelled as ln(wall) = what the command needs + how slow
// the machine is. Each machine has an offset, learned whenever a command
// that ran on one machine runs on another: any two machines teach, not only
// pairs with the origin. Until 2026-12-22 a ratio was learned only against
// the origin's own runs, and on the record 95 % of the jobs sent elsewhere
// were commands the origin never ran: their runs on two peers said nothing
// about either.
//
// One offset per machine is enough: offsets per command family, tried on
// the same record, changed nothing (off by ×1.33 with and without).

// nodeSpeedKey holds the offsets in the store's KV. The key of the ratios to
// the origin (estimate.family_speed.v1) is left unread.
const nodeSpeedKey = "estimate.node_speed.v2"

// speedParams are the weights of the model, chosen by replaying a recorded
// week (TestReplayWeekDurations).
type speedParams struct {
	// prior is how many comparisons the benchmark ratio is worth (nothing
	// where a machine has no benchmark), rate the least weight of a new
	// comparison (so a machine that changes is followed).
	prior, rate float64
	// ownPrior is how many runs of the command on the very machine count as
	// much as its runs everywhere, corrected by the offsets.
	ownPrior float64
	// alpha is the weight of the newest run in a command's level.
	alpha float64
	// clip bounds one comparison (ln): a hung or a cached run says little
	// about the machine.
	clip float64
}

var defaultSpeedParams = speedParams{prior: 2, rate: 0.003, ownPrior: 4, alpha: 0.3, clip: math.Log(4)}

// nodeOffset is one machine's offset: V in ln seconds, from N comparisons
// (0: others were compared with it, at V).
type nodeOffset struct {
	V float64 `json:"v"`
	N int     `json:"n"`
}

// benchOffset is the offset the CPU benchmark suggests for a machine no
// comparison was made with yet: its ratio to the origin, from the origin's
// own offset (0 until it is learned); false without a benchmark of both.
func (e *estimator) benchOffset(node string) (float64, bool) {
	self := e.selfName()
	if node == self {
		return 0, true
	}
	if self == "" || e.opts.Score == nil {
		return 0, false
	}
	sn, ss := e.opts.Score(node), e.opts.Score(self)
	if sn <= 0 || ss <= 0 {
		return 0, false
	}
	from := 0.0
	if o := e.offsets[self]; o != nil {
		from = o.V
	}
	return from + math.Log(clampSpeed(ss/sn)), true // a higher score is a shorter run
}

// offsetLocked is how slow node is, in ln seconds; only differences between
// nodes mean something.
func (e *estimator) offsetLocked(node string) float64 {
	if o := e.offsets[node]; o != nil {
		return o.V
	}
	v, _ := e.benchOffset(node)
	return v
}

// levelLocked is what the command needs on a machine with offset 0, from
// its runs (newest first): an EWMA in ln seconds over those keep accepts.
func (e *estimator) levelLocked(samples []store.Sample, keep func(node string) bool) (level float64, runs int) {
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		if s.WallSeconds <= 0 || keep != nil && !keep(e.nodeOf(s)) {
			continue
		}
		y := math.Log(s.WallSeconds) - e.offsetLocked(e.nodeOf(s))
		if runs == 0 {
			level = y
		} else {
			level += e.sp.alpha * (y - level)
		}
		runs++
	}
	return level, runs
}

// nodeOf is the machine of a sample; an empty one is the origin.
func (e *estimator) nodeOf(s store.Sample) string {
	if s.Node == "" {
		return e.selfName()
	}
	return s.Node
}

// speedLocked is the expected duration on node relative to the origin.
func (e *estimator) speedLocked(node string, samples []store.Sample) float64 {
	self := e.selfName()
	if self == "" && len(samples) > 0 {
		self = samples[0].Origin
	}
	if node == "" || node == self {
		return 1
	}
	d := e.offsetLocked(node) - e.offsetLocked(self)
	// The command's own runs there tell what the offsets cannot: that it
	// is one of those a machine is better or worse at than usual.
	all, n := e.levelLocked(samples, nil)
	on, k := e.levelLocked(samples, func(m string) bool { return m == node })
	if k > 0 && n > k {
		d += (on - all) * float64(k) / (float64(k) + e.sp.ownPrior)
	}
	return clampSpeed(math.Exp(d))
}

// compareLocked teaches the offsets from a run, given the command's earlier
// ones: what it took here against what its runs on other machines say.
func (e *estimator) compareLocked(s store.Sample, prev []store.Sample) {
	node := e.nodeOf(s)
	if s.WallSeconds < minSpeedWall || node == "" {
		return
	}
	level, runs := e.levelLocked(prev, func(m string) bool { return m != node && m != "" })
	if runs == 0 {
		return
	}
	err := math.Log(s.WallSeconds) - e.offsetLocked(node) - level
	err = math.Max(-e.sp.clip, math.Min(e.sp.clip, err))
	// Both sides of a comparison stand from now on: a machine still at its
	// benchmark would otherwise move along with the origin and take the
	// difference with it.
	for _, p := range prev {
		e.fixOffsetLocked(e.nodeOf(p))
	}
	o := e.fixOffsetLocked(node)
	prior := e.sp.prior
	if _, known := e.benchOffset(node); !known {
		prior = 0
	}
	o.N++
	o.V += math.Max(e.sp.rate, 1/(float64(o.N)+prior)) * err
	e.speedDirty = true
}

// fixOffsetLocked is node's offset, starting at its benchmark's.
func (e *estimator) fixOffsetLocked(node string) *nodeOffset {
	o := e.offsets[node]
	if o == nil {
		v, _ := e.benchOffset(node)
		o = &nodeOffset{V: v}
		e.offsets[node] = o
	}
	return o
}

// minSpeedWall: a shorter run is process start-up, not the machine.
const minSpeedWall = 1.0

// loadOffsets restores the offsets; a node that has none yet (the first
// start of a kran with this model) learns them from the runs it has on
// record, so that it does not place by the benchmark for days.
func (e *estimator) loadOffsets() {
	if e.st == nil {
		return
	}
	ctx, cancel := storeCtx()
	defer cancel()
	v, ok, err := e.st.Get(ctx, nodeSpeedKey)
	if err != nil {
		return
	}
	if ok {
		var m map[string]*nodeOffset
		if json.Unmarshal([]byte(v), &m) == nil && m != nil {
			for n, o := range m {
				if o == nil {
					delete(m, n)
				}
			}
			e.offsets = m
		}
		return
	}
	h, ok := e.st.(sampleHistory)
	if !ok {
		return
	}
	bctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	samples, err := h.RecentSamples(bctx, speedHistory)
	if err != nil {
		e.opts.Logf("estimate: compare the machines from the runs on record: %v", err)
		return
	}
	byCommand := map[string][]store.Sample{} // newest first, as fpEntry
	for _, s := range samples {
		prev := byCommand[s.Fingerprint]
		e.compareLocked(s, prev)
		if len(prev) >= window {
			prev = prev[:window-1]
		}
		byCommand[s.Fingerprint] = append([]store.Sample{s}, prev...)
	}
}

// speedHistory is how many of the newest runs on record a first start
// compares the machines from.
const speedHistory = 200000

// sampleHistory is what a store offers for it (oldest first).
type sampleHistory interface {
	RecentSamples(ctx context.Context, limit int) ([]store.Sample, error)
}
