package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/link"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/service"
	"github.com/hafencity-dev/kran/internal/version"
	"github.com/hafencity-dev/kran/internal/workspace"
)

type fakeClient struct {
	client.Client
	ver proto.VersionInfo
	st  *proto.State
}

func (f *fakeClient) Version(context.Context) (proto.VersionInfo, error) { return f.ver, nil }
func (f *fakeClient) State(context.Context) (*proto.State, error)        { return f.st, nil }
func (f *fakeClient) Close() error                                       { return nil }

type fakeSvc struct {
	st        service.Status
	installed int
	started   int
	restarted int
	refreshed int
}

func (f *fakeSvc) Refresh(context.Context) (bool, error) {
	f.refreshed++
	f.st.Outdated = false
	return true, nil
}

func (f *fakeSvc) Install(context.Context) (bool, error) { f.installed++; return true, nil }
func (f *fakeSvc) Uninstall(context.Context) error       { return nil }
func (f *fakeSvc) Start(context.Context) error           { f.started++; return nil }
func (f *fakeSvc) Stop(context.Context) error            { return nil }
func (f *fakeSvc) Restart(context.Context, service.RestartOptions) error {
	f.restarted++
	return nil
}
func (f *fakeSvc) Status(context.Context) (service.Status, error) { return f.st, nil }
func (f *fakeSvc) Unit() string                                   { return "" }

func baseOpts(t *testing.T) Options {
	t.Helper()
	d := t.TempDir()
	t.Setenv("KRAN_CONFIG_DIR", filepath.Join(d, "cfg"))
	t.Setenv("KRAN_STATE_DIR", filepath.Join(d, "state"))
	t.Setenv("KRAN_RUNTIME_DIR", filepath.Join(d, "rt"))
	return Options{
		Dial:     func(context.Context) (client.Client, error) { return nil, client.ErrNoDaemon },
		LookPath: func(s string) (string, error) { return "/bin/" + s, nil },
		DiskFree: func(string) (int64, int64, error) { return 100 << 30, 500 << 30, nil },
		Exec:     func(context.Context, string, ...string) (string, error) { return "27.0", nil },
		Peers:    func() (*config.Peers, error) { return &config.Peers{}, nil },
		Now:      time.Now,
		GOOS:     "linux",
	}
}

func find(rs []Result, id string) *Result {
	for i := range rs {
		if rs[i].ID == id {
			return &rs[i]
		}
	}
	return nil
}

func TestIdentityFix(t *testing.T) {
	o := baseOpts(t)
	rs := Run(context.Background(), o)
	if r := find(rs, "identity.node"); r == nil || r.Level != Fail || r.Fix == "" {
		t.Fatalf("%+v", r)
	}
	if !Failed(rs) {
		t.Fatal("must report failure")
	}
	o.Fix = true
	rs = Run(context.Background(), o)
	if r := find(rs, "identity.node"); r.Level != OK || !r.Fixed {
		t.Fatalf("%+v", r)
	}
	if r := find(rs, "identity.key"); r.Level != OK || !r.Fixed {
		t.Fatalf("%+v", r)
	}
	if config.NodeID() == "" {
		t.Fatal("node id not created")
	}
}

func TestPermissionsFix(t *testing.T) {
	o := baseOpts(t)
	o.Fix = true
	Run(context.Background(), o) // creates key
	key := filepath.Join(os.Getenv("KRAN_CONFIG_DIR"), "id_ed25519")
	os.Chmod(key, 0o644)
	o.Fix = false
	rs := Run(context.Background(), o)
	r := find(rs, "files.perms")
	if r == nil || r.Level != Warn || !strings.Contains(r.Detail, "id_ed25519 is 0644") {
		t.Fatalf("%+v", r)
	}
	o.Fix = true
	rs = Run(context.Background(), o)
	if r := find(rs, "files.perms"); r.Level != OK || !r.Fixed {
		t.Fatalf("%+v", r)
	}
	if st, _ := os.Stat(key); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
}

