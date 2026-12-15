package estimate

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/store"
)

// Learning parameters.
const (
	// window is how many recent runs per fingerprint feed the estimate.
	window = 20
	// alpha is the EWMA weight of the newest run.
	alpha = 0.3
	// priorWeight is how many runs the prior is worth when blending a
	// learned speed ratio with it.
	priorWeight = 2.0
	minSpeed    = 0.2
	maxSpeed    = 5.0
	minCPUs     = 0.1
	minMem      = 64 << 20
	cacheSize   = 2048
	// familySpeedKey persists per-(family, node) speed ratios in the store KV.
	familySpeedKey = "estimate.family_speed.v1"
)

// Options configure an estimator beyond New.
type Options struct {
	// Self is this node's name: the origin of every job this estimator
	// observes. Empty = taken from observed jobs' Origin.
	Self string
	// Score returns a node's SingleCoreScore (0 when unknown); it is the
	// speed prior before any run of a job was measured on that node.
	Score func(node string) float64
	Logf  func(format string, args ...any)
	// Now is the clock of the careful time after a lending end (curve.go);
	// nil: time.Now.
	Now func() time.Time
	// FlushInterval coalesces estimator KV snapshot writes (family speeds,
	// repo-family groups, and memory curves) into a single batched transaction
	// at most once per interval. Zero flushes immediately on every Observe
	// (still batched in one transaction). Call Flush() on shutdown when > 0.
	FlushInterval time.Duration
}

// NewWithOptions is New with node-aware priors. st may be nil (estimates are
// then kept in memory only).
func NewWithOptions(st store.Store, opts Options) Estimator {
	e := &estimator{st: st, opts: opts, cache: map[string]*fpEntry{}, famSpeed: map[string]map[string]*ewma{},
		groups: map[string]*group{}, curves: map[string]*curveGroup{}}
	if e.opts.Logf == nil {
		e.opts.Logf = func(string, ...any) {}
	}
	e.loadFamilySpeed()
	e.loadGroups()
	e.loadCurves()
	return e
}

func newEstimator(st store.Store) Estimator { return NewWithOptions(st, Options{}) }

type estimator struct {
	st   store.Store
	opts Options

	mu sync.Mutex
	// saveMu orders KV writes of the repo-family tier: the last write
	// holds the newest state.
	saveMu sync.Mutex
	cache  map[string]*fpEntry
	tick   uint64 // LRU clock
	// famSpeed[family][node] is the duration ratio node/origin learned
	// across all fingerprints of a family: a better prior for a new
	// fingerprint than the CPU benchmark.
	famSpeed   map[string]map[string]*ewma
	speedDirty bool
	self       string
	// groups is the repo-family tier (group.go), keyed by groupID.
	groups      map[string]*group
	groupSeq    uint64
	groupsDirty bool
	// curves are the use curves by age (curve.go), keyed by curveIDOf.
	curves      map[string]*curveGroup
	curveSeq    uint64
	curvesDirty bool
	// flushTimer + flushWG + obsWG + closed provide a shutdown barrier:
	// every obsWG/flushWG Add(1) runs under e.mu only when !e.closed, so
	// Close() sets closed=true under e.mu before waiting, eliminating any
	// WaitGroup misuse panic or post-Close store writes.
	flushTimer *time.Timer
	flushWG    sync.WaitGroup
	obsWG      sync.WaitGroup
	closed     bool
	closeDone  chan struct{}
}

func (e *estimator) now() time.Time {
	if e.opts.Now != nil {
		return e.opts.Now()
	}
	return time.Now()
}

type fpEntry struct {
	samples []store.Sample // newest first, ≤ window
	family  string         // from the last Estimate/Observe; prior lookup before any sample
	used    uint64
}

type ewma struct {
	V float64 `json:"v"`
	N int     `json:"n"`
}

func (w *ewma) add(x float64) {
	if w.N == 0 {
		w.V = x
	} else {
		w.V = alpha*x + (1-alpha)*w.V
	}
	if w.N < window {
		w.N++
	}
}

func (e *estimator) Family(argv []string) string            { return family(argv) }
func (e *estimator) Fingerprint(spec *proto.JobSpec) string { return fingerprint(spec) }

func (e *estimator) selfName() string {
	if e.opts.Self != "" {
		return e.opts.Self
	}
	return e.self
}

func storeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// entry returns the cached samples of fp, loading them from the store.
// Callers hold e.mu.
func (e *estimator) entry(fp string) *fpEntry {
	e.tick++
	if en, ok := e.cache[fp]; ok {
		en.used = e.tick
		return en
	}
	en := &fpEntry{used: e.tick}
	if e.st != nil && !e.closed && fp != "" {
		ctx, cancel := storeCtx()
		s, err := e.st.Samples(ctx, fp, window)
		cancel()
		if err != nil {
			e.opts.Logf("estimate: load samples: %v", err)
		}
		en.samples = s
	}
	if len(e.cache) >= cacheSize {
		e.evict()
	}
	e.cache[fp] = en
	return en
}

func (e *estimator) evict() {
	var oldest string
	var at uint64 = math.MaxUint64
	for k, v := range e.cache {
		if v.used < at {
			oldest, at = k, v.used
		}
	}
	delete(e.cache, oldest)
}

// Estimate: explicit requirements win for what they set (cpu, mem); every
// other quantity comes from the most specific history that has it: this
// fingerprint's runs, then the family's runs in this repo, then the
// command family's defaults scaled to nodeCPUs.
func (e *estimator) Estimate(spec *proto.JobSpec, fp string, nodeCPUs int) proto.Estimate {
	fam, words := specFamily(spec)
	est := e.familyEstimate(spec, fam, nodeCPUs)
	prior := familyDefault{CPUs: est.CPUs, Mem: est.Mem, Duration: est.Duration}
	durSource := est.Source

	if fp == "" {
		fp = fingerprint(spec)
	}
	variant := variantOf(fam, words)
	e.mu.Lock()
	en := e.entry(fp)
	en.family = fam
	learned := e.learn(en.samples, fam)
	ge := e.groups[e.groupIDOf(spec, fam, variant)].estimate(prior)
	if base, ok := strings.CutSuffix(variant, runVariant); ok && ge.duration == 0 && ge.cpus == 0 && ge.mem == 0 {
		// Too few filtered runs yet: the package's unfiltered runs say more
		// than the static default.
		variant, ge = base, e.groups[e.groupIDOf(spec, fam, base)].estimate(prior)
	}
	others := false
	if fam == "other" && variant != "other" && ge.duration == 0 && ge.cpus == 0 && ge.mem == 0 {
		// A wrapper without runs of its own yet starts from what this
		// repository's other wrappers needed, not from the constant. That
		// is no measurement of this command: it never caps a flag.
		variant, ge = "other", e.groups[e.groupIDOf(spec, fam, "other")].estimate(prior)
		others = true
	}
	e.mu.Unlock()

	capCPUs := func(c float64) float64 {
		if nodeCPUs > 0 && c > float64(nodeCPUs) {
			return float64(nodeCPUs)
		}
		return c
	}
	// What was measured for this job, CPUs and memory each: a flag is a
	// ceiling over it (SPEC §6.6, measure, do not declare).
	measuredCPU, measuredMem := false, false
	if ge.duration > 0 || ge.cpus > 0 || ge.mem > 0 {
		measuredCPU, measuredMem = ge.cpus > 0 && !others, ge.mem > 0 && !others
		est.Source = "repo:" + variant
		est.RepoSamples = ge.runs
		if ge.duration > 0 {
			est.Duration = ge.duration
			durSource = est.Source
		}
		if ge.cpus > 0 {
			est.CPUs = capCPUs(ge.cpus)
		}
		if ge.mem > 0 {
			est.Mem, est.Typical = ge.memTypical, true
		}
	}
	// A command's own runs are blended with its family's figure as before
	// (ge.mem): only a command without runs of its own is booked at what
	// its family typically needed.
	ownPrior := est.Mem
	if ge.mem > 0 {
		ownPrior = ge.mem
	}
	if learned.samples > 0 {
		est.Samples = learned.samples
		est.Source = "learned"
		if learned.haveRun {
			est.Duration = learned.duration
			durSource = "learned"
			est.CPUs = capCPUs(learned.cpus)
			measuredCPU = true
		}
		if m := learnedMem(learned.peaks, ownPrior); m > 0 {
			est.Mem, est.Typical = m, false
			measuredMem = true
		}
	}
	est.DurationSource = durSource
	// What kran has learned this command needs (SPEC §6.3, lending): its
	// own runs, else its family in this repository, by the same rule (the
	// family's high mark over 24 different commands booked 3.2 times their
	// peaks). The repository's other wrappers as a whole are no word about
	// this wrapper (SPEC §6.6): they give it no learned need.
	switch {
	case len(learned.peaks) >= learnedMemRuns:
		est.LearnedMem, est.LearnedRuns = learnedMem(learned.peaks, 0), len(learned.peaks)
	case ge.memRuns >= learnedFamilyRuns && !others:
		est.LearnedMem, est.LearnedRuns = ge.learnedMem, ge.memRuns
	}
	ownNeed := int64(0)
	if len(learned.peaks) >= learnedMemRuns {
		ownNeed = learnedMem(learned.peaks, 0)
	}

	// A caller's --cpus/--mem (or a rule's) caps what was measured; with
	// nothing measured it is the booking, as before.
	flag := "flag"
	if spec.Labels[LabelReqSource] == "rule" {
		flag = "rule"
	}
	if spec.Req.Firm {
		// The caller knows better than the history: the flag is booked.
		measuredCPU, measuredMem = false, false
		flag += ", firm"
	}
	explicit, capped := false, false
	if spec.Req.CPUs > 0 {
		explicit = true
		if measuredCPU {
			est.CPUs, capped = math.Min(est.CPUs, spec.Req.CPUs), true
		} else {
			est.CPUs = spec.Req.CPUs
		}
	}
	if spec.Req.Mem > 0 {
		// A caller's --mem is the cap's basis: the cap is never below it.
		est.Typical = false
		explicit = true
		if measuredMem {
			est.Mem, capped = min(est.Mem, spec.Req.Mem), true
		} else {
			est.Mem = spec.Req.Mem
		}
	}
	switch {
	case capped:
		est.Source += ", capped by " + flag
	case explicit:
		est.Source = flag
	}
	est.CPUs = math.Max(minCPUs, roundTo(est.CPUs, 0.1))
	if est.Mem < minMem {
		est.Mem = minMem
	}
	// What the command's curve family still used from each age on (SPEC
	// §6.3, by age; curve.go). A command whose own runs (3 or more) needed
	// more than the curve's start starts from its own need: the curve is
	// scaled up to it. The family's own high mark does not scale it: that
	// is what the curve replaces. A wrapper without runs of its own gets
	// none from the repository's other wrappers.
	if !others {
		e.mu.Lock()
		c := e.memCurveLocked(curveIDOf(spec, est.CPUs))
		e.mu.Unlock()
		if len(c) > 0 {
			est.MemCurve = scaleCurve(c, ownNeed)
		}
	}
	est.ResultOnly = resultOnly(spec)
	return est
}

