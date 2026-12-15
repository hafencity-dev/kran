package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The ceilings: a job alone gets the pool; while the asks fit the pool they
// sum to it and none is below its ask; past the pool each job keeps its ask
// ("ask" mode's cap, never less).
func TestShareCeilings(t *testing.T) {
	for _, c := range []struct {
		name string
		asks map[string]float64
		pool float64
		want map[string]float64
	}{
		{"alone", map[string]float64{"a": 4}, 24, map[string]float64{"a": 24}},
		{"case (i): 4 beside 2 on devmac's 24", map[string]float64{"g": 4, "n": 2}, 24, map[string]float64{"g": 16, "n": 8}},
		{"case (iii): 8 beside three 2s on 18", map[string]float64{"b": 8, "n1": 2, "n2": 2, "n3": 2}, 18,
			map[string]float64{"b": 10.28, "n1": 2.57, "n2": 2.57, "n3": 2.57}},
		{"asks past the pool keep their ask", map[string]float64{"a": 16, "b": 16}, 24, map[string]float64{"a": 16, "b": 16}},
		{"an ask above the pool is the pool", map[string]float64{"a": 40, "b": 8}, 24, map[string]float64{"a": 24, "b": 8}},
		{"small asks: their ask plus a part as if one CPU", map[string]float64{"a": 0, "b": 0.5, "c": 2}, 8, map[string]float64{"a": 1.75, "b": 1.75, "c": 4.5}},
		{"small asks that fill the pool sum to it", map[string]float64{"big": 4, "s1": 0.5, "s2": 0.5, "s3": 0.5, "s4": 0.5, "s5": 0.5, "s6": 0.5, "s7": 0.5, "s8": 0.5}, 8,
			map[string]float64{"big": 4, "s1": 0.5, "s2": 0.5, "s3": 0.5, "s4": 0.5, "s5": 0.5, "s6": 0.5, "s7": 0.5, "s8": 0.5}},
		{"no pool", map[string]float64{"a": 4}, 0, map[string]float64{}},
	} {
		got := shareCeilings(c.asks, c.pool)
		if len(got) != len(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
			continue
		}
		for id, w := range c.want {
			if math.Abs(got[id]-w) > 1e-9 {
				t.Errorf("%s: %s = %v, want %v (all: %v)", c.name, id, got[id], w, got)
			}
		}
	}
	// The invariant over many mixes: asks that fit give ceilings that sum to
	// at most the pool, each at least its ask.
	for n := 1; n <= 12; n++ {
		asks := map[string]float64{}
		var sum float64
		for i := 0; i < n; i++ {
			a := []float64{0, 0.3, 0.5, 1, 2, 3.7, 4, 8}[(i*5)%8]
			asks[string(rune('a'+i))] = a
			sum += math.Max(a, shareMinAsk)
		}
		for _, pool := range []float64{sum, sum + 0.5, 24, 28} {
			got := shareCeilings(asks, pool)
			var tot float64
			for id, c := range got {
				tot += c
				if sum <= pool && c < math.Max(asks[id], shareMinAsk)-shareUnit {
					t.Errorf("n=%d pool=%v: %s gets %v below its ask %v", n, pool, id, c, asks[id])
				}
			}
			if sum <= pool && tot > pool+1e-9 {
				t.Errorf("n=%d pool=%v: ceilings sum to %v", n, pool, tot)
			}
		}
	}
}

func TestPlanCPUsShare(t *testing.T) {
	spec := superSpec{CPUs: 4}
	why := planCPUs(&spec, cpuPlan{CapMode: "share", Reserve: 6, IDs: seqCPUs(24), HostCPUs: 24, CPUSet: true, Conv: cpuConvV2, Niced: true})
	want := superSpec{CPUs: 4, CPUShares: cpuShares(4, true, cpuConvV2), CPUSet: "6-23", CPUPoolMax: 18, CPUShare: true, CPUSharePool: 18}
	if why != "" || !reflect.DeepEqual(spec, want) {
		t.Fatalf("%+v (%q), want %+v", spec, why, want)
	}
	// Back to pool or ask: the share fields go.
	planCPUs(&spec, cpuPlan{CapMode: "pool", Reserve: 6, IDs: seqCPUs(24), HostCPUs: 24, CPUSet: true, Conv: cpuConvV2, Niced: true})
	if spec.CPUShare || spec.CPUSharePool != 0 {
		t.Fatalf("pool kept the share: %+v", spec)
	}
	// CPUs not known: the ask cap, never a share without a pool.
	spec = superSpec{CPUs: 4}
	planCPUs(&spec, cpuPlan{CapMode: "share", Reserve: 6, HostCPUs: 24})
	if !spec.CPUAskCap || spec.CPUShare {
		t.Fatalf("unknown CPUs: %+v", spec)
	}
}

