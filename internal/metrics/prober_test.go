package metrics

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// fakeRunner answers commands by matching the joined argv against prefixes.
type fakeRunner struct {
	mu    sync.Mutex
	out   map[string]string
	err   map[string]error
	calls []string
}

func (f *fakeRunner) run(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, error) {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, cmd)
	for k, e := range f.err {
		if strings.Contains(cmd, k) {
			return nil, e
		}
	}
	for k, v := range f.out {
		if strings.Contains(cmd, k) {
			return []byte(v), nil
		}
	}
	return nil, errors.New("fake: unexpected command " + cmd)
}

func (f *fakeRunner) count(sub string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func TestNvidiaGB10Unified(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"--query-gpu": fixtureNvidiaGB10}}
	p := newProberWith(Options{}, fr.run)
	p.nvidia.looked, p.nvidia.path = true, "/usr/bin/nvidia-smi"
	gpus := p.nvidia.probe(context.Background())
	if len(gpus) != 1 || gpus[0] != (proto.GPU{Vendor: "nvidia", Model: "NVIDIA GB10", Unified: true}) {
		t.Fatalf("gpus = %+v", gpus)
	}
	var m proto.NodeMetrics
	p.nvidia.sample(context.Background(), &m, false)
	if !near(m.GPUUtil, 0.06) || m.GPUMemUsed != 0 {
		t.Fatalf("metrics = %+v", m)
	}
}

func TestNvidiaAbsentOrFailing(t *testing.T) {
	var logs []string
	fr := &fakeRunner{err: map[string]error{"--query-gpu": errors.New("NVIDIA-SMI has failed")}}
	p := newProberWith(Options{Logf: func(f string, a ...any) { logs = append(logs, f) }}, fr.run)
	p.nvidia.looked, p.nvidia.path = true, "/usr/bin/nvidia-smi"
	if g := p.nvidia.probe(context.Background()); g != nil {
		t.Fatalf("gpus = %+v", g)
	}
	p.nvidia.probe(context.Background())
	if len(logs) != 1 {
		t.Fatalf("failure must be logged once, got %d", len(logs))
	}
	var m proto.NodeMetrics
	p.nvidia.sample(context.Background(), &m, false)
	if fr.count("--query-gpu") != 2 {
		t.Fatal("sample must not query when no GPU was found")
	}
	p2 := newProberWith(Options{}, fr.run)
	p2.nvidia.looked = true // no binary
	if g := p2.nvidia.probe(context.Background()); g != nil {
		t.Fatal("no binary means no GPUs")
	}
}

func TestDockerVMRuntimeMetrics(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":     "16 33584394240\n",
		"stats --no-stream": fixtureDockerStats,
	}}
	p := newProberWith(Options{}, fr.run)
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.lookup = func() string { return "/usr/local/bin/docker" }

	if _, ok := d.runtimeMetrics(proto.NodeMetrics{Time: now}); ok {
		t.Fatal("unprobed docker must not report a runtime")
	}
	d.refresh(context.Background())
	rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: now})
	if !ok {
		t.Fatal("docker reachable: want runtime metrics")
	}
	wantCPU := (0.002 + 0.3124 + 2.5) / 16
	wantMem := int64(33584394240) - (bytesOf(71.45*(1<<20)) + bytesOf(1.825*(1<<30)) + 512<<10)
	if !near(rm.CPUBusy, wantCPU) || rm.MemAvailable != wantMem {
		t.Fatalf("rm = %+v, want cpu %v mem %d", rm, wantCPU, wantMem)
	}
	// Stale stats: capacity only.
	rm, _ = d.runtimeMetrics(proto.NodeMetrics{Time: now.Add(time.Minute)})
	if rm.CPUBusy != 0 || rm.MemAvailable != 33584394240 {
		t.Fatalf("stale rm = %+v", rm)
	}
	// docker info is not repeated within dockerInfoEvery.
	d.refresh(context.Background())
	if n := fr.count("info --format"); n != 1 {
		t.Fatalf("docker info ran %d times", n)
	}
	// Container usage served from the fresh aggregate.
	u, err := d.containerUsage(context.Background(), "kran-job-abc", now)
	// (On Linux, docker inspect fails in the fake, so the cgroup lookup
	// falls back to the cached stats too.)
	if err != nil || !near(u.CPUs, 2.5) || u.Mem != 512<<10 {
		t.Fatalf("usage = %+v %v", u, err)
	}
}