// specFamily returns the job's family and the words it was derived from.
func specFamily(spec *proto.JobSpec) (string, []string) {
	if spec.Shell != "" {
		return shellFamily(spec.Shell), shellWords(spec.Shell)
	}
	return family(spec.Argv), spec.Argv
}

// groupIDOf is the repo-family group of a job; "" for the catch-all
// family, whose members have nothing in common.
func (e *estimator) groupIDOf(spec *proto.JobSpec, fam, variant string) string {
	return groupID(spec.Workspace.RepoID, variant)
}

// LabelReqSource is the job label the CLI sets to "rule" when Req.CPUs/Mem
// came from a .kran.toml rule rather than a flag (only changes Source).
const LabelReqSource = "kran.req_source"

func (e *estimator) familyEstimate(spec *proto.JobSpec, fam string, nodeCPUs int) proto.Estimate {
	d, ok := families[fam]
	if !ok {
		d = families["other"]
	}
	cpus := d.CPUs
	mem := d.Mem
	words := spec.Argv
	if spec.Shell != "" {
		words = shellWords(spec.Shell)
	}
	switch fam {
	case "make":
		if n := makeJobs(words); n > 0 {
			cpus = float64(n)
		}
	case "go-test":
		if hasFlag(words, "-race") {
			// The race detector multiplies memory use.
			mem = mem * 3 / 2
		}
	case "other":
		if spec.Req.GPU {
			// GPU jobs load models into (often unified) memory.
			cpus, mem = 2, 8*gib
		}
	}
	if nodeCPUs > 0 && cpus > float64(nodeCPUs) {
		cpus = float64(nodeCPUs)
	}
	return proto.Estimate{CPUs: cpus, Mem: mem, Duration: d.Duration, Source: "family:" + fam}
}