func TestServiceChecks(t *testing.T) {
	o := baseOpts(t)
	f := &fakeSvc{}
	o.Service = func() (service.Manager, error) { return f, nil }
	rs := Run(context.Background(), o)
	if r := find(rs, "service"); r.Level != Fail || r.Fix != "kran service install" {
		t.Fatalf("%+v", r)
	}
	o.Fix = true
	Run(context.Background(), o)
	if f.installed != 1 {
		t.Fatal("fix must install")
	}
	f.st = service.Status{Installed: true}
	o.Fix = false
	if r := find(Run(context.Background(), o), "service"); r.Fix != "kran service start" {
		t.Fatalf("%+v", r)
	}
	no := false
	f.st = service.Status{Installed: true, Running: true, PID: 5, Linger: &no, Manager: "systemd"}
	rs = Run(context.Background(), o)
	if r := find(rs, "service"); r.Level != Fail || !strings.Contains(r.Detail, "does not answer") {
		t.Fatalf("%+v", r)
	}
	if r := find(rs, "linger"); r == nil || r.Level != Warn || !strings.Contains(r.Fix, "enable-linger") {
		t.Fatalf("%+v", r)
	}
}

// A unit written by an older kran (without the daemon's priority settings)
// is reported, and --fix rewrites it.
func TestOutdatedServiceUnit(t *testing.T) {
	o := baseOpts(t)
	f := &fakeSvc{st: service.Status{Installed: true, Running: true, PID: 5, Manager: "systemd", Mode: "systemd", Outdated: true}}
	o.Service = func() (service.Manager, error) { return f, nil }
	r := find(Run(context.Background(), o), "service.unit")
	if r == nil || r.Level != Warn || !strings.Contains(r.Fix, "kran doctor --fix") {
		t.Fatalf("%+v", r)
	}
	o.Fix = true
	r = find(Run(context.Background(), o), "service.unit")
	if f.refreshed != 1 || r == nil || !r.Fixed {
		t.Fatalf("fix: refreshed %d, %+v", f.refreshed, r)
	}
	o.Fix = false
	if r := find(Run(context.Background(), o), "service.unit"); r != nil {
		t.Fatalf("current unit reported: %+v", r)
	}
}

func TestVersionSkew(t *testing.T) {
	o := baseOpts(t)
	f := &fakeSvc{}
	o.Service = func() (service.Manager, error) { return f, nil }
	f.st = service.Status{Installed: true, Running: true}
	st := &proto.State{Nodes: []proto.NodeState{
		{Self: true, Info: proto.NodeInfo{Name: "gx10"}},
		{Info: proto.NodeInfo{Name: "devmac", Version: "0.0.1-other"}, Status: proto.NodeOnline},
	}}
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: proto.VersionInfo{Version: "0.0.0-old"}, st: st}, nil
	}
	rs := Run(context.Background(), o)
	if r := find(rs, "version.daemon"); r == nil || r.Level != Warn || !strings.Contains(r.Detail, "0.0.0-old") {
		t.Fatalf("%+v", r)
	}
	if r := find(rs, "version.peer"); r == nil || r.Node != "devmac" || r.Fix != "kran upgrade" {
		t.Fatalf("%+v", r)
	}
	o.Fix = true
	Run(context.Background(), o)
	if f.restarted != 1 {
		t.Fatal("fix must restart the daemon")
	}
	_ = version.Version
}

func TestDiskFloor(t *testing.T) {
	o := baseOpts(t)
	o.DiskFree = func(string) (int64, int64, error) { return 5 << 30, 500 << 30, nil }
	if r := find(Run(context.Background(), o), "disk"); r.Level != Warn || !strings.Contains(r.Detail, "floor") {
		t.Fatalf("%+v", r)
	}
	// 5% of a 300 GiB disk (15 GiB) beats the 10 GiB floor.
	o.DiskFree = func(string) (int64, int64, error) { return 12 << 30, 300 << 30, nil }
	if r := find(Run(context.Background(), o), "disk"); r.Level != Warn {
		t.Fatalf("%+v", r)
	}
	// On a 1 TiB disk the floor is capped at 20 GiB: 30 GiB free is fine.
	o.DiskFree = func(string) (int64, int64, error) { return 30 << 30, 1 << 40, nil }
	if r := find(Run(context.Background(), o), "disk"); r.Level != OK {
		t.Fatalf("%+v", r)
	}
}

