package metrics

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The engine reports 32 GiB (33554432 kB); the helper container reads the
// same kernel's /proc/meminfo.
const (
	insideEngineInfo = "16 34359738368\n"
	insideMeminfo    = "MemTotal:       33554432 kB\nMemFree:         1048576 kB\nMemAvailable:   20971520 kB\nBuffers:          123456 kB\n"
	insideStats      = "kran-sync\t0.00%\t2MiB / 32GiB\nkran-job-abc\t250.00%\t512MiB / 16GiB\n"
)

// insideProbe is a docker probe of an engine with memory of its own whose
// helper container is named kran-sync.
func insideProbe(t *testing.T, fr *fakeRunner, logs *[]string) (*dockerProbe, *time.Time) {
	t.Helper()
	p := newProberWith(Options{RuntimeHelper: "kran-sync", Logf: func(f string, a ...any) {
		if logs != nil {
			*logs = append(*logs, f)
		}
	}}, fr.run)
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.lookup = func() string { return "/usr/local/bin/docker" }
	return d, &now
}

// A runtime with memory of its own is read from inside: its kernel's
// total, available and free memory, with the time of the reading.
func TestInsideReadingOfRuntimeWithOwnMemory(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
	}}
	d, now := insideProbe(t, fr, nil)
	d.refresh(context.Background())
	rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: *now})
	if !ok || rm.Inside == nil {
		t.Fatalf("rm = %+v, want a reading from inside", rm)
	}
	want := proto.RuntimeInside{Time: *now, MemTotal: 32 << 30, MemAvailable: 20 << 30, MemFree: 1 << 30}
	if *rm.Inside != want {
		t.Fatalf("inside = %+v, want %+v", *rm.Inside, want)
	}
	// The figure from before is still what it was: older schedulers read it.
	if wantAvail := int64(32<<30) - 2<<20 - 512<<20; rm.MemAvailable != wantAvail {
		t.Fatalf("mem_available = %d, want %d", rm.MemAvailable, wantAvail)
	}
	// A reading older than the limit is not published.
	rm, _ = d.runtimeMetrics(proto.NodeMetrics{Time: now.Add(proto.RuntimeInsideFresh + time.Second)})
	if rm.Inside != nil {
		t.Fatalf("stale reading published: %+v", rm.Inside)
	}
	// A sample must not share the probe's copy.
	rm, _ = d.runtimeMetrics(proto.NodeMetrics{Time: *now})
	rm.Inside.MemFree = 0
	if rm2, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm2.Inside.MemFree != 1<<30 {
		t.Fatal("the reading is shared between samples")
	}
}

// No helper container runs (no container job synced a slot yet): nothing
// is executed for a reading, there is none, and the log says so once.
func TestInsideReadingNeedsTheHelper(t *testing.T) {
	var logs []string
	fr := &fakeRunner{out: map[string]string{
		"info --format":     insideEngineInfo,
		"stats --no-stream": "kran-job-abc\t250.00%\t512MiB / 16GiB\n",
	}}
	d, now := insideProbe(t, fr, &logs)
	for i := 0; i < 3; i++ {
		d.refresh(context.Background())
		*now = now.Add(dockerStatsEvery)
	}
	if rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); !ok || rm.Inside != nil {
		t.Fatalf("rm = %+v ok=%v", rm, ok)
	}
	if n := fr.count("exec"); n != 0 {
		t.Fatalf("docker exec ran %d times without a helper", n)
	}
	if n := countLogs(logs, "not measured from inside"); n != 1 {
		t.Fatalf("logged %d times: %v", n, logs)
	}
}

// A helper that sees another kernel's (or a filtered) /proc proves nothing
// about the engine's memory.
func TestInsideReadingMustBeTheEnginesKernel(t *testing.T) {
	var logs []string
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": strings.Replace(insideMeminfo, "33554432", "8388608", 1),
	}}
	d, now := insideProbe(t, fr, &logs)
	d.refresh(context.Background())
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm.Inside != nil {
		t.Fatalf("a reading of another kernel was published: %+v", rm.Inside)
	}
	if n := countLogs(logs, "not measured from inside"); n != 1 {
		t.Fatalf("logged %d times: %v", n, logs)
	}
}

// A failed read leaves no reading once the last one is too old; it is
// retried with a backoff, and a reading that comes back is logged.
func TestInsideReadingFailureAndRecovery(t *testing.T) {
	var logs []string
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
	}}
	d, now := insideProbe(t, fr, &logs)
	d.refresh(context.Background())
	fr.mu.Lock()
	fr.err = map[string]error{"exec kran-sync": errors.New("docker: signal: killed")}
	fr.mu.Unlock()
	*now = now.Add(dockerStatsEvery)
	d.refresh(context.Background())
	// The earlier reading is still fresh for a sample taken now …
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm.Inside == nil {
		t.Fatal("a 5 s old reading was dropped")
	}
	// … and gone once it is too old.
	*now = now.Add(proto.RuntimeInsideFresh)
	d.refresh(context.Background())
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm.Inside != nil {
		t.Fatalf("stale reading published after a failed read: %+v", rm.Inside)
	}
	fr.mu.Lock()
	fr.err = nil
	fr.mu.Unlock()
	*now = now.Add(time.Minute)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now})
	if rm.Inside == nil || !rm.Inside.Time.Equal(*now) {
		t.Fatalf("no new reading after the read works again: %+v", rm.Inside)
	}
	if a, b := countLogs(logs, "not measured from inside"), countLogs(logs, "runtime measured from inside"); a != 1 || b != 2 {
		t.Fatalf("log lines: %d not measured, %d measured: %v", a, b, logs)
	}
}

// An engine on the host's own kernel reports the host's total memory: it
// is not read from inside and gets no reading, on any host OS.
func TestInsideReadingNotForEngineOnHostKernel(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"info --format": insideEngineInfo}}
	d, now := insideProbe(t, fr, nil)
	d.vm = false
	d.hostMem = func() int64 { return 32 << 30 }
	d.refresh(context.Background())
	rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: *now, CPUBusy: 0.4, MemAvailable: 20 << 30})
	if !ok || rm.Inside != nil || rm.MemAvailable != 20<<30 || rm.CPUBusy != 0.4 {
		t.Fatalf("rm = %+v ok=%v", rm, ok)
	}
	if fr.count("stats")+fr.count("exec") != 0 {
		t.Fatalf("an engine on the host's kernel was polled: %v", fr.calls)
	}
}

// What decides is the engine's total against the host's, not the host's
// OS: an engine with another total has memory of its own on a Linux host too.
func TestInsideReadingForEngineWithOtherTotalThanHost(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
	}}
	d, now := insideProbe(t, fr, nil)
	d.vm = false
	d.hostMem = func() int64 { return 128 << 30 }
	d.refresh(context.Background())
	rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: *now, MemAvailable: 100 << 30})
	if !ok || rm.Inside == nil || rm.Inside.MemFree != 1<<30 {
		t.Fatalf("rm = %+v ok=%v", rm, ok)
	}
	if want := int64(32<<30) - 2<<20 - 512<<20; rm.MemAvailable != want {
		t.Fatalf("mem_available = %d, want the engine's own %d, not the host's", rm.MemAvailable, want)
	}
}

func countLogs(logs []string, sub string) int {
	n := 0
	for _, l := range logs {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}