// shareRig is a manager with only what the share needs: its jobs, its
// options and an update that records the ceilings it was asked to set.
type shareRig struct {
	m     *manager
	mu    sync.Mutex
	set   map[string]float64 // the container ceilings docker would hold
	order []string           // update order, "id=cpus"
	fail  map[string]bool    // containers that do not exist yet
}

func newShareRig(mode string) *shareRig {
	r := &shareRig{set: map[string]float64{}, fail: map[string]bool{}}
	r.m = &manager{opts: Options{CPUCap: mode}, jobs: map[string]*jobState{}, logf: func(string, ...any) {}, now: time.Now}
	r.m.tun.cpuUpdate = func(_ context.Context, id string, cpus float64) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.fail[id] {
			return errors.New("No such container")
		}
		r.set[id] = cpus
		r.order = append(r.order, id)
		return nil
	}
	return r
}

// start plans, joins and tracks a job the way Start does (the container is
// created with the ceiling from its join); the pass the tracking triggers
// runs here, in order.
func (r *shareRig) start(id string, ask, pool float64) float64 {
	c := r.m.shareJoin(id, ask, pool)
	r.mu.Lock()
	if !r.fail[id] {
		r.set[id] = c // docker run --cpus c
	}
	r.mu.Unlock()
	r.m.jobsMu.Lock()
	r.m.jobs[id] = &jobState{id: id, done: make(chan struct{}), spec: superSpec{JobID: id, CPUs: ask, CPUShare: true, CPUSharePool: pool, CPUPoolMax: c}}
	r.m.jobsMu.Unlock()
	r.m.share.mu.Lock()
	delete(r.m.share.starting, id)
	r.m.share.mu.Unlock()
	r.m.shareRebalance(context.Background())
	return c
}

func (r *shareRig) end(id string) {
	r.m.jobsMu.Lock()
	close(r.m.jobs[id].done)
	r.m.jobsMu.Unlock()
	r.m.share.mu.Lock()
	delete(r.m.share.applied, id)
	r.m.share.mu.Unlock()
	r.m.shareRebalance(context.Background())
}

func (r *shareRig) ceilings() map[string]float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]float64{}
	for k, v := range r.set {
		out[k] = v
	}
	return out
}

func near(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if math.Abs(a[k]-v) > 1e-9 {
			return false
		}
	}
	return true
}

// Jobs start and end; every running container's ceiling follows, the
// lowered ones first, and the ended job's share goes back to the others.
func TestShareRebalanceFollowsStartsAndEnds(t *testing.T) {
	r := newShareRig("share")
	if c := r.start("n", 2, 24); c != 24 {
		t.Fatalf("alone: %v, want the pool 24", c)
	}
	if c := r.start("g", 4, 24); c != 16 {
		t.Fatalf("gate beside the neighbour starts at %v, want 16", c)
	}
	if got := r.ceilings(); !near(got, map[string]float64{"n": 8, "g": 16}) {
		t.Fatalf("after the gate's start: %v", got)
	}
	r.mu.Lock()
	r.order = nil
	r.mu.Unlock()
	r.start("x", 2, 24) // 2+4+2: 6, 12, 6
	if got := r.ceilings(); !near(got, map[string]float64{"n": 6, "g": 12, "x": 6}) {
		t.Fatalf("three jobs: %v", got)
	}
	if r.order[0] != "g" { // g: 16 → 12 is the largest decrease
		t.Errorf("update order %v: the largest decrease goes first", r.order)
	}
	r.end("g")
	if got := r.ceilings(); !near(map[string]float64{"n": got["n"], "x": got["x"]}, map[string]float64{"n": 12, "x": 12}) {
		t.Fatalf("after the gate ended: %v", got)
	}
	r.end("n")
	if got := r.ceilings(); got["x"] != 24 {
		t.Fatalf("x alone again: %v", got)
	}
}