func TestPeerResultHostKeyChange(t *testing.T) {
	p := config.Peer{Name: "devmac"}
	r := peerResult(p, []link.ProbeResult{{Address: "a:22", Error: "host key changed: expected X, got Y"}, {Address: "b:22", Error: "timeout"}})
	if r.Level != Fail || r.ID != "peer.hostkey" || !strings.Contains(r.Fix, "intercepting") {
		t.Fatalf("%+v", r)
	}
	r = peerResult(p, []link.ProbeResult{{Address: "a:22", Error: "timeout"}, {Address: "b:22", OK: true, RTTMs: 4}})
	if r.Level != OK || !strings.Contains(r.Detail, "b:22") || !strings.Contains(r.Detail, "a:22: timeout") {
		t.Fatalf("%+v", r)
	}
	r = peerResult(p, []link.ProbeResult{{Address: "a:22", Error: "refused"}})
	if r.Level != Fail || !strings.Contains(r.Fix, "kran link devmac") {
		t.Fatalf("%+v", r)
	}
}

func TestStateChecks(t *testing.T) {
	o := baseOpts(t)
	now := time.Now()
	c := &checker{o: o, state: &proto.State{Nodes: []proto.NodeState{{
		Info:    proto.NodeInfo{Name: "devmac", DiskTotal: 1 << 40},
		Status:  proto.NodeOnline,
		Metrics: proto.NodeMetrics{Time: now.Add(-42 * time.Second), DiskFree: 8 << 30},
		Link:    proto.LinkInfo{BandwidthBps: 2 << 20, ClockOffsetMillis: -42000, ClockRTTMillis: 4},
	}}}}
	c.o.Now = func() time.Time { return now }
	c.stateChecks("devmac")
	for _, id := range []string{"clock", "disk.peer", "link.speed"} {
		if find(c.results, id) == nil {
			t.Errorf("missing %s: %+v", id, c.results)
		}
	}
	c = &checker{o: o, state: &proto.State{Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "devmac"}, Status: proto.NodeOffline, Reason: "ssh timeout"}}}}
	c.stateChecks("devmac")
	if r := find(c.results, "peer.status"); r == nil || !strings.Contains(r.Detail, "ssh timeout") {
		t.Fatalf("%+v", c.results)
	}
}

// The clock check uses the daemon's offset measurement over the live link
// (midpoint of a request, the fastest of several), not the age of the last
// metrics sample, which lags by seconds: devmac and gx10 agreed within 1 s
// while doctor warned about 6 s.
func TestClockSkewFromLinkMeasurement(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		link proto.LinkInfo
		warn bool
	}{
		{"stale metrics, no measurement", proto.LinkInfo{}, false},
		{"in sync", proto.LinkInfo{ClockOffsetMillis: 300, ClockRTTMillis: 5}, false},
		{"6 s off", proto.LinkInfo{ClockOffsetMillis: 6000, ClockRTTMillis: 5}, true},
		{"6 s off but the measurement is too coarse", proto.LinkInfo{ClockOffsetMillis: 6000, ClockRTTMillis: 3000}, false},
	} {
		o := baseOpts(t)
		c := &checker{o: o, state: &proto.State{Nodes: []proto.NodeState{{
			Info: proto.NodeInfo{Name: "devmac"}, Status: proto.NodeOnline,
			Metrics: proto.NodeMetrics{Time: now.Add(-6 * time.Second)}, Link: tc.link,
		}}}}
		c.o.Now = func() time.Time { return now }
		c.stateChecks("devmac")
		if got := find(c.results, "clock") != nil; got != tc.warn {
			t.Errorf("%s: warned %v, want %v (%+v)", tc.name, got, tc.warn, c.results)
		}
	}
}

func TestUnknownNode(t *testing.T) {
	o := baseOpts(t)
	o.Node = "nope"
	o.Peers = func() (*config.Peers, error) {
		return &config.Peers{Peer: []config.Peer{{Name: "devmac", Addresses: []string{"h:22"}, Direction: "both"}}}, nil
	}
	rs := Run(context.Background(), o)
	if r := find(rs, "peers"); r == nil || r.Level != Fail || !strings.Contains(r.Detail, `"nope"`) {
		t.Fatalf("%+v", rs)
	}
}

func TestDockerProbeWithoutDaemon(t *testing.T) {
	o := baseOpts(t)
	o.Exec = func(context.Context, string, ...string) (string, error) {
		return "Cannot connect to the Docker daemon", errors.New("exit 1")
	}
	o.GOOS = "darwin"
	r := find(Run(context.Background(), o), "runtime.docker")
	if r == nil || r.Level != Warn || !strings.Contains(r.Fix, "colima") {
		t.Fatalf("%+v", r)
	}
}