func TestDockerUnreachable(t *testing.T) {
	var logs []string
	fr := &fakeRunner{err: map[string]error{"info": errors.New("exit status 1: Cannot connect to the Docker daemon at unix:///var/run/docker.sock")}}
	p := newProberWith(Options{Logf: func(f string, a ...any) { logs = append(logs, f) }}, fr.run)
	p.docker.lookup = func() string { return "/usr/bin/docker" }
	p.docker.refresh(context.Background())
	if _, ok := p.docker.runtimeMetrics(proto.NodeMetrics{}); ok {
		t.Fatal("unreachable docker must not report a runtime")
	}
	if !strings.HasPrefix(p.docker.info.Reason, "Docker not reachable") || len(logs) != 1 {
		t.Fatalf("reason %q logs %v", p.docker.info.Reason, logs)
	}
	if fr.count("stats") != 0 {
		t.Fatal("stats must not run when docker is unreachable")
	}
	if info := probeDocker(context.Background(), fr.run, "", ""); info.Reachable || info.Reason != "docker is not installed" {
		t.Fatalf("info = %+v", info)
	}
}

func TestDockerLinuxUsesHost(t *testing.T) {
	fr := &fakeRunner{out: map[string]string{"info --format": "20 130595991552\n"}}
	p := newProberWith(Options{}, fr.run)
	p.docker.vm = false
	p.docker.lookup = func() string { return "/usr/bin/docker" }
	p.docker.refresh(context.Background())
	rm, ok := p.docker.runtimeMetrics(proto.NodeMetrics{CPUBusy: 0.4, MemAvailable: 50 << 30})
	if !ok || rm.CPUBusy != 0.4 || rm.MemAvailable != 50<<30 {
		t.Fatalf("rm = %+v", rm)
	}
	if fr.count("stats") != 0 {
		t.Fatal("Linux must not poll docker stats")
	}
}

func TestRateTracker(t *testing.T) {
	r := newRateTracker()
	t0 := time.Unix(1000, 0)
	if got := r.cores("a", 10, t0, 5); !near(got, 2) {
		t.Fatalf("first reading averages over age: %v", got)
	}
	if got := r.cores("a", 16, t0.Add(2*time.Second), 0); !near(got, 3) {
		t.Fatalf("delta rate = %v", got)
	}
	if got := r.cores("b", 1, t0, 0); got != 0 {
		t.Fatalf("no age, no history: %v", got)
	}
}

func TestSampleNeverBlocksAndRunExits(t *testing.T) {
	fr := &fakeRunner{err: map[string]error{"": errors.New("no tools in test")}}
	p := newProberWith(Options{StateDir: t.TempDir()}, fr.run)
	p.docker.lookup = func() string { return "" }
	if m := p.Sample(); !m.Time.IsZero() {
		t.Fatal("Sample before Run must be the zero snapshot")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for p.Sample().Time.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("Run did not sample immediately")
		}
		time.Sleep(10 * time.Millisecond)
	}
	m := p.Sample()
	m.Runtimes[proto.RuntimeNative] = proto.RuntimeMetrics{CPUBusy: 99}
	if p.Sample().Runtimes[proto.RuntimeNative].CPUBusy == 99 {
		t.Fatal("Sample must return a copy")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not exit after cancel")
	}
}

func TestJobUsageEmptyRef(t *testing.T) {
	p := newProberWith(Options{}, (&fakeRunner{}).run)
	if _, err := p.JobUsage(UsageRef{}); err == nil {
		t.Fatal("want error")
	}
}

func TestBenchmarkDeterministicWorkload(t *testing.T) {
	a, b := newBenchState(), newBenchState()
	if benchUnit(a, 7) != benchUnit(b, 7) || a.tab != b.tab {
		t.Fatal("workload must be deterministic")
	}
	if r := benchRate(2, 5*time.Millisecond); r <= 0 {
		t.Fatalf("rate = %v", r)
	}
	if got := benchScaleRate(benchCalib); got != 1000 {
		t.Fatalf("scale = %v", got)
	}
}

func TestStatfsNearest(t *testing.T) {
	dir := t.TempDir()
	total, free, err := statfsNearest(dir + "/does/not/exist/yet")
	if err != nil || total <= 0 || free <= 0 || free > total {
		t.Fatalf("total=%d free=%d err=%v", total, free, err)
	}
}