// Two jobs that start together each count the other: the second's join
// sees the first while it is still starting, so neither starts at the
// whole pool beside the other.
func TestShareJoinCountsStartingJobs(t *testing.T) {
	r := newShareRig("share")
	a := r.m.shareJoin("a", 4, 24)
	b := r.m.shareJoin("b", 4, 24)
	if a != 24 || b != 12 {
		t.Fatalf("joins: a %v, b %v; want 24 then 12", a, b)
	}
	// Both tracked: a comes down to 12.
	for _, id := range []string{"a", "b"} {
		r.m.jobsMu.Lock()
		r.m.jobs[id] = &jobState{id: id, done: make(chan struct{}), spec: superSpec{JobID: id, CPUs: 4, CPUShare: true, CPUSharePool: 24}}
		r.m.jobsMu.Unlock()
		r.mu.Lock()
		r.set[id] = map[string]float64{"a": a, "b": b}[id]
		r.mu.Unlock()
	}
	r.m.share.mu.Lock()
	r.m.share.starting = map[string]float64{}
	r.m.share.mu.Unlock()
	r.m.shareRebalance(context.Background())
	if got := r.ceilings(); !near(got, map[string]float64{"a": 12, "b": 12}) {
		t.Fatalf("%v", got)
	}
	// A start that fails gives its share back.
	r.m.shareJoin("c", 4, 24)
	r.m.shareLeave("c")
	r.m.shareRebalance(context.Background())
	if got := r.ceilings(); !near(got, map[string]float64{"a": 12, "b": 12}) {
		t.Fatalf("after a failed start: %v", got)
	}
}

// A container that does not exist yet when its ceiling changes is tried
// again until the update holds.
func TestShareUpdateRetriedUntilTheContainerExists(t *testing.T) {
	r := newShareRig("share")
	r.start("a", 2, 12)
	r.mu.Lock()
	r.fail["b"] = true // b's container is still being set up
	r.mu.Unlock()
	r.start("b", 2, 12) // a → 6, b given 6 at its run (which has not happened)
	r.start("c", 2, 12) // a, b, c → 4 each; b's update fails
	if !r.m.shareDue() {
		t.Fatal("a failed update leaves no retry")
	}
	r.mu.Lock()
	r.fail["b"] = false
	r.set["b"] = 6 // the run happened with the ceiling its join gave
	r.mu.Unlock()
	r.m.shareRebalance(context.Background())
	if got := r.ceilings(); !near(got, map[string]float64{"a": 4, "b": 4, "c": 4}) || r.m.shareDue() {
		t.Fatalf("after the retry: %v (due %v)", got, r.m.shareDue())
	}
}

// After a daemon restart the restored jobs' ceilings are set again from
// the new start's cap mode, never left small: under "share" from their
// asks, under another mode back to their whole pool.
func TestShareRestoredJobsAfterARestart(t *testing.T) {
	for _, c := range []struct {
		mode string
		want map[string]float64
	}{
		{"share", map[string]float64{"a": 12, "b": 6}},
		{"pool", map[string]float64{"a": 18, "b": 18}},
		{"ask", map[string]float64{"a": 18, "b": 18}},
	} {
		r := newShareRig(c.mode)
		// Left by the previous daemon: a third job ended meanwhile.
		r.m.jobs["a"] = &jobState{id: "a", done: make(chan struct{}), spec: superSpec{JobID: "a", CPUs: 4, CPUShare: true, CPUSharePool: 18, CPUPoolMax: 4}}
		r.m.jobs["b"] = &jobState{id: "b", done: make(chan struct{}), spec: superSpec{JobID: "b", CPUs: 2, CPUShare: true, CPUSharePool: 18, CPUPoolMax: 2}}
		r.m.shareRebalance(context.Background())
		if got := r.ceilings(); !near(got, c.want) {
			t.Errorf("%s: %v, want %v", c.mode, got, c.want)
		}
	}
}

// The hook in a job's end gives its share back: driven through finish.
func TestShareJobEndThroughFinish(t *testing.T) {
	r := newShareRig("share")
	r.start("a", 4, 24)
	r.start("b", 4, 24)
	if got := r.ceilings(); !near(got, map[string]float64{"a": 12, "b": 12}) {
		t.Fatalf("%v", got)
	}
	r.m.jobsMu.Lock()
	js := r.m.jobs["b"]
	r.m.jobsMu.Unlock()
	js.m = r.m
	js.finish(proto.Exit{JobID: "b", State: proto.JobSucceeded})
	r.m.shareRebalance(context.Background()) // the pass the kick asks for
	if got := r.ceilings(); got["a"] != 24 {
		t.Fatalf("a after b ended: %v", got)
	}
}

