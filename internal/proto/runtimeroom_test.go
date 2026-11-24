package proto

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The fields this rule adds are additions: an older reader ignores them
// and reads every field it knows unchanged; a newer reader of an older
// writer finds them absent and falls back (SPEC §6.3, mixed versions).

// oldRuntimeMetrics and oldNodeState are the shapes before the additions.
type oldRuntimeMetrics struct {
	CPUBusy      float64 `json:"cpu_busy"`
	MemAvailable int64   `json:"mem_available"`
}

type oldNodeState struct {
	Metrics struct {
		MemAvailable int64                             `json:"mem_available"`
		Runtimes     map[RuntimeKind]oldRuntimeMetrics `json:"runtimes,omitempty"`
	} `json:"metrics"`
	Free Resources `json:"free"`
}

func TestRuntimeRoomFieldsAreAdditionsForOlderReaders(t *testing.T) {
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	ns := NodeState{
		Metrics: NodeMetrics{Time: at, MemAvailable: 20 << 30, Runtimes: map[RuntimeKind]RuntimeMetrics{
			RuntimeContainer: {CPUBusy: 0.25, MemAvailable: 30 << 30,
				Inside: &RuntimeInside{Time: at, MemTotal: 32 << 30, MemAvailable: 28 << 30, MemFree: 1 << 30}},
		}},
		Free:          Resources{CPUs: 8, Mem: 12 << 30},
		FreeByRuntime: map[RuntimeKind]Resources{RuntimeContainer: {CPUs: 6, Mem: 21 << 30}},
		RuntimeGuard:  map[RuntimeKind]string{RuntimeContainer: "not measured from inside"},
	}
	compressed := int64(3 << 30)
	ns.Metrics.MemCompressed, ns.Metrics.MemPressureMeasured = &compressed, true
	b, err := json.Marshal(ns)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{`"free_by_runtime"`, `"inside"`, `"mem_free"`, `"runtime_guard"`, `"mem_compressed":3221225472`, `"mem_pressure_measured":true`} {
		if !strings.Contains(string(b), name) {
			t.Errorf("field %s missing in %s", name, b)
		}
	}
	var old oldNodeState
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatalf("an older reader fails on the new fields: %v", err)
	}
	if old.Free != ns.Free || old.Metrics.MemAvailable != 20<<30 ||
		old.Metrics.Runtimes[RuntimeContainer] != (oldRuntimeMetrics{CPUBusy: 0.25, MemAvailable: 30 << 30}) {
		t.Errorf("an older reader reads other values: %+v", old)
	}
}

func TestRuntimeRoomFieldsAbsentFromOlderWriters(t *testing.T) {
	var old oldNodeState
	old.Free = Resources{CPUs: 8, Mem: 12 << 30}
	old.Metrics.Runtimes = map[RuntimeKind]oldRuntimeMetrics{RuntimeContainer: {CPUBusy: 0.25, MemAvailable: 30 << 30}}
	b, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var ns NodeState
	if err := json.Unmarshal(b, &ns); err != nil {
		t.Fatal(err)
	}
	rm := ns.Metrics.Runtimes[RuntimeContainer]
	if rm.Inside != nil || rm.Inside.Good(time.Now()) || ns.FreeByRuntime != nil || ns.Free != old.Free || rm.MemAvailable != 30<<30 ||
		ns.RuntimeGuard != nil || ns.Metrics.MemCompressed != nil || ns.Metrics.MemPressureMeasured {
		t.Errorf("a newer reader of an older node: %+v", ns)
	}
	// A node that reports nothing for a runtime with memory of its own
	// writes no empty objects either.
	out, _ := json.Marshal(NodeState{Metrics: NodeMetrics{Runtimes: map[RuntimeKind]RuntimeMetrics{RuntimeContainer: {}}}})
	for _, name := range []string{"free_by_runtime", "inside", "runtime_guard", "mem_compressed", "mem_pressure_measured"} {
		if strings.Contains(string(out), name) {
			t.Errorf("empty %s written: %s", name, out)
		}
	}
}