func TestCgroupUsage(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("memory.current", "1073741824\n")
	write("memory.peak", "2147483648\n")
	write("cpu.stat", "usage_usec 4000000\nuser_usec 3000000\nsystem_usec 1000000\n")
	u, err := CgroupStats(dir)
	if err != nil || u.MemCurrent != 1<<30 || u.MemPeak != 2<<30 || !near(u.CPUSeconds, 4) {
		t.Fatalf("stats = %+v %v", u, err)
	}
	p := newProberWith(Options{}, (&fakeRunner{}).run)
	now := time.Now()
	if _, err := p.JobUsage(UsageRef{CgroupPath: dir}); err != nil {
		t.Fatal(err)
	}
	write("cpu.stat", "usage_usec 10000000\n")
	p.now = func() time.Time { return now.Add(3 * time.Second) }
	r, err := p.cgroupUsage(dir, now.Add(3*time.Second))
	if err != nil || r.Mem != 1<<30 || r.CPUs <= 0 {
		t.Fatalf("usage = %+v %v", r, err)
	}
	// Page cache is not use (review 117): 1 GiB current of which 384 MiB
	// file pages, 64 MiB shmem (stays counted).
	write("memory.stat", "anon 603979776\nfile 469762048\nshmem 67108864\nactive_file 134217728\ninactive_file 268435456\n")
	if r, err := p.cgroupUsage(dir, now.Add(4*time.Second)); err != nil || r.Mem != 1<<30-384<<20 {
		t.Fatalf("usage without page cache = %+v %v, want %d", r, err, int64(1<<30-384<<20))
	}
	if _, err := CgroupStats(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("want error for missing group")
	}
}

// TestDockerVMOtherContainers (SPEC §6.3): in a runtime with memory of its
// own, a container a kran job created (kran.created_by) is counted at the
// most it used since it started, at most its memory limit, and at what it
// uses now; kran's own and those no kran job created ("own", the machine's
// service) are not: their use is in the runtime's live reading. A restart
// (a new StartedAt) starts its peak again; a container that went is
// forgotten.
func TestDockerVMOtherContainers(t *testing.T) {
	const pg, job, nolimit = "aaaa1111", "bbbb2222", "cccc3333"
	fr := &fakeRunner{out: map[string]string{"info --format": "8 8305770496\n"}}
	set := func(stats, inspect string) {
		fr.mu.Lock()
		fr.out["stats --no-stream"], fr.out["inspect --format"] = stats, inspect
		fr.mu.Unlock()
	}
	inspect := func(pgStart string) string {
		return pg + "\t\t" + pgStart + "\t4294967296\t0hqjobpg01\n" + job + "\tkran\t2026-11-20T10:00:00Z\t4294967296\t<no value>\n" + nolimit + "\t<no value>\t2026-11-19T08:00:00Z\t0\t<no value>\n"
	}
	p := newProberWith(Options{}, fr.run)
	now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.lookup = func() string { return "/usr/local/bin/docker" }
	step := func(stats string) proto.RuntimeMetrics {
		t.Helper()
		now = now.Add(dockerStatsEvery)
		set(stats, inspect("2026-11-19T18:16:23Z"))
		d.refresh(context.Background())
		rm, ok := d.runtimeMetrics(proto.NodeMetrics{Time: now})
		if !ok {
			t.Fatal("no runtime metrics")
		}
		return rm
	}
	row := func(name, id, use, limit string) string {
		return name + "\t1.00%\t" + use + " / " + limit + "\t" + id + "\n"
	}
	rm := step(row("dbserver", pg, "512MiB", "4GiB") + row("kran-job-1", job, "3GiB", "4GiB") + row("own", nolimit, "100MiB", "7.735GiB"))
	if rm.OthersBooked != 512<<20 || rm.OthersUsed != 512<<20 {
		t.Fatalf("idle: %+v", rm)
	}
	step(row("dbserver", pg, "1.75GiB", "4GiB") + row("kran-job-1", job, "3.5GiB", "4GiB") + row("own", nolimit, "100MiB", "7.735GiB"))
	rm = step(row("dbserver", pg, "600MiB", "4GiB") + row("own", nolimit, "100MiB", "7.735GiB"))
	if rm.OthersBooked != 1792<<20 || rm.OthersUsed != 600<<20 {
		t.Fatalf("after a 1.75 GiB peak: booked %d MiB, used %d MiB; want 1792 and 600", rm.OthersBooked>>20, rm.OthersUsed>>20)
	}
	// One by one, the largest first, with the job that created it through
	// kran's proxy: what kran status shows.
	want := []proto.OtherContainer{{Name: "dbserver", Counted: 1792 << 20, Used: 600 << 20, CreatedBy: "0hqjobpg01"}}
	if !reflect.DeepEqual(rm.Others, want) {
		t.Fatalf("others %+v, want %+v", rm.Others, want)
	}
	// Restarted (StartedAt changes): a new life, its peak starts again.
	now = now.Add(othersInspectEvery)
	set(row("dbserver", pg, "300MiB", "4GiB")+row("own", nolimit, "100MiB", "7.735GiB"), inspect("2026-11-20T15:01:00Z"))
	d.refresh(context.Background())
	rm, _ = d.runtimeMetrics(proto.NodeMetrics{Time: now})
	if rm.OthersBooked != 300<<20 {
		t.Fatalf("after a restart: booked %d MiB, want 300", rm.OthersBooked>>20)
	}
	// A container without a limit is bounded by the runtime's memory; a
	// limit bounds the peak.
	if b, _, _ := sumOthers(map[string]*otherCtr{}, map[string]otherCtr{"x": {limit: 1 << 30, createdBy: "j1"}, "y": {createdBy: "j2"}},
		[]dockerStat{{id: "x", mem: 3 << 30, limit: 1 << 30}, {id: "y", mem: 9 << 30, limit: 8 << 30}}, now, nil, nil, DefaultOthersWindow); b != 9<<30 {
		t.Fatalf("limits: booked %d GiB, want 1 + 8", b>>30)
	}
	// Not read for longer than the figures are kept: the peaks stay, what
	// they use now does not (review O1).
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: now.Add(othersStaleKeep + time.Second)}); rm.OthersBooked != 300<<20 || rm.OthersUsed != 0 || rm.OthersAgeS == 0 {
		t.Fatalf("stale: %+v", rm)
	}
}