func TestOnDemandModeIsOK(t *testing.T) {
	o := baseOpts(t)
	f := &fakeSvc{st: service.Status{Manager: "launchd", Mode: "launchd-agent", NoGUI: true}}
	o.Service = func() (service.Manager, error) { return f, nil }
	r := find(Run(context.Background(), o), "service")
	if r.Level != OK || !strings.Contains(r.Detail, "on-demand") || !strings.Contains(r.Detail, "kran service install --system") {
		t.Fatalf("%+v", r)
	}
	// Installed agent that cannot load without a GUI: same mode.
	f.st.Installed = true
	if r := find(Run(context.Background(), o), "service"); r.Level != OK {
		t.Fatalf("%+v", r)
	}
	// With a GUI session the same state is a real failure.
	f.st.NoGUI = false
	if r := find(Run(context.Background(), o), "service"); r.Level != Fail {
		t.Fatalf("%+v", r)
	}
}

func TestSystemDaemonModeReported(t *testing.T) {
	o := baseOpts(t)
	f := &fakeSvc{st: service.Status{Manager: "launchd", Mode: "launchd-system", Installed: true, Running: true, PID: 7}}
	o.Service = func() (service.Manager, error) { return f, nil }
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: proto.VersionInfo{Version: version.Version}, st: &proto.State{}}, nil
	}
	r := find(Run(context.Background(), o), "service")
	if r.Level != OK || !strings.Contains(r.Detail, "launchd system daemon") {
		t.Fatalf("%+v", r)
	}
}

func TestCacheResult(t *testing.T) {
	ok := cacheResult("devmac", &proto.CacheStatus{Used: 12 << 30, Budget: 20 << 30, DiskFree: 40 << 30, DiskTotal: 100 << 30, Reserve: 25 << 30, Reclaimed: 3 << 30})
	if ok.Level != OK || !strings.Contains(ok.Detail, "12.0 GiB of 20.0 GiB budget") || !strings.Contains(ok.Detail, "reclaimed 3.0 GiB") || !strings.Contains(ok.Detail, "keeps 25.0 GiB free") {
		t.Errorf("%+v", ok)
	}
	if strings.Contains(ok.Detail, "scratch") {
		t.Errorf("no scratch removed, but said: %+v", ok)
	}
	sc := cacheResult("lk-land-01", &proto.CacheStatus{Used: 12 << 30, Budget: 20 << 30, DiskFree: 40 << 30, DiskTotal: 100 << 30, Reclaimed: 2 << 30, ScratchRemoved: 1, ScratchBytes: 1 << 30})
	if !strings.Contains(sc.Detail, "reclaimed 2.0 GiB, 1 jobs' scratch folders (1.0 GiB) of the shared home among it") {
		t.Errorf("%+v", sc)
	}
	low := cacheResult("devmac", &proto.CacheStatus{Used: 12 << 30, Budget: 20 << 30, DiskFree: 5 << 30, DiskTotal: 100 << 30})
	if low.Level != Warn || low.Fix == "" {
		t.Errorf("%+v", low)
	}
}

// kran doctor warns when the caches stand over their budget, and when the
// Docker disk is within the margin of the floor, and says what to do about
// each (SPEC §6.2). The 2026-12-02 reading of macbook-main: 24.7 GB of
// caches against a budget of 15 GiB.
func TestCacheResultWarnsOverBudgetAndNearTheFloor(t *testing.T) {
	const gib = int64(1) << 30
	over := cacheResult("macbook-main", &proto.CacheStatus{Used: 23 * gib, Budget: 15 * gib, DiskFree: 60 * gib, DiskTotal: 200 * gib,
		Floor: 10 * gib, Margin: 10 * gib, Deletable: 20 * gib, Scanned: true})
	if over.Level != Warn || !strings.Contains(over.Detail, "the caches hold 23.0 GiB, over their budget of 15.0 GiB") || !strings.Contains(over.Fix, "a full trim deletes the rest") {
		t.Errorf("over budget: %+v", over)
	}
	home := cacheResult("macbook-main", &proto.CacheStatus{Used: 23 * gib, Budget: 15 * gib, DiskFree: 60 * gib, DiskTotal: 200 * gib,
		Floor: 10 * gib, Margin: 10 * gib, Deletable: 5 * gib, Scanned: true})
	if home.Level != Warn || !strings.Contains(home.Fix, "18.0 GiB of them are not cache entries kran may delete") || !strings.Contains(home.Fix, "raise runtime.container.cache_budget") {
		t.Errorf("held by what a trim may not delete: %+v", home)
	}
	near := cacheResult("macbook-main", &proto.CacheStatus{Used: 8 * gib, Budget: 15 * gib, DiskFree: 14 * gib, DiskTotal: 200 * gib, Floor: 10 * gib, Margin: 10 * gib})
	if near.Level != Warn || !strings.Contains(near.Detail, "within 10.0 GiB of the floor of 10.0 GiB") || !strings.Contains(near.Fix, "largest holders") {
		t.Errorf("near the floor: %+v", near)
	}
	fine := cacheResult("macbook-main", &proto.CacheStatus{Used: 8 * gib, Budget: 15 * gib, DiskFree: 40 * gib, DiskTotal: 200 * gib, Floor: 10 * gib, Margin: 10 * gib})
	if fine.Level != OK || fine.Fix != "" {
		t.Errorf("fine: %+v", fine)
	}
}

