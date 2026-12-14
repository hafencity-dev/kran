package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/dockercli"
	"github.com/hafencity-dev/kran/internal/proto"
)

const (
	dockerStatsEvery = 5 * time.Second  // docker stats is ~2 s of work in the VM; never more often
	dockerInfoEvery  = 60 * time.Second // capacity changes only when the VM is reconfigured
	dockerStatsFresh = 15 * time.Second
	// dockerStatsMaxAge keeps VM CPUBusy/MemAvailable valid across stressed
	// probe pacing (stressedProbeEvery = 30s + 15s grace) instead of resetting
	// to 0% CPU / 100% free memory half the time under stress.
	dockerStatsMaxAge = stressedProbeEvery + dockerStatsFresh
	// dockerStatsFadeOut linearly decays resting-container lending from 100% at
	// dockerStatsMaxAge (45s) to 0% at dockerStatsFadeOut (90s), keeping full
	// lending across 30s stressed pacing while tightening conservatively as
	// readings age further.
	dockerStatsFadeOut = 3 * stressedProbeEvery
	dockerCtxEvery     = 10 * time.Minute // the CLI's context (endpoint) rarely changes
	// dockerFailuresToDown consecutive failed probes make a reachable
	// engine count as gone: one probe killed by its timeout on an
	// overloaded machine proves nothing.
	dockerFailuresToDown = 3
)

// DockerBinary returns the docker CLI path, or "" when none is installed.
// launchd agents get a minimal PATH, so well-known install locations of
// Docker Desktop, Colima, OrbStack and Homebrew are tried too.
func DockerBinary() string { return dockercli.FindHere() }