type learned struct {
	samples  int
	haveRun  bool // at least one complete run (wall time known)
	duration float64
	cpus     float64
	peaks    []int64 // peak memory of the runs that taught it, oldest first
}

// learn derives the estimate from samples (newest first). Callers hold e.mu.
func (e *estimator) learn(samples []store.Sample, fam string) learned {
	var l learned
	if len(samples) == 0 {
		return l
	}
	l.samples = len(samples)
	var dur, cpu ewma
	var mems []int64
	for i := len(samples) - 1; i >= 0; i-- { // oldest → newest
		s := samples[i]
		if s.PeakMem > 0 {
			mems = append(mems, s.PeakMem)
		}
		if s.WallSeconds <= 0 {
			continue
		}
		sp := e.speedLocked(s.Fingerprint, s.Node, samples, fam)
		dur.add(s.WallSeconds / sp)
		if s.CPUSeconds > 0 {
			cpu.add(s.CPUSeconds / s.WallSeconds)
		}
	}
	if dur.N > 0 {
		l.haveRun = true
		l.duration = dur.V
		l.cpus = cpu.V
		if cpu.N == 0 {
			l.cpus = families["other"].CPUs
		}
	}
	l.peaks = mems
	return l
}

// The runs behind a learned need (Estimate.LearnedMem): a command's own,
// or its family's in its repository, where one run says less about the
// next.
const (
	learnedMemRuns    = 3
	learnedFamilyRuns = 10
)

// learnedMem is the memory estimate from a fingerprint's own peaks, by the
// repo-family rule (group.go, SPEC §6.6): the largest peak, p90 from ten
// runs, with headroom, and at least memOfMax of the largest; the estimate
// it replaces (prior: the repo family's, else the family default) is
// blended in, raising only, with stepped prior weights (3 runs for n < 3,
// 1.5 runs for 3 <= n < 6, 0 for n >= 6). A p90 without
// headroom booked a job a little short in one run of ten; one tiny run
// booked a large job with almost nothing. 0 without peaks.
func learnedMem(peaks []int64, prior int64) int64 {
	n := len(peaks)
	if n == 0 {
		return 0
	}
	f := make([]float64, n)
	for i, m := range peaks {
		f[i] = float64(m)
	}
	top := quantile(f, 1)
	q := top
	if n >= 10 {
		q = float64(p90(peaks))
	}
	learned := math.Max(q*memHeadroom, top*memOfMax)
	// Fade out the static/family prior once enough real runs exist (n >= 6) so
	// lightweight commands are not permanently pulled up toward 4-6 GiB defaults.
	if n >= 6 || prior <= 0 {
		return int64(learned)
	}
	w := 3.0
	if n >= learnedMemRuns {
		w = 1.5
	}
	m := math.Max(learned, blendLog(learned, float64(prior), n, w))
	return int64(m)
}

// scaleCurve is curve, raised by the factor that lifts its first entry to
// need where need is more (a command heavier than its family).
func scaleCurve(curve []int64, need int64) []int64 {
	out := append([]int64(nil), curve...)
	if len(out) == 0 || need <= out[0] {
		return out
	}
	k := float64(need) / float64(out[0])
	for i := range out {
		out[i] = int64(float64(out[i]) * k)
	}
	return out
}

func p90(v []int64) int64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]int64(nil), v...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	idx := int(math.Ceil(0.9*float64(len(s)))) - 1
	return s[idx]
}

func roundTo(x, step float64) float64 { return math.Round(x/step) * step }

// Speed is the expected duration on node relative to the origin (self) for
// this fingerprint: learned per (fingerprint, node), blended with a prior
// (family-wide ratio for the node, else the single-core benchmark ratio).
func (e *estimator) Speed(fp, node string) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if node == "" || node == e.selfName() {
		return 1
	}
	en := e.entry(fp)
	fam := en.family
	if fam == "" && len(en.samples) > 0 {
		fam = en.samples[0].Family
	}
	return e.speedLocked(fp, node, en.samples, fam)
}

