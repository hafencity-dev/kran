package estimate

import (
	"context"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Use curves by age (SPEC §6.3, proto.Estimate.MemCurve) are learned per
// curve family: the repo family variant, the shape of the command's
// arguments and its CPU class. A command line's flags say what kind of
// work it does where kran can see it ("a whole package" and "tests by
// name" are two shapes of one wrapper), and a parallel build uses memory
// by its CPUs. The repo-family tier (group.go) stays as it is: durations,
// CPU use and peaks keep learning across shapes.
const (
	curveKV = "estimate.mem_curve.v1"
	// curveWindow is how many recent runs a curve family keeps; curveMax
	// how many families are kept (least recently updated dropped).
	curveWindow = 24
	curveMax    = 128
	// MemCurveMinRuns is how many runs of the window must have lived into
	// an age bucket for the curve to say anything there: a curve says
	// nothing about an age few runs lived to. Past the first bucket fewer
	// reached the curve ends, and a job older than that is booked by its
	// own peak (scheduler/lend.go).
	MemCurveMinRuns = 10
	// curveCareful is how long a curve family gets no curve after one of
	// its runs was ended for lent memory (MemoryEvicted): its runs are
	// booked by their own peak, so a family whose runs grow late is not
	// under-booked again as soon as its window has forgotten the careful
	// reruns. Each such end starts the time again.
	curveCareful = 24 * time.Hour
)

type curveGroup struct {
	// Runs are the memory-by-age curves of its finished runs (MiB per
	// age bucket, proto.Usage.MemByAge), oldest first, ≤ curveWindow.
	Runs [][]int32 `json:"r,omitempty"`
	// Evicted is when a run of the family was last ended for lent memory
	// (unix seconds; 0: never).
	Evicted int64  `json:"e,omitempty"`
	Seq     uint64 `json:"s"`
}

// curveIDOf is a job's curve family.
func curveIDOf(spec *proto.JobSpec, cpus float64) string {
	fam, words := specFamily(spec)
	return groupID(spec.Workspace.RepoID, variantOf(fam, words)+"\x00"+argShape(words)+"\x00"+cpuClass(cpus))
}

// argShape is the stable shape of a command line's arguments: the names of
// its flags without their values, sorted, each once. "go test ./a/
// -count=1 -timeout 20m" and "go test ./b/ -count=1 -timeout 5m" have one
// shape; "go test ./a/ -run TestX -count=1" another.
func argShape(words []string) string {
	seen := map[string]bool{}
	var names []string
	for _, w := range words {
		if len(w) < 2 || w[0] != '-' {
			continue
		}
		if i := strings.IndexByte(w, '='); i > 0 {
			w = w[:i]
		}
		if !seen[w] {
			seen[w] = true
			names = append(names, w)
		}
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// cpuClass is the power of two at or above cpus, at least 2: runs whose
// CPU allocations fall in one class run about as parallel. The lowest class
// holds up to 2, so a command's estimate moving while it learns (1, 1.4, a
// --cpus 2 ceiling) keeps one family; 4 and more CPUs are classes of their
// own.
func cpuClass(cpus float64) string {
	n := 2
	for float64(n) < cpus-1e-9 && n < 1024 {
		n *= 2
	}
	return strconv.Itoa(n)
}

// curveOf is the family's use curve: for each age bucket, over the runs
// that lived into it, p90 of the most each used from there to its end, ×
// memHeadroom; it ends at the first bucket fewer than MemCurveMinRuns runs
// reached; nil when bucket 0 has fewer.
func curveOf(runs [][]int32) []int64 {
	var curve []int64
	for b := 0; b <= len(proto.MemAgeEdges); b++ {
		var rest []float64
		for _, r := range runs {
			if len(r) <= b {
				continue
			}
			m := int32(0)
			for _, v := range r[b:] {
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

// curveMiB is a usage curve in MiB, rounded up.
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

// memCurveLocked is the curve a job of this curve family is booked by, or
// nil (too few runs, or careful after a lending end). Callers hold e.mu.
func (e *estimator) memCurveLocked(id string) []int64 {
	cg := e.curves[id]
	if cg == nil {
		return nil
	}
	if cg.Evicted > 0 && e.now().Sub(time.Unix(cg.Evicted, 0)) < curveCareful {
		return nil
	}
	return curveOf(cg.Runs)
}

// addCurveRunLocked records a finished run's curve. Callers hold e.mu.
func (e *estimator) addCurveRunLocked(id string, run []int32) {
	if id == "" || len(run) == 0 {
		return
	}
	cg := e.curveGroupLocked(id)
	cg.Runs = append(cg.Runs, run)
	if len(cg.Runs) > curveWindow {
		cg.Runs = append([][]int32(nil), cg.Runs[len(cg.Runs)-curveWindow:]...)
	}
}

func (e *estimator) curveGroupLocked(id string) *curveGroup {
	cg := e.curves[id]
	if cg == nil {
		if len(e.curves) >= curveMax {
			e.evictCurveLocked()
		}
		cg = &curveGroup{}
		e.curves[id] = cg
	}
	e.curveSeq++
	cg.Seq = e.curveSeq
	e.curvesDirty = true
	return cg
}

func (e *estimator) evictCurveLocked() {
	var oldest string
	var at uint64 = math.MaxUint64
	for k, g := range e.curves {
		if g.Seq < at || g.Seq == at && k < oldest {
			oldest, at = k, g.Seq
		}
	}
	delete(e.curves, oldest)
}

// MemoryEvicted records that kran's memory lending ended a run of the
// job's command (SPEC §6.3): its curve family is booked by its own peak
// for curveCareful from now on.
func (e *estimator) MemoryEvicted(job *proto.Job) {
	if job == nil {
		return
	}
	e.mu.Lock()
	cg := e.curveGroupLocked(curveIDOf(&job.Spec, jobCPUs(job)))
	cg.Evicted = e.now().Unix()
	e.mu.Unlock()
	if e.st != nil {
		ctx, cancel := storeCtx()
		defer cancel()
		e.saveCurves(ctx)
	}
}

// jobCPUs is the CPU allocation a job ran with (its estimate's before it
// was placed).
func jobCPUs(job *proto.Job) float64 {
	if job.Alloc.CPUs > 0 {
		return job.Alloc.CPUs
	}
	return job.Estimate.CPUs
}

func (e *estimator) saveCurves(ctx context.Context) {
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.Lock()
	var b []byte
	var err error
	if e.curvesDirty {
		e.curvesDirty = false
		b, err = json.Marshal(e.curves)
	}
	e.mu.Unlock()
	if err != nil || b == nil {
		return
	}
	if err := e.st.Set(ctx, curveKV, string(b)); err != nil {
		e.opts.Logf("estimate: save use curves: %v", err)
	}
}

func (e *estimator) loadCurves() {
	if e.st == nil {
		return
	}
	ctx, cancel := storeCtx()
	defer cancel()
	v, ok, err := e.st.Get(ctx, curveKV)
	if err != nil || !ok {
		return
	}
	var m map[string]*curveGroup
	if json.Unmarshal([]byte(v), &m) != nil {
		e.opts.Logf("estimate: ignoring unreadable use curves")
		return
	}
	for k, g := range m {
		if g == nil {
			delete(m, k)
			continue
		}
		if len(g.Runs) > curveWindow {
			g.Runs = g.Runs[len(g.Runs)-curveWindow:]
		}
		e.curveSeq = max(e.curveSeq, g.Seq)
	}
	e.curves = m
	for len(e.curves) > curveMax {
		e.evictCurveLocked()
	}
}