// kran doctor says when the build cache step did not run because the engine
// is not kran's own, and names the setting (SPEC §6.2); nothing when it ran.
func TestBuildCacheResultNamesTheSetting(t *testing.T) {
	r, ok := buildCacheResult("gx10", &proto.BuildCacheTrim{Off: true, Shared: true})
	if !ok || r.Level != Warn || !strings.Contains(r.Detail, "not kran's own") || !strings.Contains(r.Fix, `runtime.container.build_cache_trim = "on"`) {
		t.Errorf("shared: %+v", r)
	}
	r, ok = buildCacheResult("gx10", &proto.BuildCacheTrim{Off: true})
	if !ok || !strings.Contains(r.Detail, `"off"`) {
		t.Errorf("off: %+v", r)
	}
	if _, ok := buildCacheResult("gx10", &proto.BuildCacheTrim{Entries: 3}); ok {
		t.Error("a step that ran is no warning")
	}
	if _, ok := buildCacheResult("gx10", nil); ok {
		t.Error("no pass, no warning")
	}
}

// A max_jobs below what a machine's CPUs and memory would take of typical
// jobs (2 CPUs, 4 GiB) is pointed out, with the machine and the setting:
// jobs wait for it while the machine has room. One at or above it, or none,
// is not.
func TestMaxJobsBelowWhatTheMachineWouldTake(t *testing.T) {
	for _, tc := range []struct {
		max  int
		hint bool
	}{{2, true}, {4, false}, {0, false}} {
		c := &checker{o: baseOpts(t), state: &proto.State{Nodes: []proto.NodeState{{
			Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, MaxJobs: tc.max,
			Capacity: proto.Resources{CPUs: 8, Mem: 24 << 30},
		}}}}
		c.checkMaxJobs()
		r := find(c.results, "max_jobs")
		if (r != nil) != tc.hint {
			t.Fatalf("max_jobs %d on 8 CPUs, 24 GiB: %+v", tc.max, c.results)
		}
		if r != nil && (!strings.Contains(r.Detail, "about 4 jobs") || !strings.Contains(r.Fix, "accept.max_jobs in box's config.toml")) {
			t.Fatalf("%+v", r)
		}
	}
}