// dockerHostOverride returns the endpoint to pass with --host when the
// CLI's own choice (DOCKER_HOST, else its context) is a socket that does
// not exist but a well-known one does (a Colima or OrbStack socket without
// a docker context). "" otherwise.
func dockerHostOverride(ctx context.Context, run runner, bin string) string {
	if bin == "" || os.Getenv("DOCKER_HOST") != "" {
		return ""
	}
	ctxHost := ""
	if out, err := run(ctx, 5*time.Second, bin, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); err == nil {
		ctxHost = strings.TrimSpace(string(out))
	}
	home, _ := os.UserHomeDir()
	return dockercli.Override("", ctxHost, home, os.Getenv("XDG_RUNTIME_DIR"), nil)
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// DockerInfo is the capacity of the Docker engine jobs would use (on macOS:
// the Linux VM of Colima/Docker Desktop).
type DockerInfo struct {
	Reachable bool
	Binary    string
	Host      string // passed with --host; "" = the CLI's own choice
	Endpoint  string // the address the engine is reached at (unix://…), as resolved
	CPUs      int
	MemTotal  int64
	Reason    string // why not reachable, one plain sentence
}

// ProbeDocker asks the Docker engine for its CPUs and memory.
func ProbeDocker(ctx context.Context) DockerInfo {
	bin := DockerBinary()
	return probeDocker(ctx, execRunner, bin, dockerHostOverride(ctx, execRunner, bin))
}

func probeDocker(ctx context.Context, run runner, bin, host string) DockerInfo {
	if bin == "" {
		return DockerInfo{Reason: "docker is not installed"}
	}
	out, err := run(ctx, 5*time.Second, bin, hostArgs(host, "info", "--format", "{{.NCPU}} {{.MemTotal}}")...)
	if err != nil {
		return DockerInfo{Binary: bin, Host: host, Reason: "Docker not reachable: " + firstLine(err.Error())}
	}
	n, mem, err := parseDockerInfo(string(out))
	if err != nil {
		return DockerInfo{Binary: bin, Host: host, Reason: "Docker not reachable: " + err.Error()}
	}
	return DockerInfo{Reachable: true, Binary: bin, Host: host, CPUs: n, MemTotal: mem}
}

// hostArgs prefixes a docker CLI command with --host when one is set.
func hostArgs(host string, args ...string) []string {
	if host == "" {
		return args
	}
	return append([]string{"--host", host}, args...)
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

// dockerProbe tracks engine capacity and, for an engine with memory of its
// own (containers run in a VM), aggregated container usage and the VM
// kernel's own memory figures.
type dockerProbe struct {
	goos string // runtime.GOOS (tests: fixed)
	p    *prober
	// vm: the engine cannot be on the host's kernel (the host is not
	// Linux). On Linux ownMemory decides from what the engine reports.
	vm     bool
	lookup func() string
	// api asks the Engine API on a unix socket for (NCPU, MemTotal); nil:
	// always use the CLI (tests).
	api func(ctx context.Context, endpoint string) (int, int64, error)
	// held reads what one container holds (otherread.go); nil: only docker
	// stats' figures (tests).
	held     heldReader
	heldNext int // where the next round of reads starts
	// exists reports whether a socket exists (nil: the real filesystem).
	exists    func(string) bool
	statsGate *probeGate
	// hostMem returns the host's total memory as its own kernel reports
	// it (0: unknown); nil in tests that fix vm.
	hostMem func() int64

	mu sync.Mutex
	// diskFree, diskTotal: the runtime's own disk at diskAt (its last good
	// read); diskReadAt: its last attempt (readInsideDisk).
	diskFree, diskTotal int64
	diskAt, diskReadAt  time.Time
	info                DockerInfo
	infoAt              time.Time
	failures            int // consecutive failed info probes
	ctxHost             string
	ctxAt               time.Time
	statsAt             time.Time
	cpus                float64 // Σ container cores
	memUsed             int64   // Σ container memory
	byName              map[string]dockerStat
	idByName            map[string]string
	// others: the runtime's containers by ID, as far as kran knows them
	// (others.go): whose they are, when they started, the most they used.
	others                   map[string]*otherCtr
	othersAt                 time.Time // the last stats read the sums below come from
	othersBooked, othersUsed int64
	othersLent               int64 // what of othersBooked the containers give back by their recent use (lentOf)
	othersLentMeasured       int64 // the same with the wakes kept at what this build measured (lentMeasured)
	othersList               []proto.OtherContainer
	// What a restart keeps of them (persist.go): read from the state file
	// at the first stats read, until each entry is used or found gone.
	restoreDone bool
	restored    map[string]savedCtr
	// The last write: its bytes, what its count depends on, and when.
	saveMu   sync.Mutex
	saved    []byte
	savedKey string
	savedAt  time.Time

	// The reading taken inside the runtime (inside.go).
	insideGate *probeGate
	inside     *proto.RuntimeInside
	insideWhy  string // why the last read gave no reading ("" after a good one)
	insidePub  bool   // the last sample carried a reading
	insideSaid string // the last "not measured" reason logged
	tie        vmTie  // the process tied to kran's VM (vmtie.go)

	// The host side of the VM's disk (vmdisk.go): the last reading and the
	// last attempt.
	vmDisk       *proto.VMHostDisk
	vmDiskReadAt time.Time
}

func newDockerProbe(p *prober) *dockerProbe {
	return &dockerProbe{p: p, vm: runtime.GOOS != "linux", goos: runtime.GOOS, lookup: DockerBinary, statsGate: newProbeGate(dockerStatsEvery, 2*time.Minute),
		insideGate: newProbeGate(proto.RuntimeInsideEvery, 2*time.Minute),
		byName:     map[string]dockerStat{}, idByName: map[string]string{}, others: map[string]*otherCtr{}}
}

// ownMemory reports whether the engine has memory of its own, apart from
// the host's: it does not run on the host's kernel (SPEC §6.3,
// proto.Runtime.OwnMemory). An engine on the host's kernel reads the same
// /proc/meminfo as the host and reports the same total, to the byte.
func (d *dockerProbe) ownMemory(info DockerInfo) bool {
	if d.vm {
		return true
	}
	if d.hostMem == nil {
		return false
	}
	host := d.hostMem()
	return host > 0 && info.MemTotal > 0 && info.MemTotal != host
}

func (d *dockerProbe) loop(ctx context.Context) {
	t := time.NewTicker(dockerStatsEvery)
	defer t.Stop()
	for {
		d.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *dockerProbe) refresh(ctx context.Context) {
	now := d.p.now()
	stressed := d.p.stressed.Load()
	d.mu.Lock()
	age := now.Sub(d.infoAt)
	needInfo := d.infoAt.IsZero() || age >= dockerInfoEvery ||
		(d.failures > 0 && age >= dockerStatsEvery) // confirm a failure soon
	if needInfo && stressed && d.info.Reachable && d.failures == 0 && age < 5*time.Minute {
		needInfo = false // the engine was fine a moment ago; do not add load
	}
	d.mu.Unlock()
	if needInfo {
		bin := d.lookup()
		info := d.probe(ctx, bin, now)
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		if info.Reachable {
			if d.failures >= dockerFailuresToDown {
				d.p.logf("metrics: container runtime reachable again")
			}
			d.failures = 0
			d.info = info
		} else {
			d.failures++
			if !d.info.Reachable || d.failures >= dockerFailuresToDown || bin == "" {
				d.p.logOnce("docker:"+info.Reason, "metrics: container runtime unavailable: %s", info.Reason)
				d.info = info
			}
		}
		d.infoAt = now
		d.mu.Unlock()
	}
	d.mu.Lock()
	info := d.info
	d.mu.Unlock()
	if !info.Reachable || !d.ownMemory(info) {
		return
	}
	d.readVMDisk(info, now)
	counted := false
	if d.statsGate.allow(now, stressed) {
		stats, err := d.stats(ctx, info.Binary, info.Host)
		if ctx.Err() != nil {
			return
		}
		d.statsGate.done(now, err == nil)
		if err != nil {
			d.p.logOnce("docker-stats", "metrics: docker stats failed: %v (retrying less often)", err)
		} else {
			d.store(stats, now)
			d.trackOthers(ctx, info, stats, now)
			counted = true
		}
	}
	if !counted {
		// Between stats reads a creator that ended gives its containers
		// back to the others' count within this tick (SPEC §6.3).
		d.recountOthers()
	}
	d.readInside(ctx, info, now)
}

// probe asks the engine for its capacity: over the Engine API when the
// endpoint is a unix socket (no process to fork), else with the CLI.
func (d *dockerProbe) probe(ctx context.Context, bin string, now time.Time) DockerInfo {
	if bin == "" {
		return DockerInfo{Reason: "docker is not installed"}
	}
	override, endpoint := d.resolve(ctx, bin, now)
	if d.api != nil && strings.HasPrefix(endpoint, "unix://") {
		n, mem, err := d.api(ctx, endpoint)
		if err != nil {
			return DockerInfo{Binary: bin, Host: override, Endpoint: endpoint, Reason: "Docker not reachable: " + firstLine(err.Error())}
		}
		return DockerInfo{Reachable: true, Binary: bin, Host: override, Endpoint: endpoint, CPUs: n, MemTotal: mem}
	}
	info := probeDocker(ctx, d.p.run, bin, override)
	info.Endpoint = endpoint
	return info
}

// resolve returns the CLI's --host override and the endpoint it talks to.
// The CLI's context is asked (a fork) at most every dockerCtxEvery.
func (d *dockerProbe) resolve(ctx context.Context, bin string, now time.Time) (override, endpoint string) {
	env := os.Getenv("DOCKER_HOST")
	d.mu.Lock()
	stale := env == "" && (d.ctxAt.IsZero() || now.Sub(d.ctxAt) >= dockerCtxEvery)
	d.mu.Unlock()
	if stale {
		host := ""
		if out, err := d.p.run(ctx, 5*time.Second, bin, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"); err == nil {
			host = strings.TrimSpace(string(out))
		}
		d.mu.Lock()
		d.ctxHost, d.ctxAt = host, now
		d.mu.Unlock()
	}
	d.mu.Lock()
	ctxHost := d.ctxHost
	d.mu.Unlock()
	home, _ := os.UserHomeDir()
	rt := os.Getenv("XDG_RUNTIME_DIR")
	endpoint = dockercli.Endpoint(env, ctxHost, home, rt, d.exists)
	if env == "" {
		override = dockercli.Override("", ctxHost, home, rt, d.exists)
	}
	return override, endpoint
}

// dockerAPIInfo asks the Engine API on a unix socket for NCPU and MemTotal.
func dockerAPIInfo(ctx context.Context, endpoint string) (int, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var v struct {
		NCPU     int
		MemTotal int64
	}
	if err := dockerAPIGet(ctx, endpoint, "/info", &v); err != nil {
		return 0, 0, err
	}
	if v.NCPU <= 0 || v.MemTotal <= 0 {
		return 0, 0, fmt.Errorf("%s: info without NCPU/MemTotal", strings.TrimPrefix(endpoint, "unix://"))
	}
	return v.NCPU, v.MemTotal, nil
}

// dockerAPIGet reads one JSON answer of the Engine API on a unix socket.
func dockerAPIGet(ctx context.Context, endpoint, path string, v any) error {
	sock := strings.TrimPrefix(endpoint, "unix://")
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dl net.Dialer
			return dl.DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", sock, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: HTTP %d", sock, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v); err != nil {
		return fmt.Errorf("%s: %w", sock, err)
	}
	return nil
}

func (d *dockerProbe) stats(ctx context.Context, bin, host string, names ...string) ([]dockerStat, error) {
	args := append([]string{"stats", "--no-stream", "--no-trunc", "--format", "{{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}\t{{.ID}}"}, names...)
	out, err := d.p.run(ctx, 10*time.Second, bin, hostArgs(host, args...)...)
	if err != nil {
		return nil, err
	}
	return parseDockerStats(string(out)), nil
}

func (d *dockerProbe) store(stats []dockerStat, now time.Time) {
	var cpus float64
	var mem int64
	by := make(map[string]dockerStat, len(stats))
	for _, s := range stats {
		cpus += s.cpus
		mem += s.mem
		by[s.name] = s
	}
	d.mu.Lock()
	d.cpus, d.memUsed, d.byName, d.statsAt = cpus, mem, by, now
	d.mu.Unlock()
}

// runtimeMetrics returns live availability of the container runtime. An
// engine on the host's kernel shares the host, so host values apply; one
// with memory of its own reports its own, and the reading from inside it
// while that is fresh.
func (d *dockerProbe) runtimeMetrics(host proto.NodeMetrics) (proto.RuntimeMetrics, bool) {
	d.mu.Lock()
	rm, ok, line := d.runtimeMetricsLocked(host)
	d.mu.Unlock()
	if line != "" {
		d.p.logf("%s", line)
	}
	return rm, ok
}

func (d *dockerProbe) runtimeMetricsLocked(host proto.NodeMetrics) (rm proto.RuntimeMetrics, ok bool, line string) {
	if !d.info.Reachable {
		return proto.RuntimeMetrics{}, false, ""
	}
	if !d.ownMemory(d.info) {
		return proto.RuntimeMetrics{CPUBusy: host.CPUBusy, MemAvailable: min(host.MemAvailable, d.info.MemTotal)}, true, ""
	}
	rm = proto.RuntimeMetrics{MemAvailable: d.info.MemTotal}
	if !d.statsAt.IsZero() && host.Time.Sub(d.statsAt) <= dockerStatsMaxAge {
		rm.CPUBusy = clamp01(d.cpus / float64(d.info.CPUs))
		rm.MemAvailable = max(0, d.info.MemTotal-d.memUsed)
	}
	if d.inside.Good(host.Time) && d.inside.MemTotal == d.info.MemTotal {
		in := *d.inside
		rm.Inside = &in
	}
	rm.VMDisk = d.vmDiskFor(host.Time)
	// The other containers' peaks do not get old: they are reported while
	// the containers are known, also when the last stats read is stale (a
	// stressed machine reads every 30 s, up to 2 min after a failed read;
	// review O1). What they hold stands for othersStaleKeep after the last
	// read, marked with its age; past that it is not reported, and all of
	// their peaks count as memory they may take. What they give back stays
	// full through dockerStatsMaxAge (45s, covering normal 30s stress pacing),
	// then decays linearly to 0 by dockerStatsFadeOut (90s) so 30s stress
	// pacing never causes a cliff while older readings still grow progressively
	// more conservative.
	if !d.othersAt.IsZero() {
		age := host.Time.Sub(d.othersAt)
		fresh, held := age <= dockerStatsFresh, age <= othersStaleKeep
		lendScale := 0.0
		switch {
		case age <= dockerStatsMaxAge:
			lendScale = 1.0
		case age < dockerStatsFadeOut:
			lendScale = float64(dockerStatsFadeOut-age) / float64(dockerStatsFadeOut-dockerStatsMaxAge)
		}
		rm.OthersBooked = d.othersBooked
		if !fresh {
			rm.OthersAgeS = int64(age / time.Second)
		}
		if lendScale > 0 {
			rm.OthersLent = int64(float64(d.othersLent) * lendScale)
			rm.OthersLentMeasured = int64(float64(max(d.othersLent, d.othersLentMeasured)) * lendScale)
		}
		if held {
			rm.OthersUsed = d.othersUsed
			if d.statsAt.IsZero() || host.Time.Sub(d.statsAt) > dockerStatsMaxAge {
				// The scheduler takes what they may still take, their
				// count less what they hold, off this figure: what they
				// hold must be off it too, or a stale read would promise
				// it again (SPEC §6.3).
				rm.MemAvailable = max(0, rm.MemAvailable-d.othersUsed)
			}
		}
		for _, o := range d.othersList {
			if lendScale <= 0 {
				o.Lends, o.Kept = 0, false
			} else if lendScale < 1 {
				o.Lends = int64(float64(o.Lends) * lendScale)
			}
			if !held {
				o.Used = 0
				o.AgeS = max(o.AgeS, 0) + rm.OthersAgeS
			} else if o.AgeS > 0 {
				o.AgeS += rm.OthersAgeS
			}
			rm.Others = append(rm.Others, o)
		}
	}
	return rm, true, d.insidePublished(rm.Inside, host.Time)
}

// containerUsage measures one container. On Linux it reads the container's
// cgroup directly (cheap, exact); otherwise it uses docker stats.
func (d *dockerProbe) containerUsage(ctx context.Context, name string, now time.Time) (proto.Resources, error) {
	d.mu.Lock()
	info := d.info
	d.mu.Unlock()
	bin := info.Binary
	if bin == "" {
		bin = d.lookup()
	}
	if bin == "" {
		return proto.Resources{}, errors.New("container usage: docker is not installed")
	}
	if runtime.GOOS == "linux" {
		if dir, err := d.containerCgroup(ctx, bin, info.Host, name); err == nil {
			return d.p.cgroupUsage(dir, now)
		}
	}
	d.mu.Lock()
	s, ok := d.byName[name]
	fresh := ok && now.Sub(d.statsAt) <= 10*time.Second
	d.mu.Unlock()
	if fresh {
		return proto.Resources{CPUs: s.cpus, Mem: s.mem}, nil
	}
	stats, err := d.stats(ctx, bin, info.Host, name)
	if err != nil {
		return proto.Resources{}, fmt.Errorf("container usage of %s: %w", name, err)
	}
	for _, s := range stats {
		if s.name == name {
			return proto.Resources{CPUs: s.cpus, Mem: s.mem}, nil
		}
	}
	return proto.Resources{}, fmt.Errorf("container usage of %s: not listed by docker stats", name)
}

func (d *dockerProbe) containerCgroup(ctx context.Context, bin, host, name string) (string, error) {
	d.mu.Lock()
	id := d.idByName[name]
	d.mu.Unlock()
	if id == "" {
		out, err := d.p.run(ctx, 5*time.Second, bin, hostArgs(host, "inspect", "--format", "{{.Id}}", name)...)
		if err != nil {
			return "", err
		}
		id = strings.TrimSpace(string(out))
		if id == "" {
			return "", errors.New("docker inspect: empty id")
		}
		d.mu.Lock()
		if len(d.idByName) > 512 {
			d.idByName = map[string]string{}
		}
		d.idByName[name] = id
		d.mu.Unlock()
	}
	for _, rel := range []string{
		"system.slice/docker-" + id + ".scope", // systemd cgroup driver
		"docker/" + id,                         // cgroupfs driver
	} {
		dir := filepath.Join(CgroupRoot, rel)
		if fileExists(filepath.Join(dir, "cpu.stat")) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("no cgroup found for container %s", name)
}