func (e *estimator) speedLocked(fp, node string, samples []store.Sample, fam string) float64 {
	self := e.selfName()
	if self == "" && len(samples) > 0 {
		self = samples[0].Origin
	}
	if node == self || node == "" {
		return 1
	}
	prior := e.priorLocked(fam, node, self)
	var onNode, onSelf ewma
	for i := len(samples) - 1; i >= 0; i-- {
		s := samples[i]
		if s.WallSeconds <= 0 {
			continue
		}
		switch s.Node {
		case node:
			onNode.add(s.WallSeconds)
		case self, "":
			onSelf.add(s.WallSeconds)
		}
	}
	if onNode.N == 0 || onSelf.N == 0 {
		return prior
	}
	ratio := clampSpeed(onNode.V / onSelf.V)
	w := float64(onNode.N) / (float64(onNode.N) + priorWeight)
	return clampSpeed(math.Exp(w*math.Log(ratio) + (1-w)*math.Log(prior)))
}

func (e *estimator) priorLocked(fam, node, self string) float64 {
	if fam != "" {
		if r := e.famSpeed[fam][node]; r != nil && r.N > 0 {
			return clampSpeed(r.V)
		}
	}
	if e.opts.Score != nil && self != "" {
		sn, ss := e.opts.Score(node), e.opts.Score(self)
		if sn > 0 && ss > 0 {
			// Higher score = faster = shorter duration.
			return clampSpeed(ss / sn)
		}
	}
	return 1
}

func clampSpeed(x float64) float64 {
	if math.IsNaN(x) || x <= 0 {
		return 1
	}
	return math.Min(maxSpeed, math.Max(minSpeed, x))
}

// Observe records a finished job. Successful runs teach duration, CPU and
// memory; failed runs teach memory (an OOM kill must raise the next
// estimate) and duration only when they ran about as long as usual;
// canceled/lost runs only memory.
func (e *estimator) Observe(job *proto.Job) {
	if job == nil || !job.State.Terminal() {
		return
	}
	u := job.Usage
	if u.WallSeconds <= 0 && u.PeakMem <= 0 {
		return
	}
	fp := job.Fingerprint
	if fp == "" {
		fp = fingerprint(&job.Spec)
	}
	node := job.Node
	if job.Local || node == "" {
		node = job.Origin
	}
	fam, words := specFamily(&job.Spec)
	variant := variantOf(fam, words)
	gid := e.groupIDOf(&job.Spec, fam, variant)
	pd := e.familyEstimate(&job.Spec, fam, 0)
	prior := familyDefault{CPUs: pd.CPUs, Mem: pd.Mem, Duration: pd.Duration}
	s := store.Sample{
		Fingerprint: fp, Node: node, Origin: job.Origin, Family: fam,
		CPUSeconds: u.CPUSeconds, PeakMem: u.PeakMem, WallSeconds: u.WallSeconds,
		At: job.EndedAt,
	}
	if s.At.IsZero() {
		s.At = time.Now()
	}

	e.mu.Lock()
	if e.opts.Self == "" && job.Origin != "" {
		e.self = job.Origin
	}
	en := e.entry(fp)
	en.family = fam
	sp := e.speedLocked(fp, node, en.samples, fam)
	switch job.State {
	case proto.JobSucceeded:
	case proto.JobFailed:
		// A run that failed about as late as a run usually takes (a
		// failing test in a full suite) teaches duration like a success;
		// one that failed early (does not compile, OOM kill) only memory.
		// "Usually" is the best estimate there is: this fingerprint's
		// runs, else its family's in this repo, else the static default.
		expected := prior.Duration
		if l := e.learn(en.samples, fam); l.haveRun {
			expected = l.duration
		} else if ge := e.groups[gid].estimate(prior); ge.duration > 0 {
			expected = ge.duration
		}
		if u.WallSeconds < 0.5*expected*sp {
			s.CPUSeconds, s.WallSeconds = 0, 0
		}
	default:
		s.CPUSeconds, s.WallSeconds = 0, 0
	}
	if s.WallSeconds <= 0 && s.PeakMem <= 0 {
		e.mu.Unlock()
		return
	}
	gr := groupRun{M: s.PeakMem}
	if job.State == proto.JobSucceeded || job.State == proto.JobFailed {
		// Only a run that ran to its end has a curve: a canceled one
		// stops early, an evicted attempt is no finished run.
		e.addCurveRunLocked(curveIDOf(&job.Spec, jobCPUs(job)), curveMiB(u.MemByAge))
	}
	wall, cpuSec := s.WallSeconds, s.CPUSeconds
	if job.State == proto.JobFailed {
		// A failed run far longer than the family's usual hung or hit a
		// timeout. It stays in this fingerprint's history (the job may
		// just be slow) but does not speak for the family.
		if ge := e.groups[gid].estimate(prior); ge.duration > 0 && wall > failedHangFactor*ge.duration*sp {
			wall, cpuSec = 0, 0
		}
	}
	if wall > 0 {
		gr.W = wall / sp // origin-equivalent seconds
		if cpuSec > 0 && wall >= minCPUWall {
			gr.C = cpuSec / wall
			gr.Capped = cpuRunCapped(job, gr.C)
		}
	}
	e.addGroupRunLocked(gid, variant, gr)
	if fam == "other" && variant != "other" {
		// Every wrapper's run also speaks for the repository's wrappers
		// as a whole (the fallback of a wrapper new here).
		e.addGroupRunLocked(e.groupIDOf(&job.Spec, fam, "other"), "other", gr)
	}
	e.updateFamilySpeedLocked(s, en.samples)
	en.samples = append([]store.Sample{s}, en.samples...)
	if len(en.samples) > window {
		en.samples = en.samples[:window]
	}
	canPersist := e.st != nil && !e.closed
	if canPersist {
		e.obsWG.Add(1)
	}
	e.mu.Unlock()

	if canPersist {
		defer e.obsWG.Done()
		ctx, cancel := storeCtx()
		defer cancel()
		if err := e.st.AddSample(ctx, s); err != nil {
			e.opts.Logf("estimate: record sample for %s: %v", fp, err)
		}
		if e.opts.FlushInterval > 0 {
			e.scheduleFlush()
		} else {
			e.flushKV(ctx)
		}
	}
}

