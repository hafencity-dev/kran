package estimate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"path"
	"sort"
	"strings"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The repo-family tier sits between a fingerprint's own history and the
// static family defaults: what jobs of one command family in one repo
// really used. Agents rarely repeat a command exactly (another package
// list, another -run regex), so most fingerprints have no history, while
// "go test in this repo" has plenty.
const (
	groupKV = "estimate.repo_family.v1"
	// groupWindow is how many recent runs a group keeps; groupMax how many
	// groups are kept (least recently updated dropped). Together they bound
	// the KV value to well under 100 KB.
	groupWindow = 24
	groupMax    = 64
	// groupMinRuns runs are needed before a quantity replaces the static
	// default; the default stays in the blend worth groupPriorWeight runs.
	groupMinRuns     = 3
	groupPriorWeight = 2.0
	// For memory the default is worth more runs: undersizing memory kills
	// a job (its cap), oversizing only delays the next one.
	memPriorWeight = 5.0
	// Memory: a high quantile of the peaks plus headroom, and at least
	// memOfMax of the largest peak in the window: the job's cap is twice
	// the estimate (SPEC §6.8), so every peak seen stays 20% under it.
	memHeadroom = 1.25
	memOfMax    = 0.6
	minGroupMem = 256 << 20
	// A command without runs of its own is booked at what its family's
	// runs in the repository typically needed: the median peak of the
	// window × typicalHeadroom. A family is a coarse bucket of different
	// commands: its high mark is one outlier (a docs build among wrapped
	// scripts) and sized every new command after it. A first run that needs
	// more still has its cap, twice its booking and at least 8 GiB (SPEC
	// §6.8, proto.DefaultMemCap); backtested on first runs, the median ×
	// 1.5 booked 1.1 to 1.3 times their mean peak where the high-mark rule
	// booked 2.6 to 3.8 times, and kept the share of first runs above that
	// cap within 0.04 to 0.41 % (it was 0 to 0.25 %).
	typicalHeadroom = 1.5
	// A failed run longer than failedHangFactor × the group's usual
	// duration hung or hit a timeout: it teaches memory only.
	failedHangFactor = 4.0
	// CPU: the typical average core use plus headroom, at most a little
	// above the most any run used. CPU is shared, not exhausted: a job that
	// gets less runs slower but does not fail. Container jobs run under a
	// --cpus cap, though: a run that used most of its cap may have wanted
	// more, so it counts as cpuCappedGrowth × its use.
	cpuHeadroom     = 1.5
	cpuOfMax        = 1.2
	cpuCappedShare  = 0.85
	cpuCappedGrowth = 1.5
	minGroupCPUs    = 0.5
	// Runs shorter than this say little about CPU use (process start-up).
	minCPUWall = 1.0
)

// groupRun is one observed run, stored compactly.
type groupRun struct {
	// W is the wall time in origin seconds; 0 when the run is not
	// representative of the duration (failed early).
	W float64 `json:"w,omitempty"`
	// C is the average number of cores used; 0 when unknown.
	C float64 `json:"c,omitempty"`
	// Capped: C was bound by the job's CPU cap.
	Capped bool  `json:"k,omitempty"`
	M      int64 `json:"m,omitempty"` // peak memory
	// A is the run's memory by age (proto.Usage.MemByAge) in MiB: one
	// entry per age bucket it lived into. Only runs that ran to their end
	// (succeeded or failed) keep one: a canceled run's curve stops early.
	A []int32 `json:"a,omitempty"`
}

type group struct {
	Family string     `json:"f"`
	Runs   []groupRun `json:"r"` // oldest first, ≤ groupWindow
	Seq    uint64     `json:"s"` // update order, for eviction
}

// groupID keys the tier by repo and family variant. Hashed: repo IDs of
// non-git directories contain paths.
func groupID(repo, variant string) string {
	if repo == "" || variant == "" {
		return ""
	}
	h := sha256.Sum256([]byte(repo + "\x00" + variant))
	return hex.EncodeToString(h[:8])
}

// variantOf refines the family where one flag changes the resource profile
// by a large factor: the race detector multiplies memory and time, and a
// `go test -run` filter usually runs a few tests of a package that takes
// far longer in full (agents write a new filter each time, so these rarely
// have a learned fingerprint of their own).
func variantOf(fam string, words []string) string {
	if fam == "other" {
		if h := wrapperHead(words); h != "" {
			return "other:" + h
		}
		return "other"
	}
	v := fam
	if fam == "go-test" || fam == "go-build" {
		if hasFlag(words, "-race") {
			v += "+race"
		}
		if fam == "go-test" && hasFlag(words, "-run") {
			v += runVariant
		}
	}
	return v
}