func TestRuntimeInsideGood(t *testing.T) {
	at := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	in := &RuntimeInside{Time: at, MemTotal: 1 << 30}
	for _, c := range []struct {
		name string
		in   *RuntimeInside
		at   time.Time
		want bool
	}{
		{"none", nil, at, false},
		{"same moment", in, at, true},
		{"at the limit", in, at.Add(RuntimeInsideFresh), true},
		{"past the limit", in, at.Add(RuntimeInsideFresh + time.Nanosecond), false},
		{"taken while the sample was made", in, at.Add(-RuntimeInsideAhead), true},
		{"from a clock ahead of the sample", in, at.Add(-RuntimeInsideAhead - time.Nanosecond), false},
		{"without a time", &RuntimeInside{MemTotal: 1 << 30}, at, false},
		{"without a total", &RuntimeInside{Time: at}, at, false},
	} {
		if got := c.in.Good(c.at); got != c.want {
			t.Errorf("%s: Good = %v, want %v", c.name, got, c.want)
		}
	}
}

// Memory of its own is decided by what the engine reports against the
// host, for any host OS.
func TestRuntimeOwnMemory(t *testing.T) {
	host := NodeInfo{OS: "linux", MemTotal: 64 << 30}
	for _, c := range []struct {
		name string
		rt   Runtime
		host NodeInfo
		want bool
	}{
		{"native", Runtime{Kind: RuntimeNative, OS: "linux", Mem: 64 << 30}, host, false},
		{"native of another size (never a VM)", Runtime{Kind: RuntimeNative, OS: "linux", Mem: 1 << 30}, host, false},
		{"container on the host's kernel", Runtime{Kind: RuntimeContainer, OS: "linux", Mem: 64 << 30}, host, false},
		{"container with another total", Runtime{Kind: RuntimeContainer, OS: "linux", Mem: 16 << 30}, host, true},
		{"container of another OS", Runtime{Kind: RuntimeContainer, OS: "linux", Mem: 64 << 30}, NodeInfo{OS: "darwin", MemTotal: 64 << 30}, true},
		{"container not probed yet", Runtime{Kind: RuntimeContainer, OS: "linux"}, host, false},
		{"host not probed yet", Runtime{Kind: RuntimeContainer, OS: "linux", Mem: 16 << 30}, NodeInfo{OS: "linux"}, false},
	} {
		if got := c.rt.OwnMemory(c.host); got != c.want {
			t.Errorf("%s: OwnMemory = %v, want %v", c.name, got, c.want)
		}
	}
}

// What can be new to the host: the free memory the VM never touched (with
// margin for the guest kernel's share), and what the host compressed of it.
func TestRuntimeInsideVMNewToHost(t *testing.T) {
	const gib = int64(1) << 30
	in := &RuntimeInside{MemTotal: 6 * gib, MemFree: 5 * gib, VMTouched: 2 * gib, VMCompressed: gib / 4}
	// untouched 4 + margin 0.5 = 4.5 (at most the 5 free) + 0.25 compressed
	if g, ok := in.VMNewToHost(gib / 2); !ok || g != 4*gib+gib/2+gib/4 {
		t.Errorf("grow = %d %v", g, ok)
	}
	in.VMTouched = 7 * gib // fully grown: only the margin and the compressed part
	if g, _ := in.VMNewToHost(gib / 2); g != gib/2+gib/4 {
		t.Errorf("grow = %d", g)
	}
	in.VMTouched, in.MemFree = gib, gib/2 // never more untouched than free
	if g, _ := in.VMNewToHost(0); g != gib/2+gib/4 {
		t.Errorf("grow = %d", g)
	}
	in.VMTouched = 0
	if _, ok := in.VMNewToHost(0); ok {
		t.Error("a reading without vm_touched counts")
	}
	var none *RuntimeInside
	if _, ok := none.VMNewToHost(0); ok {
		t.Error("nil counts")
	}
	b, _ := json.Marshal(RuntimeInside{MemTotal: 1})
	if strings.Contains(string(b), "vm_touched") {
		t.Errorf("an unread figure is sent: %s", b)
	}
}

// The two kinds of page apart: VMNewToHost is their sum.
func TestRuntimeInsideVMNewToHostParts(t *testing.T) {
	const gib = int64(1) << 30
	in := &RuntimeInside{MemTotal: 6 * gib, MemFree: 5 * gib, VMTouched: 2 * gib, VMCompressed: gib / 4}
	u, c, ok := in.VMNewToHostParts(gib / 2)
	if !ok || u != 4*gib+gib/2 || c != gib/4 {
		t.Errorf("parts = %d %d %v", u, c, ok)
	}
	if g, _ := in.VMNewToHost(gib / 2); g != u+c {
		t.Errorf("sum = %d", g)
	}
}
