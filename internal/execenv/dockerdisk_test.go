package execenv

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// diskAPI is a fake Docker engine for the pass over a disk near its floor:
// it answers the build cache prune and /system/df, records every request
// and fails the test on any other (an image, a volume or a container is
// never touched by that pass).
type diskAPI struct {
	mu    sync.Mutex
	calls []string // "METHOD path?query" as received
	prune buildPrune
	df    systemDF
	fail  string // when set, the prune answers 500 with it
}

func newDiskAPI(t *testing.T, d *diskAPI) *dockerAPI {
	t.Helper()
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.calls = append(d.calls, r.Method+" "+r.URL.RequestURI())
		d.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/build/prune":
			if d.fail != "" {
				w.WriteHeader(500)
				json.NewEncoder(w).Encode(map[string]string{"message": d.fail})
				return
			}
			json.NewEncoder(w).Encode(d.prune)
		case r.Method == http.MethodGet && r.URL.Path == "/system/df":
			json.NewEncoder(w).Encode(d.df)
		default:
			t.Errorf("the pass for a disk near its floor sent %s %s", r.Method, r.URL.RequestURI())
			http.NotFound(w, r)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return newDockerAPI(sock)
}

func (d *diskAPI) seen() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

func (d *diskAPI) count(prefix string) int {
	n := 0
	for _, c := range d.seen() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// diskEnv is a manager whose Docker disk was measured at free of 100 GiB,
// with the fake engine behind it and a clock the test moves.
type diskEnv struct {
	te    *testEnv
	m     *manager
	api   *diskAPI
	clock time.Time
}

func newDiskEnv(t *testing.T, free int64, opt ...func(*Options)) *diskEnv {
	t.Helper()
	te := newTestEnv(t, func(o *Options, _ *tunables) {
		o.DiskFloor = 10 * gib
		o.BuildCacheOn = true // an engine that is not kran's own, switched on; the engine tests turn it off
		for _, f := range opt {
			f(o)
		}
	})
	e := &diskEnv{te: te, m: te.m, api: &diskAPI{}, clock: time.Date(2026, 12, 2, 4, 20, 0, 0, time.UTC)}
	e.m.now = func() time.Time { return e.clock }
	e.m.rtMu.Lock()
	e.m.dk = &dockerEnv{api: newDiskAPI(t, e.api)}
	e.m.rtMu.Unlock()
	e.disk(free)
	return e
}

// disk sets the Docker disk's free space as the last measure shows it.
func (e *diskEnv) disk(free int64) {
	e.m.ct.mu.Lock()
	e.m.ct.diskFree, e.m.ct.diskTotal, e.m.ct.diskAt = free, 100*gib, e.clock
	e.m.ct.mu.Unlock()
}

// settle waits for the pass's background work (the prune and the read of
// what holds the disk).
func (e *diskEnv) settle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.m.dt.mu.Lock()
		busy := e.m.dt.pruning || e.m.dt.reading
		e.m.dt.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the pass's background work did not end")
}

// A Docker disk within the margin of the floor (the floor plus the trim
// margin: here 10 GiB + 5 GiB) starts the node's trim pass by itself, once:
// the cache trim and the slot check are due at once, and Docker's build
// cache that nothing used for a day goes, by one prune call with that
// filter and nothing else. A second reaper pass while the disk stays near
// the floor does nothing more; the status says what it freed.
func TestDiskNearTheFloorTrimsBuildCacheOnce(t *testing.T) {
	e := newDiskEnv(t, 12*gib)
	m := e.m
	e.api.prune = buildPrune{CachesDeleted: []string{"a", "b", "c"}, SpaceReclaimed: 16 << 30}
	m.ct.mu.Lock()
	m.ct.last, m.ct.slotCheck = e.clock, e.clock
	m.ct.mu.Unlock()

	m.trimOnFloor(context.Background())
	e.settle(t)
	m.trimOnFloor(context.Background())
	e.settle(t)
	e.clock = e.clock.Add(time.Minute)
	m.trimOnFloor(context.Background())
	e.settle(t)

	if n := e.api.count("POST /build/prune"); n != 1 {
		t.Fatalf("%d prune calls, want 1: %v", n, e.api.seen())
	}
	var call string
	for _, c := range e.api.seen() {
		if strings.HasPrefix(c, "POST /build/prune") {
			call = c
		}
	}
	for _, want := range []string{"all=1", "until", "24h"} {
		if !strings.Contains(call, want) && !strings.Contains(strings.ReplaceAll(call, "%22", `"`), want) {
			t.Errorf("prune call %q lacks %q", call, want)
		}
	}
	st := m.buildCacheTrimStatus()
	if st == nil || st.Entries != 3 || st.Freed != 16<<30 || st.FreeBefore != 12*gib || st.Error != "" || st.Off {
		t.Fatalf("status %+v", st)
	}
	m.ct.mu.Lock()
	due := m.ct.last.IsZero() && m.ct.slotCheck.IsZero()
	m.ct.mu.Unlock()
	if !due {
		t.Error("the cache trim and the slot check were not made due")
	}
	if !strings.Contains(e.logText(), "removed 3 entries that nothing used for a day, 16 GiB freed") {
		t.Errorf("log lacks what it freed:\n%s", e.logText())
	}
}