type kvBatcher interface {
	SetMany(ctx context.Context, pairs map[string]string) error
}

// scheduleFlushLocked arms a single coalescing timer to persist dirty KV
// snapshots. Callers hold e.mu.
func (e *estimator) scheduleFlushLocked() {
	if e.closed || e.st == nil || e.opts.FlushInterval <= 0 {
		return
	}
	if e.flushTimer == nil && (e.speedDirty || e.groupsDirty || e.curvesDirty) {
		e.flushWG.Add(1)
		e.flushTimer = time.AfterFunc(e.opts.FlushInterval, func() {
			defer e.flushWG.Done()
			e.mu.Lock()
			e.flushTimer = nil
			if e.closed {
				e.mu.Unlock()
				return
			}
			e.mu.Unlock()
			ctx, cancel := storeCtx()
			defer cancel()
			e.flushKV(ctx)
		})
	}
}

// scheduleFlush arms a single coalescing timer to persist dirty KV snapshots.
func (e *estimator) scheduleFlush() {
	e.mu.Lock()
	e.scheduleFlushLocked()
	e.mu.Unlock()
}

// Flush cancels any pending coalesced KV timer and writes all dirty estimator
// snapshots immediately (safe to call mid-run; does not close the estimator).
func (e *estimator) Flush() {
	e.mu.Lock()
	t := e.flushTimer
	e.flushTimer = nil
	canFlush := e.st != nil && !e.closed
	if canFlush {
		e.obsWG.Add(1)
	}
	e.mu.Unlock()
	if t != nil && t.Stop() {
		e.flushWG.Done()
	}
	if !canFlush {
		return
	}
	defer e.obsWG.Done()
	ctx, cancel := storeCtx()
	defer cancel()
	e.flushKV(ctx)
}

// Close establishes a shutdown barrier: blocks any new persistence or timer
// registrations, cancels any pending timer, waits for all in-flight
// observations, explicit flushes, and timer callbacks to drain, and performs
// one final KV flush before returning so the caller may safely close the
// underlying store. Concurrent Close callers wait for the first caller's final
// flush to complete.
func (e *estimator) Close() {
	e.mu.Lock()
	if e.closed {
		done := e.closeDone
		e.mu.Unlock()
		<-done
		return
	}
	e.closed = true
	done := make(chan struct{})
	e.closeDone = done
	t := e.flushTimer
	e.flushTimer = nil
	e.mu.Unlock()
	defer close(done)
	if t != nil && t.Stop() {
		e.flushWG.Done()
	}
	e.obsWG.Wait()
	e.flushWG.Wait()
	if e.st == nil {
		return
	}
	ctx, cancel := storeCtx()
	defer cancel()
	e.flushKV(ctx)
}

