package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
)

// macbookTemp is the node of 2026-11-27 17:15Z: a Mac of 48 GiB whose
// krunkit VM of 35.2 GiB runs one job and holds 23.4 GiB of page cache.
func vmReturnSample(level string, fileCache int64, mod func(*proto.RuntimeInside)) (proto.NodeInfo, proto.NodeMetrics) {
	now := time.Date(2026, 11, 27, 17, 15, 20, 0, time.UTC)
	info := proto.NodeInfo{OS: "darwin", MemTotal: 48 << 30}
	in := &proto.RuntimeInside{Time: now.Add(-2 * time.Second), MemTotal: 36867356 << 10, MemAvailable: 32403064 << 10,
		MemFree: 4848676 << 10, FileCache: fileCache, VMReturnsFree: true}
	if mod != nil {
		mod(in)
	}
	m := proto.NodeMetrics{Time: now, MemAvailable: 13 << 30, MemPressure: 49, MemPressureMeasured: true, MemPressureLevel: level,
		Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {Inside: in}}}
	return info, m
}

func TestPlanVMReturn(t *testing.T) {
	const gib = int64(1) << 30
	vm := int64(36867356) << 10
	cache := int64(5063892+18496168) << 10 // Active(file) + Inactive(file), 23.4 GiB
	for name, c := range map[string]struct {
		level       string
		cache       int64
		mod         func(*proto.RuntimeInside)
		lastCompact time.Duration // ago; 0: never
		reclaim     int64
		compact     bool
	}{
		// The case of the day: the Mac at warn, so the guest keeps a 32nd.
		"host short: the cache beyond a 32nd, at most a step":          {level: proto.MemLevelWarn, cache: cache, reclaim: 8 * gib, compact: true},
		"host short, the last step":                                    {level: proto.MemLevelWarn, cache: vm/32 + 3*gib, reclaim: 3 * gib, compact: true},
		"host short, too little to reclaim, free memory left: compact": {level: proto.MemLevelWarn, cache: vm/32 + 100<<20, compact: true},
		"host short, compacted a minute ago":                           {level: proto.MemLevelWarn, cache: vm / 32, lastCompact: time.Minute},
		"host short, compacted long ago":                               {level: proto.MemLevelWarn, cache: vm / 32, lastCompact: 6 * time.Minute, compact: true},
		"host short, the guest's free memory is small": {level: proto.MemLevelWarn, cache: vm / 32,
			mod: func(in *proto.RuntimeInside) { in.MemFree = 512 << 20 }},
		// The host is fine: the guest keeps a quarter.
		"host fine: the cache beyond a quarter":   {level: proto.MemLevelNormal, cache: vm/4 + 5*gib, reclaim: 5 * gib, compact: true},
		"host fine: less than a GiB beyond it":    {level: proto.MemLevelNormal, cache: vm/4 + gib - 1},
		"host fine: within a quarter, no compact": {level: proto.MemLevelNormal, cache: vm / 8},
		// Never where it gives the host nothing, or would swap.
		"a VM that keeps what it frees": {level: proto.MemLevelWarn, cache: cache,
			mod: func(in *proto.RuntimeInside) { in.VMReturnsFree = false }},
		"a guest with swap": {level: proto.MemLevelWarn, cache: cache,
			mod: func(in *proto.RuntimeInside) { in.SwapTotal = 2 * gib }},
		"a stale reading": {level: proto.MemLevelWarn, cache: cache,
			mod: func(in *proto.RuntimeInside) { in.Time = in.Time.Add(-time.Minute) }},
	} {
		t.Run(name, func(t *testing.T) {
			info, m := vmReturnSample(c.level, c.cache, c.mod)
			var last time.Time
			if c.lastCompact > 0 {
				last = m.Time.Add(-c.lastCompact)
			}
			st := planVMReturn(info, m, 1<<30, last, m.Time)
			if st.reclaim != c.reclaim || st.compact != c.compact {
				t.Errorf("plan = %+v, want reclaim %d MiB, compact %v", st, c.reclaim>>20, c.compact)
			}
			if st.short != (c.level == proto.MemLevelWarn) && !st.none() {
				t.Errorf("plan = %+v: short must follow the host's verdict %q", st, c.level)
			}
		})
	}
	// No reading of the container runtime at all.
	info, m := vmReturnSample(proto.MemLevelWarn, cache, nil)
	delete(m.Runtimes, proto.RuntimeContainer)
	if st := planVMReturn(info, m, 1<<30, time.Time{}, m.Time); !st.none() {
		t.Errorf("no reading: plan = %+v", st)
	}
}

// The host counts as short by the test the guard uses: under its reserve
// too, not only at macOS's warn.
func TestPlanVMReturnShortBelowTheReserve(t *testing.T) {
	info, m := vmReturnSample(proto.MemLevelNormal, 20<<30, nil)
	m.MemPressure = 10
	if st := planVMReturn(info, m, 1<<30, time.Time{}, m.Time); st.short {
		t.Fatalf("13 GiB available above a 1 GiB reserve at normal is not short: %+v", st)
	}
	if st := planVMReturn(info, m, 16<<30, time.Time{}, m.Time); !st.short || st.reclaim != 8<<30 {
		t.Fatalf("below a 16 GiB reserve the host is short: %+v", st)
	}
}

func TestVMReturnSumLine(t *testing.T) {
	var s vmReturnSum
	s.add(vmReturnStep{reclaim: 8 << 30, compact: true, short: true}, execenv.VMReturn{FreeBefore: 4 << 30, FreeAfter: 12 << 30})
	s.add(vmReturnStep{reclaim: 2 << 30, compact: true}, execenv.VMReturn{FreeBefore: 12 << 30, FreeAfter: 11 << 30})
	s.failed, s.lastErr = 1, "docker run: exit status 125"
	got := s.line()
	for _, want := range []string{"2 step(s)", "1 while the host was short", "10240 MiB asked", "grew by 8192 MiB", "1 step(s) failed, the last: docker run: exit status 125"} {
		if !strings.Contains(got, want) {
			t.Errorf("log line %q lacks %q", got, want)
		}
	}
}