// wrapperHead names what a command kran does not know runs, for its repo
// tier (SPEC §6.6): the first command of the line that is not a cd, an
// export or a variable assignment, as the base name of its program, and,
// for a program that runs a script or a target (an interpreter, make, a
// package manager), the base name of that. "cd x && bash scripts/check.sh
// -v" → "bash check.sh"; "./run.sh a b" → "run.sh"; "make lint" → "make
// lint". "" when there is none.
func wrapperHead(words []string) string {
	var cmds [][]string
	var cur []string
	for _, w := range words {
		switch w {
		case "&&", "||", ";", "|", "&":
			cmds, cur = append(cmds, cur), nil
			continue
		}
		if t, ok := strings.CutSuffix(w, ";"); ok { // "X=1;"
			cmds, cur = append(cmds, append(cur, t)), nil
			continue
		}
		cur = append(cur, w)
	}
	cmds = append(cmds, cur)
	for _, c := range cmds {
		for len(c) > 0 && strings.Contains(c[0], "=") && !strings.HasPrefix(c[0], "-") {
			c = c[1:] // VAR=value before the program
		}
		if len(c) == 0 {
			continue
		}
		switch c[0] {
		case "cd", "export", "env", "set", "source", ".":
			continue
		}
		prog := path.Base(c[0])
		if len(c) > 1 && runsAScript[prog] && !strings.HasPrefix(c[1], "-") {
			return prog + " " + path.Base(c[1])
		}
		return prog
	}
	return ""
}

// runsAScript are programs whose first argument names what they run.
var runsAScript = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "python": true, "python3": true,
	"node": true, "ruby": true, "perl": true, "make": true, "just": true, "task": true,
	"npm": true, "pnpm": true, "yarn": true, "bun": true, "npx": true, "uv": true, "poetry": true,
}

// runVariant marks filtered test runs; until a repo has enough of them,
// they use the unfiltered group.
const runVariant = "+run"

// groupEst is what a group says, per quantity (zero = not enough runs).
type groupEst struct {
	runs     int
	duration float64
	cpus     float64
	mem      int64
	// memRuns are the runs with a peak; maxMem the largest of them;
	// learnedMem the learned need they give (SPEC §6.3): the command tier's
	// rule, p90 from ten runs × memHeadroom, at least memOfMax × the
	// largest, without the family default blended in.
	memRuns    int
	maxMem     int64
	learnedMem int64
	// memCurve is the group's use curve by age (proto.Estimate.MemCurve).
	memCurve []int64
	// memTypical is what a command of the group without runs of its own
	// is booked at (typicalHeadroom): the median peak × 1.5, the family
	// default blended in raising only. mem stays the prior a command's own
	// runs are blended with.
	memTypical int64
}

// estimate blends the group's measurements with the static default d.
func (g *group) estimate(d familyDefault) groupEst {
	var ge groupEst
	if g == nil {
		return ge
	}
	ge.runs = len(g.Runs)
	for _, r := range g.Runs {
		if r.M > 0 {
			ge.memRuns++
			ge.maxMem = max(ge.maxMem, r.M)
		}
	}
	var durs, cpus []float64
	var mems []int64
	for _, r := range g.Runs {
		if r.W > 0 {
			durs = append(durs, r.W)
		}
		if r.C > 0 {
			c := r.C
			if r.Capped {
				c *= cpuCappedGrowth
			}
			cpus = append(cpus, c)
		}
		if r.M > 0 {
			mems = append(mems, r.M)
		}
	}
	if n := len(durs); n >= groupMinRuns {
		ge.duration = blendLog(robustMean(durs), d.Duration, n, groupPriorWeight)
	}
	if n := len(cpus); n >= groupMinRuns {
		c := math.Min(robustMean(cpus)*cpuHeadroom, quantile(cpus, 1)*cpuOfMax)
		ge.cpus = math.Max(minGroupCPUs, blendLog(c, d.CPUs, n, groupPriorWeight))
	}
	if n := len(mems); n >= groupMinRuns {
		f := make([]float64, n)
		for i, m := range mems {
			f[i] = float64(m)
		}
		// Few runs: the largest seen (safe while little is known); from
		// ten runs p90, so one outlier does not set the allocation, though
		// the floor keeps it under the cap.
		top := quantile(f, 1)
		q := top
		if n >= 10 {
			q = quantile(f, 0.9)
		}
		learned := math.Max(q*memHeadroom, top*memOfMax)
		ge.learnedMem = int64(learned)
		// Blending only ever raises it: memory must not be undersized.
		m := math.Max(learned, blendLog(learned, float64(d.Mem), n, memPriorWeight))
		ge.mem = max(minGroupMem, int64(m))
		t := quantile(f, 0.5) * typicalHeadroom
		ge.memTypical = max(minGroupMem, int64(math.Max(t, blendLog(t, float64(d.Mem), n, memPriorWeight))))
	}
	ge.memCurve = memCurve(g.Runs)
	return ge
}

const mib = 1 << 20