// A machine that lends memory: kran doctor says whether jobs from here can
// use it. With [submit] rerun_evicted off nothing borrows (only a job that
// may be started again runs on lent memory), and it says so with the fix; a
// machine that lends memory by an older rule gets nothing lent by this kran.
func TestDoctorSaysWhenLentMemoryCannotBeUsed(t *testing.T) {
	state := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, Lends: []string{proto.LendCPUs, proto.LendMem}, MemByUse: true},
		{Info: proto.NodeInfo{Name: "old"}, Status: proto.NodeOnline, Lends: []string{proto.LendCPUs, proto.LendMem}},
		{Info: proto.NodeInfo{Name: "cpus"}, Status: proto.NodeOnline, Lends: []string{proto.LendCPUs}, MemByUse: true},
		{Info: proto.NodeInfo{Name: "gate"}, Status: proto.NodeOnline, Lends: []string{proto.LendCPUs, proto.LendMem}, MemByUse: true,
			AcceptRule: &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 4}}},
	}}
	for _, rerun := range []bool{false, true} {
		o := baseOpts(t)
		o.Config = func() (*config.Config, error) {
			c := config.Defaults()
			c.Submit.RerunEvicted = rerun
			return &c, nil
		}
		yes := true
		o.Project = func(context.Context) (string, *workspace.ProjectConfig, bool) {
			return "/work/repo", &workspace.ProjectConfig{Rules: []workspace.Rule{{Match: "go test*", RerunEvicted: &yes}}}, true
		}
		c := &checker{o: o, state: state}
		c.checkMemoryLending(context.Background())
		r := find(c.results, "lend_mem")
		if r == nil || !strings.Contains(r.Detail, "box lend memory") || strings.Contains(r.Detail, "cpus") {
			t.Fatalf("rerun %v: %+v", rerun, c.results)
		}
		if h := find(c.results, "lend_mem_hold"); h == nil || h.Node != "gate" || !strings.Contains(h.Detail, "no job borrows memory there") {
			t.Fatalf("the machine with a hold (review A, B2): %+v", c.results)
		}
		if rerun != (r.Level == OK) || (!rerun && (!strings.Contains(r.Detail, "none of them runs on lent memory") || !strings.Contains(r.Fix, "rerun_evicted = true"))) {
			t.Fatalf("rerun %v: %+v", rerun, r)
		}
		if o := find(c.results, "lend_mem_older"); o == nil || o.Node != "old" || o.Level != Warn {
			t.Fatalf("the older machine: %+v", c.results)
		}
		// What the switch covers (review A, N5): never every command by
		// itself; here the repository's rule.
		if rerun && (!strings.Contains(r.Detail, "[submit] rerun_evicted alone covers no command") ||
			!strings.Contains(r.Detail, `in /work/repo: commands matching "go test*"`)) {
			t.Fatalf("what restarts: %q", r.Detail)
		}
	}
}

// A Mac that offers native runs to other machines' jobs while their copies
// live on a case-insensitive volume is advised to keep them in the Linux
// container; with runtime.native.enabled = false, a case-sensitive volume or
// on Linux nothing is said.
func TestDoctorAdvisesNativeOffOnCaseInsensitiveVolume(t *testing.T) {
	for _, tc := range []struct {
		name        string
		goos        string
		native      string
		insensitive bool
		advice      bool
	}{
		{"mac, case-insensitive", "darwin", "auto", true, true},
		{"mac, native off", "darwin", "false", true, false},
		{"mac, case-sensitive", "darwin", "auto", false, false},
		{"linux", "linux", "auto", true, false},
	} {
		o := baseOpts(t)
		o.GOOS = tc.goos
		o.SlotsDir = t.TempDir()
		o.CaseInsensitive = func(string) (bool, error) { return tc.insensitive, nil }
		o.Config = func() (*config.Config, error) {
			c := config.Defaults()
			c.Runtime.Native.Enabled = tc.native
			return &c, nil
		}
		c := &checker{o: o}
		c.checkNativeVolume()
		r := find(c.results, "native_case")
		if (r != nil) != tc.advice || (r != nil && !strings.Contains(r.Fix, "[runtime.native]")) {
			t.Errorf("%s: %+v", tc.name, c.results)
		}
	}
	// The probe itself reads this machine's own temp volume and leaves
	// nothing behind.
	dir := t.TempDir()
	if _, err := caseInsensitive(dir); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Fatalf("the probe left %v", left)
	}
}

// kran doctor states what restarts by the rule kran run applies (review A
// delta, D1): with a general first rule and a later exclusion, the
// exclusion is named as winning.
func TestDoctorRerunWordsFollowTheExclusionRuleGuard(t *testing.T) {
	no := false
	pc := &workspace.ProjectConfig{RerunEvicted: true, Rules: []workspace.Rule{
		{Match: "*", CPUs: 2},
		{Match: "./deploy.sh*", RerunEvicted: &no},
	}}
	got := projectRerunWords("/work/repo", pc)
	if want := `in /work/repo: every command, never one matching "./deploy.sh*" (whatever else matches it)`; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
}

