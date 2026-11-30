package execenv

import (
	"reflect"
	"strings"
	"testing"
)

// The CPU pool keeps the machine's reserve, rounded up to whole CPUs, on
// the lowest-numbered CPUs and gives kran the rest; a VM no larger than
// the host less its reserve (a Mac's Docker VM) needs no cpuset.
func TestPoolFor(t *testing.T) {
	seq := func(n int) []int { return runtimeCPUIDs(n, nil) }
	for _, c := range []struct {
		name    string
		ids     []int
		host    int
		reserve float64
		want    cpuPool
	}{
		{"linux 24, reserve 6", seq(24), 24, 6, cpuPool{Set: "6-23", N: 18}},
		{"linux 16, reserve 4", seq(16), 16, 4, cpuPool{Set: "4-15", N: 12}},
		{"no reserve", seq(16), 16, 0, cpuPool{}},
		{"reserve 2.5 keeps 3", seq(8), 8, 2.5, cpuPool{Set: "3-7", N: 5}},
		{"reserve of all but nothing keeps one for kran", seq(4), 4, 9, cpuPool{Set: "3", N: 1}},
		{"VM 24 on host 28, reserve 4", seq(24), 28, 4, cpuPool{}},
		{"VM 12 on host 14, reserve 1", seq(12), 14, 1, cpuPool{}},
		{"VM 11 on host 12, reserve 1", seq(11), 12, 1, cpuPool{}},
		{"VM 12 on host 12, reserve 2", seq(12), 12, 2, cpuPool{Set: "2-11", N: 10}},
		{"holes in the online list", []int{0, 1, 2, 3, 8, 9, 10, 11}, 8, 2, cpuPool{Set: "2-3,8-11", N: 6}},
		{"nothing known", nil, 8, 2, cpuPool{}},
	} {
		if got := poolFor(c.ids, c.host, c.reserve); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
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

// Weights in proportion to the ask: under contention the kernel divides
// the pool by them, so a job asked for 16 beside one asked for 4 gets four
// fifths; a niced job weighs a quarter per CPU; a job that asked for less
// than one CPU (or nothing) weighs one CPU.
func TestCPUShares(t *testing.T) {
	for _, c := range []struct {
		ask   float64
		niced bool
		want  int
	}{{4, false, 4096}, {16, false, 16384}, {4, true, 1024}, {16, true, 4096}, {1, true, 256}, {0.3, false, 1024}, {0, true, 256}, {1000, false, 262144}} {
		if got := cpuShares(c.ask, c.niced); got != c.want {
			t.Errorf("ask %v niced %v: %d, want %d", c.ask, c.niced, got, c.want)
		}
	}
	gate, other := cpuShares(16, true), cpuShares(4, true)
	if share := float64(gate) / float64(gate+other) * 24; share < 16 {
		t.Errorf("a job asked for 16 beside one asked for 4 on 24 CPUs gets %.1f", share)
	}
}

// A container job's CPU arguments: with the pool no --cpus of its own, a
// weight by its ask and the shared cpuset; where Docker cannot set a
// cpuset, the pool's size per job; "ask" mode exactly as before.
func TestCtrCPUArgs(t *testing.T) {
	for _, c := range []struct {
		name string
		spec superSpec
		want []string
	}{
		{"pool with cpuset, niced", superSpec{CPUs: 4, Nice: 10, CPUSet: "6-23"}, []string{"--cpu-shares", "1024", "--cpuset-cpus", "6-23"}},
		{"pool, the runtime is the bound (a Mac VM)", superSpec{CPUs: 16, Nice: 10}, []string{"--cpu-shares", "4096"}},
		{"pool without cpuset support", superSpec{CPUs: 2, CPUPoolMax: 18}, []string{"--cpu-shares", "2048", "--cpus", "18.00"}},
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

// planCPUs: "ask" caps at the ask; otherwise the pool from the runtime's
// CPUs and the reserve, as a cpuset where Docker can set one, else the
// pool's size per job.
func TestPlanCPUs(t *testing.T) {
	ids := runtimeCPUIDs(24, nil)
	for _, c := range []struct {
		name    string
		mode    string
		reserve float64
		host    int
		cpuset  bool
		want    superSpec
	}{
		{"ask", "ask", 6, 24, true, superSpec{CPUAskCap: true}},
		{"pool, cpuset", "", 6, 24, true, superSpec{CPUSet: "6-23"}},
		{"pool named", "pool", 6, 24, true, superSpec{CPUSet: "6-23"}},
		{"pool, no cpuset support", "pool", 6, 24, false, superSpec{CPUPoolMax: 18}},
		{"pool, VM within the host less its reserve", "", 4, 28, true, superSpec{}},
		{"pool, no reserve", "", 0, 24, false, superSpec{}},
	} {
		spec := superSpec{CPUSet: "stale", CPUPoolMax: 3}
		planCPUs(&spec, c.mode, c.reserve, ids, c.host, c.cpuset)
		if !reflect.DeepEqual(spec, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, spec, c.want)
		}
	}
}

func TestCPUsAskEnv(t *testing.T) {
	for ask, want := range map[float64]string{4: "4", 1.5: "1.5", 0: "0", -1: "0"} {
		if got := cpusAskEnv(ask); got != want {
			t.Errorf("%v: %q, want %q", ask, got, want)
		}
	}
}