// MemCurveMinRuns is how many runs with a curve the group needs at an age
// bucket before its curve says anything there (proto.Estimate.MemCurve).
const MemCurveMinRuns = 10

// memCurve is the group's use curve (SPEC §6.3, by age): for each age
// bucket, over the runs that lived into it, p90 of the most each used from
// there to its end, × memHeadroom. It ends at the first bucket fewer than
// MemCurveMinRuns runs reached (proto.MemCurveAt carries its last entry
// beyond); nil when bucket 0 has fewer.
func memCurve(runs []groupRun) []int64 {
	var curve []int64
	for b := 0; b <= len(proto.MemAgeEdges); b++ {
		var rest []float64
		for _, r := range runs {
			if len(r.A) <= b {
				continue
			}
			m := int32(0)
			for _, v := range r.A[b:] {
				m = max(m, v)
			}
			rest = append(rest, float64(m)*float64(mib))
		}
		if len(rest) < MemCurveMinRuns {
			break
		}
		curve = append(curve, max(minGroupMem, int64(quantile(rest, 0.9)*memHeadroom)))
	}
	return curve
}

// curveMiB is a usage curve in MiB, rounded up (groupRun.A).
func curveMiB(c []int64) []int32 {
	if len(c) == 0 {
		return nil
	}
	out := make([]int32, len(c))
	for i, v := range c {
		out[i] = int32((v + mib - 1) / mib)
	}
	return out
}

// blendLog mixes a learned value from n runs with a prior worth k runs, in
// log space.
func blendLog(learned, prior float64, n int, k float64) float64 {
	if prior <= 0 {
		return learned
	}
	if learned <= 0 {
		return prior
	}
	w := float64(n) / (float64(n) + k)
	return math.Exp(w*math.Log(learned) + (1-w)*math.Log(prior))
}

// robustMean is the mean with the outer 10% on each side clamped to the
// p10/p90 values (the median below five values): a canceled-looking
// 25-minute run or a cached 0.1 s run moves it only a little.
func robustMean(v []float64) float64 {
	if len(v) < 5 {
		return quantile(v, 0.5)
	}
	lo, hi := quantile(v, 0.1), quantile(v, 0.9)
	t := 0.0
	for _, x := range v {
		t += math.Min(hi, math.Max(lo, x))
	}
	return t / float64(len(v))
}

// quantile is the nearest-rank p-quantile (p in (0,1]) of v.
func quantile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	idx := int(math.Ceil(p*float64(len(s)))) - 1
	return s[min(len(s)-1, max(0, idx))]
}

// addGroupRunLocked records r in group id. Callers hold e.mu.
func (e *estimator) addGroupRunLocked(id, variant string, r groupRun) {
	if id == "" || r.W <= 0 && r.C <= 0 && r.M <= 0 {
		return
	}
	g := e.groups[id]
	if g == nil {
		if len(e.groups) >= groupMax {
			e.evictGroupLocked()
		}
		g = &group{Family: variant}
		e.groups[id] = g
	}
	g.Runs = append(g.Runs, r)
	if len(g.Runs) > groupWindow {
		g.Runs = append([]groupRun(nil), g.Runs[len(g.Runs)-groupWindow:]...)
	}
	e.groupSeq++
	g.Seq = e.groupSeq
	e.groupsDirty = true
}

func (e *estimator) evictGroupLocked() {
	var oldest string
	var at uint64 = math.MaxUint64
	for k, g := range e.groups {
		if g.Seq < at || g.Seq == at && k < oldest {
			oldest, at = k, g.Seq
		}
	}
	delete(e.groups, oldest)
}

// saveGroups persists the tier when it changed.
func (e *estimator) saveGroups(ctx context.Context) {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.Lock()
	var b []byte
	var err error
	if e.groupsDirty {
		e.groupsDirty = false
		b, err = json.Marshal(e.groups)
	}
	e.mu.Unlock()
	if err != nil || b == nil {
		return
	}
	if err := e.st.Set(ctx, groupKV, string(b)); err != nil {
		e.opts.Logf("estimate: save repo-family history: %v", err)
	}
}

func (e *estimator) loadGroups() {
	if e.st == nil {
		return
	}
	ctx, cancel := storeCtx()
	defer cancel()
	v, ok, err := e.st.Get(ctx, groupKV)
	if err != nil || !ok {
		return
	}
	var m map[string]*group
	if json.Unmarshal([]byte(v), &m) != nil {
		e.opts.Logf("estimate: ignoring unreadable repo-family history")
		return
	}
	for k, g := range m {
		if g == nil || len(g.Runs) == 0 {
			delete(m, k)
			continue
		}
		if len(g.Runs) > groupWindow {
			g.Runs = g.Runs[len(g.Runs)-groupWindow:]
		}
		e.groupSeq = max(e.groupSeq, g.Seq)
	}
	e.groups = m
	for len(e.groups) > groupMax {
		e.evictGroupLocked()
	}
}