// flushKV serializes all dirty estimator KV blobs and writes them together in
// a single SQLite transaction when supported.
func (e *estimator) flushKV(ctx context.Context) {
	if e.st == nil {
		return
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()

	pairs := map[string]string{}
	var hadSpeed, hadGroups, hadCurves bool
	e.mu.Lock()
	if e.speedDirty {
		if b, err := json.Marshal(e.famSpeed); err == nil {
			pairs[familySpeedKey] = string(b)
			e.speedDirty = false
			hadSpeed = true
		}
	}
	if e.groupsDirty {
		if b, err := json.Marshal(e.groups); err == nil {
			pairs[groupKV] = string(b)
			e.groupsDirty = false
			hadGroups = true
		}
	}
	if e.curvesDirty {
		if b, err := json.Marshal(e.curves); err == nil {
			pairs[curveKV] = string(b)
			e.curvesDirty = false
			hadCurves = true
		}
	}
	e.mu.Unlock()
	if len(pairs) == 0 {
		return
	}

	var err error
	if b, ok := e.st.(kvBatcher); ok {
		err = b.SetMany(ctx, pairs)
	} else {
		for k, v := range pairs {
			if serr := e.st.Set(ctx, k, v); serr != nil && err == nil {
				err = serr
			}
		}
	}
	if err != nil {
		e.opts.Logf("estimate: save snapshots: %v", err)
		e.mu.Lock()
		if hadSpeed {
			e.speedDirty = true
		}
		if hadGroups {
			e.groupsDirty = true
		}
		if hadCurves {
			e.curvesDirty = true
		}
		// Autonomously retry failed coalesced writes instead of waiting for
		// another observation.
		e.scheduleFlushLocked()
		e.mu.Unlock()
	}
}

// updateFamilySpeedLocked learns how much slower/faster node is than self
// for this family, from a run on node compared with this fingerprint's
// runs on self.
func (e *estimator) updateFamilySpeedLocked(s store.Sample, prev []store.Sample) {
	self := e.selfName()
	if s.WallSeconds <= 0 || s.Node == self || self == "" {
		return
	}
	var onSelf ewma
	for i := len(prev) - 1; i >= 0; i-- {
		if p := prev[i]; p.WallSeconds > 0 && p.Node == self {
			onSelf.add(p.WallSeconds)
		}
	}
	if onSelf.N == 0 {
		return
	}
	m := e.famSpeed[s.Family]
	if m == nil {
		m = map[string]*ewma{}
		e.famSpeed[s.Family] = m
	}
	w := m[s.Node]
	if w == nil {
		w = &ewma{}
		m[s.Node] = w
	}
	w.add(clampSpeed(s.WallSeconds / onSelf.V))
	e.speedDirty = true
}

func (e *estimator) loadFamilySpeed() {
	if e.st == nil {
		return
	}
	ctx, cancel := storeCtx()
	defer cancel()
	v, ok, err := e.st.Get(ctx, familySpeedKey)
	if err != nil || !ok {
		return
	}
	var m map[string]map[string]*ewma
	if json.Unmarshal([]byte(v), &m) == nil && m != nil {
		e.famSpeed = m
	}
}

// cpuRunCapped reports whether a run's CPU use (cores on average) was
// likely bound by a CPU cap: only container jobs run under one (docker
// --cpus at the job's limit, proto.Requirements.LimitsFor; with the
// machine's accept.cpu_cap = "ask"). A run that used most of that limit
// and not more may have wanted more; one that used more than it ran
// without a cap of its own (SPEC §6.8).
func cpuRunCapped(job *proto.Job, used float64) bool {
	if job.Local || job.Runtime != proto.RuntimeContainer {
		return false
	}
	limit := job.Spec.Req.LimitsFor(job.Alloc).CPUs
	return limit >= 1.0 && used >= cpuCappedShare*limit && used <= cpuCappedOver*limit
}