// Under "share", a container job a previous daemon started under the plain
// pool counts with its ask, so it does not crowd the share's jobs.
func TestShareCountsRestoredPoolJobs(t *testing.T) {
	r := newShareRig("share")
	r.m.jobs["old"] = &jobState{id: "old", done: make(chan struct{}), spec: superSpec{JobID: "old", Runtime: proto.RuntimeContainer, CPUs: 2, CPUPoolMax: 24}}
	r.m.jobs["askjob"] = &jobState{id: "askjob", done: make(chan struct{}), spec: superSpec{JobID: "askjob", Runtime: proto.RuntimeContainer, CPUs: 2, CPUAskCap: true}}
	if c := r.start("new", 4, 24); c != 16 {
		t.Fatalf("new starts at %v beside the old pool job, want 16", c)
	}
	if got := r.ceilings(); got["old"] != 8 || got["askjob"] != 0 {
		t.Fatalf("%v: the old pool job goes to 8, the ask-capped one is left alone", got)
	}
}

// Starts at the same moment each see the others: their ceilings never sum
// above the pool, whatever the interleaving.
func TestShareJoinsAtOnce(t *testing.T) {
	r := newShareRig("share")
	var wg sync.WaitGroup
	got := make([]float64, 6)
	for i := range got {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i] = r.m.shareJoin(string(rune('a'+i)), 2, 12)
		}(i)
	}
	wg.Wait()
	var min float64 = 99
	for _, c := range got {
		min = math.Min(min, c)
	}
	if min != 2 { // the last to join saw all six
		t.Fatalf("ceilings at join %v: the last join must see every other start (2 each)", got)
	}
}

// A failed update leaves the ceiling unknown, so a later pass sends again
// even when the target comes back to the value the job was given at its
// join: its setup container may hold the one that failed for its own.
func TestShareFailedUpdateIsSentAgain(t *testing.T) {
	r := newShareRig("share")
	r.start("b", 4, 24)
	r.mu.Lock()
	r.fail["a"] = true // a is in its setup: its own container does not exist
	r.mu.Unlock()
	r.start("a", 4, 24) // a given 12 at its join, b → 12
	r.end("b")          // a → 24 fails (the setup container took it)
	r.start("c", 4, 24) // a's target is 12 again: it must be sent
	r.mu.Lock()
	r.fail["a"] = false
	r.mu.Unlock()
	r.m.shareRebalance(context.Background())
	if got := r.ceilings(); got["a"] != 12 || got["c"] != 12 {
		t.Fatalf("%v: a must be set to 12 once its container exists", got)
	}
}

// A job's "setup has ended" mark goes with the job: the same id started
// here again has a setup container of its own that must follow its ceiling.
func TestShareSetupMarkGoesWithTheJob(t *testing.T) {
	r := newShareRig("share")
	r.m.shareJoin("a", 4, 18)
	r.m.share.mu.Lock()
	r.m.share.setupGone = map[string]bool{"a": true} // its own container took a ceiling
	r.m.share.mu.Unlock()
	r.m.shareLeave("a")
	r.m.share.mu.Lock()
	gone := r.m.share.setupGone["a"]
	r.m.share.setupGone["a"] = true
	r.m.share.mu.Unlock()
	if gone {
		t.Fatal("the mark outlived the job")
	}
	r.m.shareJoin("a", 4, 18) // started here again
	r.m.share.mu.Lock()
	defer r.m.share.mu.Unlock()
	if r.m.share.setupGone["a"] {
		t.Fatal("a new start of the same id kept the old mark")
	}
}

func TestDockerAPIUpdateCPUsUsesHTTPPostNanoCpus(t *testing.T) {
	var gotMethod, gotPath string
	var gotBody map[string]int64
	status := http.StatusOK
	respBody := `{"Warnings":null}`
	api := &dockerAPI{
		hc: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				gotMethod, gotPath = r.Method, r.URL.Path
				b, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(b, &gotBody)
				return &http.Response{
					StatusCode: status,
					Body:       io.NopCloser(strings.NewReader(respBody)),
					Header:     make(http.Header),
				}, nil
			}),
		},
	}
	if err := api.updateCPUs(context.Background(), "kran-job-abc", 1.75); err != nil {
		t.Fatalf("updateCPUs 200: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/containers/kran-job-abc/update" {
		t.Fatalf("request = %s %s, want POST /containers/kran-job-abc/update", gotMethod, gotPath)
	}
	if gotBody["NanoCpus"] != 1750000000 {
		t.Fatalf("NanoCpus = %d, want 1750000000", gotBody["NanoCpus"])
	}

	status = http.StatusNotFound
	respBody = `{"message":"No such container: kran-job-abc"}`
	err := api.updateCPUs(context.Background(), "kran-job-abc", 1.75)
	if !isNotFound(err) {
		t.Fatalf("404 err = %v, want isNotFound=true", err)
	}
	for _, bad := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if err := api.updateCPUs(context.Background(), "kran-job-abc", bad); err == nil {
			t.Errorf("updateCPUs(%v) succeeded, want error", bad)
		}
	}
}