func (e *diskEnv) logText() string {
	e.te.log.mu.Lock()
	defer e.te.log.mu.Unlock()
	return e.te.log.buf.String()
}

// Above the margin nothing runs; the pass is once per episode, at most
// once an hour across episodes, and again after a day while the disk stays
// near the floor.
func TestDiskFloorPassIsOncePerEpisode(t *testing.T) {
	e := newDiskEnv(t, 40*gib)
	m := e.m
	run := func() int {
		m.trimOnFloor(context.Background())
		e.settle(t)
		return e.api.count("POST /build/prune")
	}
	if n := run(); n != 0 {
		t.Fatalf("a disk with room: %d prunes", n)
	}
	e.disk(14 * gib) // within the margin of the floor (15 GiB)
	if n := run(); n != 1 {
		t.Fatalf("entering the margin: %d prunes", n)
	}
	// The episode ends and a new one within the hour of the last pass does
	// not start a pass.
	e.disk(40 * gib)
	run()
	e.clock = e.clock.Add(10 * time.Minute)
	e.disk(14 * gib)
	if n := run(); n != 1 {
		t.Fatalf("a new episode within an hour of the last pass: %d prunes", n)
	}
	// Two hours on, still near the floor: the same episode, no loop.
	e.clock = e.clock.Add(2 * time.Hour)
	e.disk(14 * gib)
	if n := run(); n != 1 {
		t.Fatalf("still near the floor 2 hours later: %d prunes (a loop)", n)
	}
	// An episode that ended and one an hour after the last pass: a pass.
	e.disk(40 * gib)
	run()
	e.clock = e.clock.Add(time.Minute)
	e.disk(14 * gib)
	if n := run(); n != 2 {
		t.Fatalf("a new episode more than an hour after the last pass: %d prunes", n)
	}
	// and an episode that lasts a day tries again.
	e.clock = e.clock.Add(25 * time.Hour)
	e.disk(14 * gib)
	if n := run(); n != 3 {
		t.Fatalf("a day into the episode: %d prunes", n)
	}
}

// The build cache step can be switched off; the status says so and Docker
// is not asked to prune.
func TestBuildCacheStepSwitchedOff(t *testing.T) {
	e := newDiskEnv(t, 12*gib, func(o *Options) { o.BuildCacheOff = true })
	e.m.trimOnFloor(context.Background())
	e.settle(t)
	if n := e.api.count("POST"); n != 0 {
		t.Fatalf("pruned although it is off: %v", e.api.seen())
	}
	if st := e.m.buildCacheTrimStatus(); st == nil || !st.Off {
		t.Fatalf("status %+v", st)
	}
	// On, with nothing run yet: no status.
	on := newDiskEnv(t, 40*gib)
	if st := on.m.buildCacheTrimStatus(); st != nil {
		t.Fatalf("status before a pass: %+v", st)
	}
}

// A prune Docker refuses is said, with its words, and does not repeat.
func TestBuildCacheStepSaysWhyItFailed(t *testing.T) {
	e := newDiskEnv(t, 12*gib)
	e.api.fail = "build cache is not supported here"
	e.m.trimOnFloor(context.Background())
	e.settle(t)
	st := e.m.buildCacheTrimStatus()
	if st == nil || !strings.Contains(st.Error, "build cache is not supported here") || st.Entries != 0 {
		t.Fatalf("status %+v", st)
	}
	e.m.trimOnFloor(context.Background())
	e.settle(t)
	if n := e.api.count("POST /build/prune"); n != 1 {
		t.Fatalf("%d prune calls", n)
	}
}

// What holds the disk: the three largest, by name and size, from what
// Docker reports; images and build cache as one each, every volume on its
// own.
func TestDiskHoldersNameTheLargestThree(t *testing.T) {
	var df systemDF
	df.LayersSize = 38_400_000_000
	df.Images = make([]struct {
		Size int64 `json:"Size"`
	}, 10)
	df.Volumes = []struct {
		Name      string                `json:"Name"`
		UsageData *struct{ Size int64 } `json:"UsageData"`
	}{
		{"kran-cache", &struct{ Size int64 }{24_720_000_000}},
		{"kran-slots", &struct{ Size int64 }{12_300_000_000}},
		{"pgtest_a", &struct{ Size int64 }{1_700_000_000}},
		{"unmeasured", &struct{ Size int64 }{-1}},
		{"nodata", nil},
	}
	df.BuildCache = make([]struct {
		Size int64 `json:"Size"`
	}, 179)
	df.BuildCache[0].Size = 21_300_000_000
	got := diskHolders(df)
	want := []proto.DiskHolder{
		{Name: "Docker images", Bytes: 38_400_000_000, Items: 10},
		{Name: "kran-cache", Bytes: 24_720_000_000},
		{Name: "Docker build cache", Bytes: 21_300_000_000, Items: 179},
	}
	if len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("holders %+v, want %+v", got, want)
	}
	if w := proto.DiskHoldersWords(got, fmtGiB); w != "Docker images 35.8 GiB (10), kran-cache 23 GiB, Docker build cache 19.8 GiB (179)" {
		t.Fatalf("words %q", w)
	}
}