// TestOthersUnderStress (the reviewer's probe, review O1): on a stressed
// machine docker stats runs every 30 s; between two reads the test server's
// 1.75 GiB peak stays counted, 5, 10, 20 and 25 s after a read alike.
func TestOthersUnderStress(t *testing.T) {
	const pg = "aaaa1111"
	fr := &fakeRunner{out: map[string]string{"info --format": "8 8305770496\n"}}
	fr.out["stats --no-stream"] = "dbserver\t1.00%\t1.75GiB / 4GiB\t" + pg + "\n"
	fr.out["inspect --format"] = pg + "\t\t2026-11-19T18:16:23Z\t4294967296\t0hqjob1\n"
	p := newProberWith(Options{}, fr.run)
	now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.lookup = func() string { return "/usr/local/bin/docker" }
	d.refresh(context.Background())
	if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: now}); rm.OthersBooked != 1792<<20 {
		t.Fatalf("at the read: %d MiB", rm.OthersBooked>>20)
	}
	p.stressed.Store(true)
	reads := fr.count("stats --no-stream")
	for _, s := range []int{5, 10, 20, 25} {
		now = now.Add(5 * time.Second)
		if s == 20 {
			now = now.Add(5 * time.Second)
		}
		d.refresh(context.Background())
		if rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: now}); rm.OthersBooked != 1792<<20 {
			t.Fatalf("%d s after a read under stress: others booked %d MiB, want 1792", s, rm.OthersBooked>>20)
		}
	}
	if fr.count("stats --no-stream") != reads {
		t.Fatal("stats read again within 25 s under stress: the probe does not test the stale case")
	}
}

// TestOnlyContainersJobsCreatedAreCountedAtTheirPeak (review, OOM round 2):
// a machine's own long-lived services (no kran.created_by: they were not
// created through kran's proxy) are not counted at their kept peaks, which
// only rise until they restart and would take the room a node holds for a
// class; their use stays in the runtime's live reading. A container a kran
// job created is counted at its peak.
func TestOnlyContainersJobsCreatedAreCountedAtTheirPeak(t *testing.T) {
	now := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	inspected := map[string]otherCtr{
		"svc1": {started: "2026-11-19T19:29:33Z", limit: 32 << 30},
		"svc2": {started: "2026-11-19T19:29:33Z"}, // no limit
		"db":   {started: "2026-11-21T09:00:00Z", limit: 4 << 30, createdBy: "0hqjob9"},
	}
	stats := []dockerStat{{id: "svc1", name: "svc1", mem: 20 << 30}, {id: "svc2", name: "svc2", mem: 9 << 30, limit: 54 << 30},
		{id: "db", name: "db", mem: 2 << 30}}
	known := map[string]*otherCtr{}
	booked, used, list := sumOthers(known, inspected, stats, now, nil, nil, DefaultOthersWindow)
	if booked != 2<<30 || used != 2<<30 || len(list) != 1 || list[0].Name != "db" || list[0].CreatedBy != "0hqjob9" {
		t.Fatalf("booked %d GiB, used %d GiB, list %+v: want only the job's db at 2 GiB", booked>>30, used>>30, list)
	}
}

