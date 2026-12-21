package metrics

import (
	"context"
	"errors"
	"fmt"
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
	var lines []string
	p := newProberWith(Options{RuntimeHelper: "kran-sync", Logf: func(f string, a ...any) {
		if logs != nil {
			*logs = append(*logs, fmt.Sprintf(f, a...))
		}
		lines = append(lines, fmt.Sprintf(f, a...))
	}}, fr.run)
	probeLines[p.docker] = &lines
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.goos = "linux" // a test machine's own OS must not decide what is read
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
	want := proto.RuntimeInside{Time: *now, MemTotal: 32 << 30, MemAvailable: 20 << 30, MemFree: 1 << 30,
		VMWhy: "kran reads what a VM holds only on macOS"}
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

// No helper container runs (no container job synced a slot yet): the read
// fails, there is no reading, the log says so once, and the read is tried
// again with a growing pause instead of every few seconds.
func TestInsideReadingNeedsTheHelper(t *testing.T) {
	var logs []string
	fr := &fakeRunner{
		out: map[string]string{"info --format": insideEngineInfo, "stats --no-stream": "kran-job-abc\t250.00%\t512MiB / 16GiB\n"},
		err: map[string]error{"exec kran-sync": errors.New("exit status 1: Error response from daemon: No such container: kran-sync")},
	}
	d, now := insideProbe(t, fr, &logs)
	for i := 0; i < 24; i++ { // two minutes
		d.refresh(context.Background())
		*now = now.Add(dockerStatsEvery)
	}
	if rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); !ok || rm.Inside != nil {
		t.Fatalf("rm = %+v ok=%v", rm, ok)
	}
	if n := fr.count("exec"); n < 2 || n > 6 {
		t.Fatalf("docker exec ran %d times in two minutes without a helper, want a few (backoff)", n)
	}
	if n := countLogs(logs, "not measured from inside"); n != 1 {
		t.Fatalf("logged %d times: %v", n, logs)
	}
	if !strings.Contains(strings.Join(d.logged(), "\n"), "its helper container kran-sync is not running") {
		t.Fatalf("the log does not name the missing helper: %v", d.logged())
	}
}

// The read does not wait for a container listing: a slow or failing
// `docker stats` does not take the reading away.
func TestInsideReadingDoesNotNeedTheContainerListing(t *testing.T) {
	fr := &fakeRunner{
		out: map[string]string{"info --format": insideEngineInfo, "exec kran-sync cat /proc/meminfo": insideMeminfo},
		err: map[string]error{"stats --no-stream": errors.New("docker: signal: killed")},
	}
	d, now := insideProbe(t, fr, nil)
	d.refresh(context.Background())
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm.Inside == nil {
		t.Fatal("no reading although the helper answers")
	}
}

// An overloaded node paces its other probes down to one per 30 s. The
// reading keeps its interval: it counts for 15 s, so a paced reading would
// count half the time and the node would switch between the two rules.
func TestInsideReadingKeepsItsIntervalUnderLoad(t *testing.T) {
	var logs []string
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
	}}
	d, now := insideProbe(t, fr, &logs)
	d.p.stressed.Store(true)
	missing := 0
	for i := 0; i < 48; i++ { // four minutes, a host sample every 5 s
		d.refresh(context.Background())
		if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now}); rm.Inside == nil {
			missing++
		}
		*now = now.Add(dockerStatsEvery)
	}
	if missing != 0 {
		t.Fatalf("under load the reading was missing in %d of 48 samples", missing)
	}
	if n := fr.count("exec kran-sync cat /proc/meminfo"); n != 48 {
		t.Fatalf("read %d times in 48 intervals", n)
	}
	// The runtime's disk is read every 30 s at most.
	if n := fr.count("exec kran-sync df"); n > 9 {
		t.Fatalf("the runtime's disk was read %d times in four minutes", n)
	}
	// The container listing, which only feeds a display figure, stays paced.
	if n := fr.count("stats --no-stream"); n > 9 {
		t.Fatalf("docker stats ran %d times in four minutes under load", n)
	}
	if n := countLogs(logs, "measured from inside"); n != 1 {
		t.Fatalf("a steady reading logged %d lines: %v", n, logs)
	}
}