func TestShareStartup404SuppressesSpamAndExitedJobNotReinserted(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	var logs []string
	var failErr error = &dockerError{status: http.StatusNotFound, msg: "No such container: kran-job-a"}
	r := newShareRig("share")
	r.m.now = func() time.Time { return now }
	r.m.logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	r.m.tun.cpuUpdate = func(_ context.Context, id string, cpus float64) error {
		if id == "a" && failErr != nil {
			return failErr
		}
		r.mu.Lock()
		r.set[id] = cpus
		r.mu.Unlock()
		return nil
	}

	r.start("b", 4, 24)
	r.start("a", 4, 24) // a tracked at t=0, container not created yet (404)
	r.start("c", 4, 24) // triggers rebalance (a: 12 -> 8) while a is in startup grace
	if !r.m.shareDue() {
		t.Fatal("expected pending=true while starting container returns 404")
	}
	for _, l := range logs {
		if strings.Contains(l, "not set yet") {
			t.Fatalf("unexpected startup-grace log spam: %q", l)
		}
	}

	// Past startup grace (20s later), persistent 404 DOES log "not set yet".
	now = now.Add(20 * time.Second)
	r.m.shareRebalance(context.Background())
	foundWarn := false
	for _, l := range logs {
		if strings.Contains(l, "not set yet") {
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("expected 'not set yet' log after startup grace, got logs=%v", logs)
	}

	// If job "a" exits (done closed before shareLeave runs) while cpuUpdate
	// returns 404, it must NOT be re-inserted into applied, must NOT leave
	// pending=true, and MUST kick a fresh rebalance pass for survivors!
	r.m.share.kick = make(chan struct{}, 1)
	r.m.tun.cpuUpdate = func(_ context.Context, id string, cpus float64) error {
		if id == "a" {
			r.m.jobsMu.Lock()
			close(r.m.jobs["a"].done)
			delete(r.m.jobs, "a")
			r.m.jobsMu.Unlock()
			return &dockerError{status: http.StatusNotFound, msg: "No such container: kran-job-a"}
		}
		return nil
	}
	now = now.Add(10 * time.Second)
	r.m.shareRebalance(context.Background())
	if r.m.shareDue() {
		t.Fatal("exited job left pending=true")
	}
	select {
	case <-r.m.share.kick:
	default:
		t.Fatal("expected rebalance kick for surviving jobs after pruning exited job")
	}
	r.m.share.mu.Lock()
	_, stillApplied := r.m.share.applied["a"]
	_, stillSetupGone := r.m.share.setupGone["a"]
	r.m.share.mu.Unlock()
	if stillApplied || stillSetupGone {
		t.Fatalf("exited job left state: applied=%v setupGone=%v", stillApplied, stillSetupGone)
	}
	// Calling shareLeave afterwards is a safe no-op.
	r.m.shareLeave("a")

	// Also verify a succeeding cpuUpdate racing with exit cannot resurrect setupGone!
	r.m.tun.cpuUpdate = func(_ context.Context, id string, cpus float64) error {
		if id == "c" {
			r.m.jobsMu.Lock()
			close(r.m.jobs["c"].done)
			delete(r.m.jobs, "c")
			r.m.jobsMu.Unlock()
			r.m.shareLeave("c")
		}
		return nil
	}
	r.m.share.mu.Lock()
	r.m.share.applied["c"] = 1 // force an update for c
	r.m.share.mu.Unlock()
	r.m.shareRebalance(context.Background())
	r.m.share.mu.Lock()
	_, cApplied := r.m.share.applied["c"]
	_, cSetupGone := r.m.share.setupGone["c"]
	r.m.share.mu.Unlock()
	if cApplied || cSetupGone {
		t.Fatalf("exited job resurrected on success: applied=%v setupGone=%v", cApplied, cSetupGone)
	}
}