// kran doctor names a sync helper binary whose content does not match the
// hash in its name (a copy cut short), and says so plainly for a whole one.
func TestDoctorNamesAShortSyncHelperBinary(t *testing.T) {
	o := baseOpts(t)
	whole := "3725ff8d075e78ce" + strings.Repeat("0", 48)
	o.Exec = func(_ context.Context, name string, args ...string) (string, error) {
		if name == "docker" && len(args) > 1 && args[0] == "exec" && args[1] == "kran-sync" {
			return whole + "  /usr/local/bin/kran-sync-3725ff8d075e78ce\n" +
				"0badbadbadbadbad" + strings.Repeat("1", 48) + "  /usr/local/bin/kran-sync-aaaaaaaaaaaaaaaa\n", nil
		}
		return "27.0", nil
	}
	r := find(Run(context.Background(), o), "runtime.container.sync_helper")
	if r == nil || r.Level != Fail || !strings.Contains(r.Detail, "kran-sync-aaaaaaaaaaaaaaaa (its SHA-256 starts 0badbadbadbadbad)") ||
		strings.Contains(r.Detail, "3725ff8d075e78ce (") || !strings.Contains(r.Fix, "docker rm -f kran-sync") {
		t.Fatalf("%+v", r)
	}
	o.Exec = func(_ context.Context, name string, args ...string) (string, error) {
		if name == "docker" && len(args) > 1 && args[0] == "exec" {
			// A temporary file of a copy cut short beside the whole binary
			// is not the helper's binary (review S2).
			return whole + "  /usr/local/bin/kran-sync-3725ff8d075e78ce\n" +
				"0badbadbadbadbad" + strings.Repeat("1", 48) + "  /usr/local/bin/kran-sync-3725ff8d075e78ce.part-1a2b3c4d5e6f\n", nil
		}
		return "27.0", nil
	}
	if r := find(Run(context.Background(), o), "runtime.container.sync_helper"); r == nil || r.Level != OK {
		t.Fatalf("a whole binary: %+v", r)
	}
	o.Exec = func(context.Context, string, ...string) (string, error) {
		return "", errors.New("No such container: kran-sync")
	}
	if r := find(Run(context.Background(), o), "runtime.container.sync_helper"); r != nil {
		t.Fatalf("no helper: %+v", r)
	}
}

// kran doctor warns when the output kept of the final jobs submitted here
// is over runtime.origin_spool_budget, by the daemon's own count (the same
// spools it keeps), and says why: the daemon's hourly trim, or a last day
// that alone exceeds it (SPEC §6.2); without a count it says nothing.
func TestDoctorWarnsOverTheOriginSpoolBudget(t *testing.T) {
	for _, c := range []struct {
		name  string
		o     *proto.OriginSpoolStatus
		level Level
		want  string
	}{
		{"within", &proto.OriginSpoolStatus{Kept: 3000, Budget: 4000, Day: 1000}, OK, "of final jobs' output kept here"},
		{"old part over", &proto.OriginSpoolStatus{Kept: 6000, Budget: 4000, Day: 1000}, Warn, "the daemon trims it every hour"},
		{"the last day alone", &proto.OriginSpoolStatus{Kept: 5000, Budget: 4000, Day: 5000}, Warn, "the last day alone holds"},
		{"no count", nil, "", ""},
		{"no bound", &proto.OriginSpoolStatus{Kept: 5000, Budget: -1, Day: 5000}, "", ""},
	} {
		ch := &checker{o: baseOpts(t), state: &proto.State{Nodes: []proto.NodeState{
			{Info: proto.NodeInfo{Name: "peer"}, OriginSpool: &proto.OriginSpoolStatus{Kept: 1 << 40, Budget: 1}},
			{Info: proto.NodeInfo{Name: "me"}, Self: true, OriginSpool: c.o}}}}
		ch.checkOriginSpool()
		r := find(ch.results, "origin.spool")
		if c.level == "" {
			if r != nil {
				t.Errorf("%s: %+v, want nothing", c.name, r)
			}
			continue
		}
		if r == nil || r.Level != c.level || !strings.Contains(r.Detail, c.want) {
			t.Errorf("%s: %+v", c.name, r)
		}
	}
}