// When readings stop coming, the last one counts until it is too old; the
// log says when it stops counting and when a reading counts again, once each.
func TestInsideReadingAgingIsLogged(t *testing.T) {
	var logs []string
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
	}}
	d, now := insideProbe(t, fr, &logs)
	sample := func() *proto.RuntimeInside {
		rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now})
		return rm.Inside
	}
	d.refresh(context.Background())
	if sample() == nil {
		t.Fatal("no first reading")
	}
	// The engine hangs: no refresh comes back, host samples go on every 2 s.
	for i := 0; i < 10; i++ {
		*now = now.Add(2 * time.Second)
		in := sample()
		if age := now.Sub(d.insideAt()); (age <= proto.RuntimeInsideFresh) != (in != nil) {
			t.Fatalf("a reading %s old: published=%v", age, in != nil)
		}
	}
	if n := countLogs(logs, "no longer measured from inside"); n != 1 {
		t.Fatalf("aging out logged %d times: %v", n, logs)
	}
	if !strings.Contains(strings.Join(d.logged(), "\n"), "its last reading is 16s old") {
		t.Fatalf("the log does not say how old the reading is: %v", d.logged())
	}
	d.refresh(context.Background())
	if sample() == nil {
		t.Fatal("no reading after the engine answers again")
	}
	if n := countLogs(logs, "runtime measured from inside"); n != 2 {
		t.Fatalf("the returning reading logged %d lines in all: %v", n, logs)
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
	if a, b := countLogs(logs, "no longer measured from inside"), countLogs(logs, "runtime measured from inside"); a != 1 || b != 2 {
		t.Fatalf("log lines: %d no longer measured, %d measured: %v", a, b, logs)
	}
	if !strings.Contains(strings.Join(d.logged(), "\n"), "signal: killed") {
		t.Fatalf("the log does not say why the reading stopped: %v", d.logged())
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

// probeLines holds each test probe's log lines as written.
var probeLines = map[*dockerProbe]*[]string{}

// logged returns the probe's log lines as written (tests).
func (d *dockerProbe) logged() []string { return *probeLines[d] }

// insideAt is when the last reading was taken.
func (d *dockerProbe) insideAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inside == nil {
		return time.Time{}
	}
	return d.inside.Time
}

// The runtime's own disk under the job workspaces is read beside its
// memory (SPEC §6.3: a Mac's VM disk filled up while the Mac had room), at
// most every proto.RuntimeDiskEvery, the last good figures standing in
// between and for up to three intervals after reads fail.
func TestInsideReadingCarriesTheRuntimeDisk(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
		"exec kran-sync df -B1 --output=avail,size /kran/slots": "   Avail      Size\n5368709120 171798691840\n",
	}}
	d, now := insideProbe(t, fr, nil)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now})
	if rm.Inside == nil || rm.Inside.DiskFree != 5<<30 || rm.Inside.DiskTotal != 160<<30 {
		t.Fatalf("inside = %+v, want 5 GiB of 160 GiB free on the runtime's disk", rm.Inside)
	}
	if free, short := rm.Inside.DiskShort(); !short || free != 5<<30 {
		t.Fatalf("disk short %v (%d free), want short below the 10-GiB floor", short, free)
	}
	if got := parseDFOrZero(" Avail Size\n1 2\n"); got != [2]int64{1, 2} {
		t.Fatalf("parse: %v", got)
	}
	if _, _, err := parseDFAvailSize("garbage"); err == nil {
		t.Fatal("garbage parsed")
	}
}

func parseDFOrZero(s string) [2]int64 {
	f, t, err := parseDFAvailSize(s)
	if err != nil {
		return [2]int64{}
	}
	return [2]int64{f, t}
}

// A df that fails leaves the last good figures for up to three intervals,
// then none (review): the memory reading stays good throughout.
func TestInsideDiskKeepsItsLastFigureForThreeIntervals(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": insideMeminfo,
		"exec kran-sync df -B1 --output=avail,size /kran/slots": "Avail Size\n5368709120 171798691840\n",
	}}
	d, now := insideProbe(t, fr, nil)
	d.refresh(context.Background())
	fr.mu.Lock()
	fr.err = map[string]error{"exec kran-sync df": errors.New("exit status 1: df: /kran/slots: No such file or directory")}
	fr.mu.Unlock()
	start := *now
	for _, tc := range []struct {
		after time.Duration
		want  int64
	}{{proto.RuntimeDiskEvery, 5 << 30}, {3 * proto.RuntimeDiskEvery, 5 << 30}, {3*proto.RuntimeDiskEvery + dockerStatsEvery, 0}} {
		*now = start.Add(tc.after)
		d.refresh(context.Background())
		rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: *now})
		if rm.Inside == nil {
			t.Fatalf("after %s: no memory reading (a failed df must not cost it)", tc.after)
		}
		if tc.want != 0 && !rm.Inside.DiskReadAt.Equal(start) {
			t.Fatalf("cached df got a new timestamp: %v", rm.Inside.DiskReadAt)
		}
		if rm.Inside.DiskFree != tc.want {
			t.Fatalf("after %s: disk free %d, want %d", tc.after, rm.Inside.DiskFree, tc.want)
		}
	}
}