// While the job that created a container runs on the node, the container is
// in that job's reading (SPEC §6.3) and not counted among the others; its
// peak is kept meanwhile, so once the creator has ended it counts at the most
// it used since it started, also a peak it reached while it was its
// creator's.
func TestContainersOfARunningJobAreItsOwnUntilItEnds(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	inspected := map[string]otherCtr{
		"db":  {started: "2026-11-29T09:00:00Z", limit: 8 << 30, createdBy: "0hjobrun"},
		"old": {started: "2026-11-29T08:00:00Z", createdBy: "0hjobgone"},
	}
	known := map[string]*otherCtr{}
	running := map[string]bool{"0hjobrun": true}
	booked, used, list := sumOthers(known, inspected, []dockerStat{{id: "db", name: "db", mem: 5 << 30}, {id: "old", name: "old", mem: 1 << 30}}, now, running, nil, DefaultOthersWindow)
	if booked != 1<<30 || used != 1<<30 || len(list) != 1 || list[0].Name != "old" {
		t.Fatalf("creator running: booked %d GiB, used %d GiB, list %+v: want only the ended job's container at 1 GiB", booked>>30, used>>30, list)
	}
	// It peaked at 5 GiB under its running creator and uses 2 now; the
	// creator ends: it counts at 5 again.
	now = now.Add(5 * time.Second)
	booked, used, list = sumOthers(known, nil, []dockerStat{{id: "db", name: "db", mem: 2 << 30}, {id: "old", name: "old", mem: 1 << 30}}, now, nil, nil, DefaultOthersWindow)
	if booked != 6<<30 || used != 3<<30 || len(list) != 2 || list[0].Name != "db" || list[0].Counted != 5<<30 {
		t.Fatalf("creator ended: booked %d GiB, used %d GiB, list %+v: want db at its 5 GiB peak beside old", booked>>30, used>>30, list)
	}
}

// The prober asks ActiveJobs at every count of the others.
func TestTrackOthersAsksWhichJobsRun(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	running := []string{"0hjobrun"}
	d := &dockerProbe{p: &prober{opts: Options{ActiveJobs: func() []string { return running }}, now: func() time.Time { return now }},
		others: map[string]*otherCtr{"db": {createdBy: "0hjobrun", inspected: now, started: "x"}}}
	d.trackOthers(context.Background(), DockerInfo{}, []dockerStat{{id: "db", name: "db", mem: 3 << 30}}, now)
	if d.othersBooked != 0 || len(d.othersList) != 0 {
		t.Fatalf("creator running: booked %d GiB, list %+v, want nothing", d.othersBooked>>30, d.othersList)
	}
	running = nil
	d.trackOthers(context.Background(), DockerInfo{}, []dockerStat{{id: "db", name: "db", mem: 1 << 30}}, now.Add(time.Second))
	if d.othersBooked != 3<<30 {
		t.Fatalf("creator ended: booked %d GiB, want its 3 GiB peak", d.othersBooked>>30)
	}
}

// Between stats reads the probe counts the last read's containers again
// with the jobs that run now: a creator's end gives its containers back to
// the others' count within a probe tick, without a new docker stats.
func TestRecountOthersSeesACreatorEndBetweenStatsReads(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	running := []string{"0hjobrun"}
	d := &dockerProbe{p: &prober{opts: Options{ActiveJobs: func() []string { return running }}, now: func() time.Time { return now }},
		others: map[string]*otherCtr{"db": {createdBy: "0hjobrun", inspected: now, started: "x"}}}
	d.trackOthers(context.Background(), DockerInfo{}, []dockerStat{{id: "db", name: "db", mem: 3 << 30}}, now)
	if d.othersBooked != 0 {
		t.Fatalf("creator running: booked %d GiB", d.othersBooked>>30)
	}
	running = nil
	d.recountOthers()
	if d.othersBooked != 3<<30 || d.othersUsed != 3<<30 || len(d.othersList) != 1 || d.othersList[0].Name != "db" {
		t.Fatalf("after the creator ended: booked %d GiB, used %d GiB, list %+v; want db at 3 GiB", d.othersBooked>>30, d.othersUsed>>30, d.othersList)
	}
}