// The node reads them while its disk is within the margin, shows them in
// the runtime's status, and drops them when the disk has room again.
func TestDiskHoldersReadWhileNearTheFloor(t *testing.T) {
	e := newDiskEnv(t, 12*gib)
	m := e.m
	e.api.df = systemDF{LayersSize: 5 << 30}
	if hs := m.diskHoldersStatus(); hs != nil {
		t.Fatalf("holders before any read: %+v", hs)
	}
	m.trimOnFloor(context.Background())
	e.settle(t)
	hs := m.diskHoldersStatus()
	if len(hs) != 1 || hs[0].Name != "Docker images" {
		t.Fatalf("holders %+v", hs)
	}
	// Not read again within diskHoldersEvery, again after it.
	reads := func() int { return e.api.count("GET /system/df") }
	n := reads()
	e.clock = e.clock.Add(time.Minute)
	e.disk(12 * gib)
	m.trimOnFloor(context.Background())
	e.settle(t)
	if reads() != n {
		t.Fatalf("read again within %s", diskHoldersEvery)
	}
	e.clock = e.clock.Add(diskHoldersEvery)
	e.disk(12 * gib)
	m.trimOnFloor(context.Background())
	e.settle(t)
	if reads() != n+1 {
		t.Fatalf("not read after %s: %d reads", diskHoldersEvery, reads())
	}
	// A read older than its time to live is not shown, and the disk with
	// room again drops it.
	e.clock = e.clock.Add(diskHoldersTTL + time.Minute)
	if hs := m.diskHoldersStatus(); hs != nil {
		t.Fatalf("a stale read is shown: %+v", hs)
	}
	e.clock = e.clock.Add(-diskHoldersTTL)
	e.disk(40 * gib)
	m.trimOnFloor(context.Background())
	if hs := m.diskHoldersStatus(); hs != nil {
		t.Fatalf("holders after the episode: %+v", hs)
	}
}

// The runtime's status carries both.
func TestRuntimesCarryTheDiskPass(t *testing.T) {
	e := newDiskEnv(t, 12*gib)
	m := e.m
	m.rtMu.Lock()
	m.runtimes = []proto.Runtime{{Kind: proto.RuntimeContainer, Available: true}}
	m.rtMu.Unlock()
	e.api.prune = buildPrune{CachesDeleted: []string{"x"}, SpaceReclaimed: 1 << 30}
	e.api.df = systemDF{LayersSize: 5 << 30}
	m.trimOnFloor(context.Background())
	e.settle(t)
	rts := m.Runtimes(context.Background())
	if len(rts) != 1 || rts[0].BuildCacheTrim == nil || rts[0].BuildCacheTrim.Entries != 1 || len(rts[0].DiskHolders) != 1 {
		t.Fatalf("runtimes %+v", rts)
	}
}

// The build cache step runs only on an engine kran owns (SPEC §6.2): a
// host's Docker, Docker Desktop and OrbStack hold other people's cache too.
// kran's own is the lima or colima VM whose disk the node reads; an explicit
// "on" switches the step on elsewhere, an explicit "off" beats the engine.
func TestBuildCacheStepRunsOnlyOnAnEngineKranOwns(t *testing.T) {
	ownVM := func(e **diskEnv) func(*Options) {
		return func(o *Options) {
			o.VMDisk = func() *proto.VMHostDisk {
				return &proto.VMHostDisk{Time: (*e).clock, Files: []string{"/x/diffdisk"}, HostFree: 100 * gib, HostTotal: 900 * gib}
			}
		}
	}
	var e *diskEnv
	for _, tc := range []struct {
		name   string
		opt    func(*Options)
		prunes int
		off    bool
		shared bool
	}{
		{"a shared engine, unset", func(o *Options) { o.BuildCacheOn = false }, 0, true, true},
		{"a shared engine, on", func(o *Options) {}, 1, false, false},
		{"kran's own VM, unset", func(o *Options) { o.BuildCacheOn = false; ownVM(&e)(o) }, 1, false, false},
		{"kran's own VM, off", func(o *Options) { o.BuildCacheOn = false; o.BuildCacheOff = true; ownVM(&e)(o) }, 0, true, false},
	} {
		e = newDiskEnv(t, 12*gib, tc.opt)
		e.m.trimOnFloor(context.Background())
		e.settle(t)
		if n := e.api.count("POST /build/prune"); n != tc.prunes {
			t.Errorf("%s: %d prunes, want %d", tc.name, n, tc.prunes)
		}
		st := e.m.buildCacheTrimStatus()
		if tc.off != (st != nil && st.Off) || (st != nil && st.Shared != tc.shared) {
			t.Errorf("%s: status %+v", tc.name, st)
		}
		if tc.shared && !strings.Contains(e.logText(), `not kran's own`) || tc.shared && !strings.Contains(e.logText(), `build_cache_trim = "on"`) {
			t.Errorf("%s: the log does not say why and the setting:\n%s", tc.name, e.logText())
		}
	}
}
