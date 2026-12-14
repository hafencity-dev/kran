package execenv

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func seqCPUs(n int) []int {
	ids := make([]int, n)
	for i := range ids {
		ids[i] = i
	}
	return ids
}

// The CPU pool keeps the machine's reserve, rounded up to whole CPUs, on
// the lowest-numbered CPUs and gives kran the rest; a VM no larger than
// the host less its reserve (a Mac's Docker VM) needs no cpuset; CPUs not
// known are not a pool.
func TestPoolFor(t *testing.T) {
	for _, c := range []struct {
		name    string
		ids     []int
		host    int
		reserve float64
		want    cpuPool
		ok      bool
	}{
		{"linux 24, reserve 6", seqCPUs(24), 24, 6, cpuPool{Set: "6-23", N: 18}, true},
		{"linux 16, reserve 4", seqCPUs(16), 16, 4, cpuPool{Set: "4-15", N: 12}, true},
		{"no reserve", seqCPUs(16), 16, 0, cpuPool{N: 16}, true},
		{"reserve 2.5 keeps 3", seqCPUs(8), 8, 2.5, cpuPool{Set: "3-7", N: 5}, true},
		{"reserve of all but nothing keeps one for kran", seqCPUs(4), 4, 9, cpuPool{Set: "3", N: 1}, true},
		{"VM 24 on host 28, reserve 4", seqCPUs(24), 28, 4, cpuPool{N: 24}, true},
		{"VM 12 on host 14, reserve 1", seqCPUs(12), 14, 1, cpuPool{N: 12}, true},
		{"VM 11 on host 12, reserve 1", seqCPUs(11), 12, 1, cpuPool{N: 11}, true},
		{"VM 12 on host 12, reserve 2", seqCPUs(12), 12, 2, cpuPool{Set: "2-11", N: 10}, true},
		{"containers allowed fewer CPUs than the host", []int{0, 1, 2, 3, 8, 9, 10, 11}, 12, 2, cpuPool{N: 8}, true},
		{"holes in what containers may use", []int{0, 1, 2, 3, 8, 9, 10, 11}, 8, 2, cpuPool{Set: "2-3,8-11", N: 6}, true},
		{"nothing known", nil, 8, 2, cpuPool{}, false},
	} {
		got, ok := poolFor(c.ids, c.host, c.reserve)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestCPUListRoundTrip(t *testing.T) {
	for _, s := range []string{"0-23", "3", "2-3,8-11", "0,2,4-5"} {
		if got := cpuList(parseCPUList(s)); got != s {
			t.Errorf("%q: %q", s, got)
		}
	}
	for _, bad := range []string{"x", "3-1", "-1", "1-x"} {
		if ids := parseCPUList(bad); ids != nil {
			t.Errorf("%q read as %v", bad, ids)
		}
	}
	if ids := parseCPUList("0-3\n"); !reflect.DeepEqual(ids, []int{0, 1, 2, 3}) {
		t.Errorf("trailing newline: %v", ids)
	}
}

// The two cgroup v2 conversions of --cpu-shares, at the points measured
// and documented: the newer one maps 256 to 35 (read on every node of the
// fleet on 2026-11-30) and 1024 to 100; the old linear one 256 to 10 and
// 1024 to 39; both clamp at 1 and 10000. The access check's answer names
// the conversion.
func TestCPUWeightConversions(t *testing.T) {
	for _, c := range []struct {
		shares int
		conv   cpuConv
		want   int
	}{
		{256, cpuConvV2, 35}, {1024, cpuConvV2, 100}, {2, cpuConvV2, 1}, {262144, cpuConvV2, 10000},
		{256, cpuConvV2Linear, 10}, {1024, cpuConvV2Linear, 39}, {2, cpuConvV2Linear, 1}, {262144, cpuConvV2Linear, 10000},
		{256, cpuConvV1, 256}, {256, cpuConvUnknown, 35},
	} {
		if got := cpuWeightOf(c.shares, c.conv); got != c.want {
			t.Errorf("shares %d conv %d: weight %d, want %d", c.shares, c.conv, got, c.want)
		}
	}
	for answer, want := range map[string]cpuConv{"35": cpuConvV2, "35\n": cpuConvV2, "10": cpuConvV2Linear, "v1:256": cpuConvV1, "": cpuConvUnknown, "100": cpuConvUnknown, "x": cpuConvUnknown} {
		if got := cpuConvOf(answer); got != want {
			t.Errorf("answer %q: conv %d, want %d", answer, got, want)
		}
	}
}

// The weights the kernel gets, not the shares, are in proportion to the
// asks under every conversion: the shares are picked by the inverse of
// the node's conversion. A job asked for one CPU or less, or nothing,
// weighs one CPU; a niced one a quarter per CPU; the range's top weighs
// as much as 100 asked CPUs (400 niced).
func TestCPUSharesGiveWeightsInProportionToTheAsk(t *testing.T) {
	for _, conv := range []cpuConv{cpuConvV2, cpuConvV2Linear, cpuConvV1, cpuConvUnknown} {
		for _, c := range []struct {
			ask   float64
			niced bool
			want  int
		}{
			{1, true, 25}, {2, true, 50}, {4, true, 100}, {8, true, 200}, {16, true, 400}, {1.5, true, 38},
			{0.3, true, 25}, {0, true, 25}, {math.NaN(), true, 25}, {400, true, 10000}, {1000, true, 10000},
			{1, false, 100}, {4, false, 400}, {16, false, 1600}, {100, false, 10000},
		} {
			s := cpuShares(c.ask, c.niced, conv)
			if s < cpuShareMin || s > cpuShareMax {
				t.Errorf("conv %d ask %v: shares %d out of Docker's range", conv, c.ask, s)
			}
			if conv == cpuConvV1 {
				// v1 weighs by the shares: 1024 per CPU, 256 niced.
				if want := int(math.Round(float64(c.want) * 1024 / cpuWeightUnit)); s != want {
					t.Errorf("v1 ask %v niced %v: shares %d, want %d", c.ask, c.niced, s, want)
				}
				continue
			}
			if w := cpuWeightOf(s, conv); w != c.want {
				t.Errorf("conv %d ask %v niced %v: shares %d give weight %d, want %d", conv, c.ask, c.niced, s, w, c.want)
			}
		}
	}
}

// shareOf is what a job gets of a pool of n CPUs when every job wants it
// all: its weight's share.
func shareOf(i int, weights []int, n float64) float64 {
	sum := 0
	for _, w := range weights {
		sum += w
	}
	return float64(weights[i]) / float64(sum) * n
}

// The review's cases, on the weights the runtime makes of the shares: a
// 16-ask gate job beside two 4-ask jobs, all bursting, in a pool of 24
// gets its 16 (it got 14.5 with shares in proportion to the ask under the
// newer conversion); beside eight 1-ask jobs, its 16; with asks summing
// above the pool (8 beside three 4s in 18) every job gets its ask's share
// of the pool, 8/20 × 18.
func TestCPUWeightsDivideThePoolByAsk(t *testing.T) {
	for _, conv := range []cpuConv{cpuConvV2, cpuConvV2Linear} {
		weights := func(asks ...float64) []int {
			var w []int
			for _, a := range asks {
				w = append(w, cpuWeightOf(cpuShares(a, true, conv), conv))
			}
			return w
		}
		if got := shareOf(0, weights(16, 4, 4), 24); got < 16-1e-9 {
			t.Errorf("conv %d: 16 beside two 4s in 24 gets %.2f", conv, got)
		}
		if got := shareOf(0, weights(16, 1, 1, 1, 1, 1, 1, 1, 1), 24); got < 16-1e-9 {
			t.Errorf("conv %d: 16 beside eight 1s in 24 gets %.2f", conv, got)
		}
		w := weights(8, 4, 4, 4)
		for i, ask := range []float64{8, 4, 4, 4} {
			if got, want := shareOf(i, w, 18), ask/20*18; math.Abs(got-want) > 0.01 {
				t.Errorf("conv %d: ask %v of 20 in 18 gets %.2f, want %.2f", conv, ask, got, want)
			}
		}
	}
}

// A container job's CPU arguments: in pool mode a weight, the shared
// cpuset where there is one and a quota of the pool's size; "ask" mode
// exactly as before.
func TestCtrCPUArgs(t *testing.T) {
	for _, c := range []struct {
		name string
		spec superSpec
		want []string
	}{
		{"pool with cpuset", superSpec{CPUs: 4, Nice: 10, CPUShares: 1024, CPUSet: "6-23", CPUPoolMax: 18}, []string{"--cpu-shares", "1024", "--cpuset-cpus", "6-23", "--cpus", "18.00"}},
		{"pool, the runtime is the bound (a Mac VM)", superSpec{CPUs: 16, Nice: 10, CPUShares: 3000, CPUPoolMax: 24}, []string{"--cpu-shares", "3000", "--cpus", "24.00"}},
		{"ask mode", superSpec{CPUs: 4, Nice: 10, CPUAskCap: true}, []string{"--cpus", "4.00", "--cpu-shares", "256"}},
		{"ask mode, not niced", superSpec{CPUs: 2, CPUAskCap: true}, []string{"--cpus", "2.00"}},
	} {
		if got := ctrCPUArgs(&c.spec); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
		if got := strings.Join(ctrLimitArgs(&c.spec, false), " "); !strings.Contains(got, strings.Join(c.want, " ")) {
			t.Errorf("%s: ctrLimitArgs %q lacks %q", c.name, got, c.want)
		}
	}
}

// planCPUs: "ask", and no cap mode (this version's default), cap at the
// ask; the pool gives a weight by the ask, the
// cpuset where Docker can set one and needs one, and always a quota of the
// pool's size; CPUs not known fall back to "ask" (never unbounded over the
// reserve) and say why.
func TestPlanCPUs(t *testing.T) {
	ids := seqCPUs(24)
	sh := cpuShares(4, true, cpuConvV2)
	for _, c := range []struct {
		name string
		plan cpuPlan
		want superSpec
		why  string
	}{
		{"ask", cpuPlan{CapMode: "ask", Reserve: 6, IDs: ids, HostCPUs: 24, CPUSet: true, Conv: cpuConvV2}, superSpec{CPUAskCap: true}, ""},
		{"pool, cpuset", cpuPlan{CapMode: "pool", Reserve: 6, IDs: ids, HostCPUs: 24, CPUSet: true, Conv: cpuConvV2, Niced: true}, superSpec{CPUShares: sh, CPUSet: "6-23", CPUPoolMax: 18}, ""},
		{"no cap mode: default is elastic share", cpuPlan{Reserve: 6, IDs: ids, HostCPUs: 24, CPUSet: true, Conv: cpuConvV2, Niced: true}, superSpec{CPUShares: sh, CPUSet: "6-23", CPUPoolMax: 18, CPUShare: true, CPUSharePool: 18}, ""},
		{"an unknown cap mode is ask", cpuPlan{CapMode: "burst", Reserve: 6, IDs: ids, HostCPUs: 24, CPUSet: true, Conv: cpuConvV2}, superSpec{CPUAskCap: true}, ""},
		{"pool, no cpuset support", cpuPlan{CapMode: "pool", Reserve: 6, IDs: ids, HostCPUs: 24, Conv: cpuConvV2, Niced: true}, superSpec{CPUShares: sh, CPUPoolMax: 18}, "cannot pin"},
		{"pool, VM within the host less its reserve", cpuPlan{CapMode: "pool", Reserve: 4, IDs: ids, HostCPUs: 28, CPUSet: true, Conv: cpuConvV2, Niced: true}, superSpec{CPUShares: sh, CPUPoolMax: 24}, ""},
		{"pool, conversion not read", cpuPlan{CapMode: "pool", IDs: ids, HostCPUs: 24, CPUSet: true, Niced: true}, superSpec{CPUShares: sh, CPUPoolMax: 24}, "newer one (1024 → 100) is assumed"},
		{"CPUs not known", cpuPlan{CapMode: "pool", Reserve: 6, HostCPUs: 24, CPUSet: true, Conv: cpuConvV2}, superSpec{CPUAskCap: true}, "not known"},
	} {
		spec := superSpec{CPUs: 4, CPUSet: "stale", CPUPoolMax: 3, CPUShares: 7}
		why := planCPUs(&spec, c.plan)
		c.want.CPUs = 4
		if !reflect.DeepEqual(spec, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, spec, c.want)
		}
		if (c.why == "") != (why == "") || !strings.Contains(why, c.why) {
			t.Errorf("%s: why %q, want %q", c.name, why, c.why)
		}
	}
}

// The access check reads what the CPU arguments need, in the container it
// runs anyway: its --cpu-shares 256 became weight 35 (the newer
// conversion), and a container may run on CPUs 0-23. Its verdict is as
// before; a later job of the node plans its CPUs from the reading, and a
// note is logged once, not per job.
func TestAccessCheckReadsTheCPUs(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho \"$*\" > " + filepath.Join(dir, "args") + "\nprintf 'ws=ok\\nso=ok\\ncw=35\\nca=0-23\\n'\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, info: dockerInfo{NCPU: 24}}
	dk.mu.Lock()
	why := m.checkAccessLocked(context.Background(), dk)
	ids, conv := dk.cpuIDs, dk.cpuConv
	dk.mu.Unlock()
	if why != "" || conv != cpuConvV2 || !reflect.DeepEqual(ids, seqCPUs(24)) {
		t.Fatalf("verdict %q, conv %d, CPUs %v", why, conv, ids)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--cpu-shares 256") {
		t.Errorf("the check's container ran without --cpu-shares 256: %s", args)
	}
	// No cpuset support here: the per-job quota, and one log line for two jobs.
	for i := 0; i < 2; i++ {
		spec := superSpec{CPUs: 4}
		m.containerCPUs(&spec, &StartRequest{CPUCap: "pool", ReserveCPUs: 2, Nice: 10}, dk)
		if spec.CPUAskCap || spec.CPUSet != "" || spec.CPUPoolMax <= 0 || spec.CPUShares != cpuShares(4, true, cpuConvV2) {
			t.Fatalf("job %d: %+v", i, spec)
		}
	}
	te.log.mu.Lock()
	logged := te.log.buf.String()
	te.log.mu.Unlock()
	if !strings.Contains(logged, "containers may run on CPUs 0-23; --cpu-shares 256 became weight 35") {
		t.Errorf("the reading is not in the log:\n%s", logged)
	}
	if n := strings.Count(logged, "cannot pin a container"); n > 1 {
		t.Errorf("the note was logged %d times:\n%s", n, logged)
	}
}

func TestCPUsAskEnv(t *testing.T) {
	for ask, want := range map[float64]string{4: "4", 1.5: "1.5", 0: "0", -1: "0", math.NaN(): "0"} {
		if got := cpusAskEnv(ask); got != want {
			t.Errorf("%v: %q, want %q", ask, got, want)
		}
	}
}

// The CPU reading is cached with the access check's verdict, which a
// passing check keeps: a changed CPU count (a resized VM) or Docker
// version (its runc) runs the check again, or a stale CPU list would give
// every job a cpuset or quota Docker refuses; the same Docker does not.
func TestAccessCheckRunsAgainWhenTheCPUsChange(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	answer := filepath.Join(dir, "ca")
	os.WriteFile(answer, []byte("0-11"), 0o644)
	script := "#!/bin/sh\necho x >> " + filepath.Join(dir, "calls") + "\nprintf 'ws=ok\\nso=ok\\ncw=35\\nca=%s\\n' \"$(cat " + answer + ")\"\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	read := func(dk *dockerEnv) []int {
		dk.mu.Lock()
		defer dk.mu.Unlock()
		if why := m.checkAccessLocked(context.Background(), dk); why != "" {
			t.Fatalf("verdict %q", why)
		}
		return dk.cpuIDs
	}
	newDK := func(ncpu int, ver string, old *dockerEnv) *dockerEnv {
		dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, info: dockerInfo{ID: "d", NCPU: ncpu, ServerVersion: ver}}
		if old != nil {
			dk.inherit(old)
		}
		return dk
	}
	dk := newDK(12, "29.2.1", nil)
	if ids := read(dk); !reflect.DeepEqual(ids, seqCPUs(12)) || callCount(dir) != 1 {
		t.Fatalf("first: %v, %d checks", ids, callCount(dir))
	}
	// A refresh of the same Docker keeps the reading, with no new check.
	dk = newDK(12, "29.2.1", dk)
	if ids := read(dk); !reflect.DeepEqual(ids, seqCPUs(12)) || callCount(dir) != 1 {
		t.Fatalf("same Docker: %v, %d checks", ids, callCount(dir))
	}
	// The VM shrank to 8 CPUs.
	os.WriteFile(answer, []byte("0-7"), 0o644)
	dk = newDK(8, "29.2.1", dk)
	if ids := read(dk); !reflect.DeepEqual(ids, seqCPUs(8)) || callCount(dir) != 2 {
		t.Fatalf("resized: %v, %d checks", ids, callCount(dir))
	}
	// A new engine: read again.
	dk = newDK(8, "29.3.0", dk)
	read(dk)
	if callCount(dir) != 3 {
		t.Fatalf("new engine: %d checks", callCount(dir))
	}
}