// kran doctor warns about each machine whose closed 127.0.0.1 ports do not
// refuse, with the words kran status uses and, on a WSL kernel, the
// upstream bug; nothing of other readings or offline machines (SPEC §6.14).
func TestDoctorWarnsOverClosedPortsThatDoNotRefuse(t *testing.T) {
	hangs := func(wsl bool) *proto.LoopbackRefusal {
		return &proto.LoopbackRefusal{State: proto.LoopbackHangs, WSL: wsl, IPv6: proto.LoopbackReading{State: proto.LoopbackOK}}
	}
	st := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "me"}, Self: true, Status: proto.NodeOnline, LoopbackRefusal: hangs(false)},
		{Info: proto.NodeInfo{Name: "fine"}, Status: proto.NodeOnline, LoopbackRefusal: &proto.LoopbackRefusal{State: proto.LoopbackOK}},
		{Info: proto.NodeInfo{Name: "pc"}, Status: proto.NodeOnline, LoopbackRefusal: hangs(true)},
		{Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, LoopbackRefusal: hangs(false)},
		{Info: proto.NodeInfo{Name: "gone"}, Status: proto.NodeOffline, LoopbackRefusal: hangs(true)},
		{Info: proto.NodeInfo{Name: "old"}, Status: proto.NodeOnline},
	}}
	o := baseOpts(t)
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: version.Info(), st: st}, nil
	}
	var got []Result
	for _, r := range Run(context.Background(), o) {
		if r.ID == "loopback.refusal" {
			got = append(got, r)
		}
	}
	if len(got) != 3 || got[0].Node != "me" || got[1].Node != "pc" || got[2].Node != "box" {
		t.Fatalf("%+v, want me, pc and box", got)
	}
	for i, where := range []string{"here", "on pc", "on box"} {
		r := got[i]
		if r.Level != Warn || !strings.HasPrefix(r.Detail, "closed 127.0.0.1 ports do not refuse "+where) || !strings.Contains(r.Detail, "; ::1 refuses") || r.Fix == "" {
			t.Errorf("%+v, want %q", r, where)
		}
	}
	if want := "closed 127.0.0.1 ports do not refuse on pc (a WSL kernel; this is what mirrored networking does): tests that expect a refusal wait about two minutes; ::1 refuses (upstream bug microsoft/WSL#10855)"; got[1].Detail != want {
		t.Errorf("pc: %q, want %q", got[1].Detail, want)
	}
	if strings.Contains(got[2].Detail, "WSL") {
		t.Errorf("box is no WSL machine: %q", got[2].Detail)
	}
	o.Node = "box"
	n := 0
	for _, r := range Run(context.Background(), o) {
		if r.ID == "loopback.refusal" {
			n++
			if r.Node != "box" {
				t.Errorf("kran doctor box: %+v", r)
			}
		}
	}
	if n != 1 {
		t.Errorf("kran doctor box: %d warnings", n)
	}
}

// kran doctor names each machine whose owner opted in to --needs
// rootless-engine with its probe's reading: "ok" passes, "blocked" warns
// with the failed check, "unknown" is said; a machine without a reading
// (not opted in, an older kran) and an offline one are not named (SPEC
// §6.15).
func TestDoctorShowsTheRootlessEngineReading(t *testing.T) {
	st := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "me"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "pc"}, Status: proto.NodeOnline, RootlessEngine: &proto.RootlessEngine{State: proto.RootlessOK}},
		{Info: proto.NodeInfo{Name: "mac"}, Status: proto.NodeOnline, RootlessEngine: &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "procfs: mount failed"}},
		{Info: proto.NodeInfo{Name: "new"}, Status: proto.NodeOnline, RootlessEngine: &proto.RootlessEngine{State: proto.RootlessUnknown}},
		{Info: proto.NodeInfo{Name: "gone"}, Status: proto.NodeOffline, RootlessEngine: &proto.RootlessEngine{State: proto.RootlessOK}},
	}}
	o := baseOpts(t)
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: version.Info(), st: st}, nil
	}
	got := map[string]Result{}
	for _, r := range Run(context.Background(), o) {
		if r.ID == "rootless.engine" {
			got[r.Node] = r
		}
	}
	if len(got) != 3 {
		t.Fatalf("%+v, want pc, mac and new", got)
	}
	if r := got["pc"]; r.Level != OK || r.Detail != "offers a rootless container engine to jobs (--needs rootless-engine)" {
		t.Errorf("pc: %+v", r)
	}
	if r := got["mac"]; r.Level != Warn || r.Detail != "a rootless container engine cannot start in a job there: procfs: mount failed" || r.Fix == "" {
		t.Errorf("mac: %+v", r)
	}
	if r := got["new"]; r.Level != Info || r.Detail != "its rootless-engine reading is not taken yet" {
		t.Errorf("new: %+v", r)
	}
}
