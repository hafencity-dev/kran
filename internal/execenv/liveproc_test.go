package execenv

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The live pass by process (liveproc.go) and its aim above the reserve
// (SPEC §6.2, "while jobs run").

// liveCacheSet writes GOCACHE files last used ago each, one MiB each.
func liveCacheSet(t *testing.T, cache string, now time.Time, ago map[string]time.Duration) map[string]string {
	t.Helper()
	cacheFixture(t, cache, cacheLockFile, 0, now)
	paths := map[string]string{}
	i := 0
	for name, d := range ago {
		rel := fmt.Sprintf("go-build/%02x/%s", i, name)
		cacheFixture(t, cache, rel, 1<<20, now.Add(-d))
		paths[name] = filepath.Join(cache, rel)
		i++
	}
	return paths
}

// A job that has run for three hours, whose current go command started
// 30 minutes ago: by its start nothing younger than four hours may go; by
// its processes, what no process now running can have used goes, and the
// entries the running go command may hold, and the one it just wrote,
// stay (the running job's own entries survive).
func TestLivePassByProcessKeepsTheRunningJobsEntries(t *testing.T) {
	ago := map[string]time.Duration{
		"cold":    3 * time.Hour,                // unused since before the go command started, less an hour
		"maybe":   80 * time.Minute,             // the go command (started 30 min ago) may have looked it up
		"written": 10 * time.Minute,             // the running job wrote it
		"edge":    95*time.Minute - time.Second, // just inside the cutoff (30 min + 1 h 05)
	}
	for _, byProcess := range []bool{false, true} {
		cache, tools := liveDirs(t)
		now := time.Now()
		paths := liveCacheSet(t, cache, now, ago)
		o := liveTestOpts(cache, tools, time.Now)
		o.Recent = 0
		if byProcess {
			o.Cutoff, o.ByProcess = now.Add(-30*time.Minute-time.Hour-cacheClockMargin), true
		} else {
			o.Cutoff = now.Add(-3*time.Hour - time.Hour - cacheClockMargin) // the job's start less an hour
		}
		rep, err := trimCaches(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"maybe", "written", "edge"} {
			if !exists(paths[name]) {
				t.Errorf("byProcess=%t: %s was deleted although the running go command may use it", byProcess, name)
			}
		}
		if got := exists(paths["cold"]); got == byProcess {
			t.Errorf("byProcess=%t: the cold entry kept=%t (%+v)", byProcess, got, rep)
		}
	}
}

// With no process that may hold a cache path, an entry unused for the hour
// Go's mtime may lag (and the clock margin) goes, and none younger.
func TestLivePassByProcessWithoutReadersKeepsTheLastHour(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	paths := liveCacheSet(t, cache, now, map[string]time.Duration{"old": 70 * time.Minute, "hour": 50 * time.Minute})
	o := liveTestOpts(cache, tools, time.Now)
	o.Cutoff, o.ByProcess = now.Add(-time.Hour-cacheClockMargin), true
	if _, err := trimCaches(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	if exists(paths["old"]) || !exists(paths["hour"]) {
		t.Errorf("old kept=%t, hour kept=%t: want old deleted, the last hour kept", exists(paths["old"]), exists(paths["hour"]))
	}
}

// A live pass trims while the disk keeps less than its aim (the reserve
// plus the margin) though it is above the reserve and the caches are
// within their budget, and only down to the aim; without an aim it leaves
// such a disk alone.
func TestLivePassAimsAboveTheReserve(t *testing.T) {
	for _, aim := range []int64{0, 40 * gib} {
		cache, tools := liveDirs(t)
		now := time.Now()
		ago := map[string]time.Duration{}
		for i := 0; i < 6; i++ {
			ago[fmt.Sprintf("e%d", i)] = 3*time.Hour + time.Duration(i)*time.Minute
		}
		paths := liveCacheSet(t, cache, now, ago)
		free := 40*gib - 3<<20 // 3 MiB under the aim
		o := liveTestOpts(cache, tools, time.Now)
		o.Budget, o.Reserve, o.Floor, o.Aim = 1<<40, 30*gib, 10*gib, aim
		o.Cutoff, o.ByProcess = now.Add(-time.Hour-cacheClockMargin), true
		o.DiskSpace = func(string) (int64, int64, error) { return free, 200 * gib, nil }
		rep, err := trimCaches(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		left := 0
		for _, p := range paths {
			if exists(p) {
				left++
			}
		}
		switch {
		case aim == 0 && (rep.Removed != 0 || left != 6):
			t.Errorf("no aim, disk above the reserve: removed %d, want none", rep.Removed)
		case aim > 0 && rep.Removed != 3:
			t.Errorf("aim 3 MiB above the free space: removed %d entries, want exactly 3 (%+v)", rep.Removed, rep)
		}
	}
}

// --reader-age sets the cutoff on the trim's own clock and the shorter
// live age; a file older than age + an hour + the margin goes, a younger
// one stays.
func TestCacheTrimCLIReaderAge(t *testing.T) {
	cache, tools := liveDirs(t)
	now := time.Now()
	paths := liveCacheSet(t, cache, now, map[string]time.Duration{"gone": 2 * time.Hour, "kept": 80 * time.Minute})
	var out, errb bytes.Buffer
	code := cacheTrimCLI([]string{"--cache", cache, "--tools", tools, "--budget", "1", "--reserve", "1", "--floor", "1", "--live", "--reader-age", "1200"}, &out, &errb)
	if code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	if exists(paths["gone"]) || !exists(paths["kept"]) {
		t.Errorf("gone kept=%t, kept kept=%t (%s)", exists(paths["gone"]), exists(paths["kept"]), out.String())
	}
}

// readerDocker answers the API paths cacheReaderAge asks.
type readerDocker map[string]any

func (f readerDocker) get(_ context.Context, path string, v any) error {
	r, ok := f[path]
	if !ok {
		return &dockerError{status: 404, msg: "no such path " + path}
	}
	if err, ok := r.(error); ok {
		return err
	}
	b, _ := json.Marshal(r)
	return json.Unmarshal(b, v)
}

func topOf(rows ...[3]string) containerTop {
	t := containerTop{Titles: []string{"PID", "ELAPSED", "COMMAND"}}
	for _, r := range rows {
		t.Processes = append(t.Processes, []string{r[0], r[1], r[2]})
	}
	return t
}

func topPath(id string) string { return "/containers/" + id + "/top?ps_args=-eo+pid%2Cetimes%2Ccomm" }

// sysNow is the Docker host's clock in the fakes below.
var sysNow = time.Date(2026, 11, 30, 12, 5, 0, 0, time.UTC)

// ctr is a container in /containers/json, created ago seconds before sysNow.
func ctr(id, name string, ago int64, mounts ...map[string]string) map[string]any {
	return map[string]any{"Id": id, "Names": []string{"/" + name}, "Created": sysNow.Unix() - ago, "Mounts": mounts}
}

// The age read: the oldest process that may hold a cache path, over the
// containers that mount the cache volume or a directory in it; shells and
// kran's own helpers do not count, make and xargs do, a container without
// the cache (a database a job started days ago) does not count, nor the
// trim.
func TestCacheReaderAgeReadsTheContainersThatMountTheCache(t *testing.T) {
	mp := "/var/lib/docker/volumes/kran-cache/_data"
	list := []map[string]any{
		ctr("job", "kran-job-1", 10800, map[string]string{"Type": "volume", "Name": "kran-cache", "Source": mp}),
		ctr("sib", "sib", 2400, map[string]string{"Type": "bind", "Source": mp + "/home/.cache/go-build"}),
		ctr("db", "pg", 400000, map[string]string{"Type": "volume", "Name": "pgdata", "Source": "/var/lib/docker/volumes/pgdata/_data"}),
		ctr("trim", "kran-cache-trim", 30, map[string]string{"Type": "volume", "Name": "kran-cache", "Source": mp}),
		ctr("near", "near", 5, map[string]string{"Type": "bind", "Source": mp + "-other/x"}),
	}
	f := readerDocker{
		"/volumes/kran-cache": map[string]string{"Mountpoint": mp},
		"/info":               map[string]any{"SystemTime": sysNow},
		"/containers/json":    list,
		topPath("job"): topOf([3]string{"1", "10800", "docker-init"}, [3]string{"2", "10800", "bash"},
			[3]string{"4", "10790", "kran"}, [3]string{"5", "10790", "sleep"}, [3]string{"6", "1800", "go"}, [3]string{"7", "60", "compile"}),
		topPath("sib"): topOf([3]string{"1", "2400", "docker-init"}, [3]string{"9", "2400", "golangci-lint"}),
		topPath("db"):  topOf([3]string{"8", "400000", "postgres"}),
	}
	age, ok := cacheReaderAge(context.Background(), f.get, "kran-cache", "kran-cache-trim")
	if !ok || age != 2400 {
		t.Errorf("age %d ok %t: want 2400 (the sibling's lint run; the job's go command is 1800, its shells do not count)", age, ok)
	}
	// Only shells and helpers: no reader at all.
	f[topPath("sib")] = topOf([3]string{"1", "2400", "docker-init"}, [3]string{"9", "2400", "sh"})
	if age, ok = cacheReaderAge(context.Background(), f.get, "kran-cache", "kran-cache-trim"); !ok || age != 1800 {
		t.Errorf("age %d ok %t: want 1800", age, ok)
	}
	// An unknown program counts, however long it runs; so do make and
	// xargs, which carry paths to later commands.
	for _, prog := range []string{"node", "make", "xargs"} {
		f[topPath("sib")] = topOf([3]string{"1", "2400", "docker-init"}, [3]string{"9", "2399", prog})
		if age, _ = cacheReaderAge(context.Background(), f.get, "kran-cache", "kran-cache-trim"); age != 2399 {
			t.Errorf("%s: age %d, it must count", prog, age)
		}
	}
}

// B1 (review 2026-11-30): ps ages run on the monotonic clock, which stops
// while a Mac sleeps under its Docker VM, so after a sleep the processes
// look younger than they are. A container whose oldest process is younger
// than the container by more than the clock margin fails the read (the
// cutoff by the oldest job's start applies): a go test that started at
// 10:00, slept 10:02-12:02 and is read at 12:05 shows 5 minutes in a
// container created 2 h 5 min before. A slip up to 60 s reads (well
// inside the cutoff's 5-minute margin), 61 s does not.
func TestCacheReaderAgeFailsAfterTheVMClockSlipped(t *testing.T) {
	mp := "/v/kran-cache/_data"
	read := func(created, initAge, goAge int64) (int64, bool) {
		f := readerDocker{
			"/volumes/kran-cache": map[string]string{"Mountpoint": mp},
			"/info":               map[string]any{"SystemTime": sysNow},
			"/containers/json":    []map[string]any{ctr("job", "kran-job-1", created, map[string]string{"Type": "volume", "Name": "kran-cache"})},
			topPath("job"):        topOf([3]string{"1", fmt.Sprint(initAge), "docker-init"}, [3]string{"6", fmt.Sprint(goAge), "go"}),
		}
		return cacheReaderAge(context.Background(), f.get, "kran-cache", "t")
	}
	if _, ok := read(125*60, 5*60, 5*60); ok {
		t.Error("a container created 2 h 5 min ago whose processes are 5 minutes old (a Mac that slept 2 h) was read")
	}
	if _, ok := read(86400, 60, 60); ok {
		t.Error("a container restarted a day after its creation was read")
	}
	if age, ok := read(3600+60, 3600, 1800); !ok || age != 1800 {
		t.Errorf("a slip of 60 s: age %d ok %t, want 1800", age, ok)
	}
	if _, ok := read(3600+61, 3600, 1800); ok {
		t.Error("a slip of 61 s was read: the bound is 60 s, well inside the cutoff's 5-minute margin")
	}
}

// Any part that cannot be read makes the read fail (the pass falls back
// to the oldest job's start): a container's process list, the list, the
// volume, a shape not asked for.
func TestCacheReaderAgeFailsClosed(t *testing.T) {
	mp := "/v/kran-cache/_data"
	base := func() readerDocker {
		return readerDocker{
			"/volumes/kran-cache": map[string]string{"Mountpoint": mp},
			"/info":               map[string]any{"SystemTime": sysNow},
			"/containers/json":    []map[string]any{ctr("job", "j", 5, map[string]string{"Type": "volume", "Name": "kran-cache"})},
			topPath("job"):        topOf([3]string{"1", "5", "go"}),
		}
	}
	if _, ok := cacheReaderAge(context.Background(), base().get, "kran-cache", "t"); !ok {
		t.Fatal("the base case must read")
	}
	cases := map[string]func(readerDocker){
		"top fails":  func(f readerDocker) { f[topPath("job")] = errors.New("ps: unknown option etimes") },
		"list fails": func(f readerDocker) { f["/containers/json"] = errors.New("api down") },
		"no volume":  func(f readerDocker) { delete(f, "/volumes/kran-cache") },
		"no clock":   func(f readerDocker) { delete(f, "/info") },
		"other titles": func(f readerDocker) {
			f[topPath("job")] = containerTop{Titles: []string{"UID", "PID", "CMD"}, Processes: [][]string{{"0", "1", "go"}}}
		},
		"age not a num": func(f readerDocker) { f[topPath("job")] = topOf([3]string{"1", "1-02:03:04", "go"}) },
	}
	for name, mod := range cases {
		f := base()
		mod(f)
		if _, ok := cacheReaderAge(context.Background(), f.get, "kran-cache", "t"); ok {
			t.Errorf("%s: the read did not fail", name)
		}
	}
}

// The tight cadence: below the reserve plus the margin (measured fresh)
// the live pass's aim is that sum; above it, or with a stale measurement,
// it is not tight. The margin is the configured one, else max(5 GiB, 5%).
func TestLiveTightAndTheMargin(t *testing.T) {
	m := &manager{now: time.Now}
	m.opts.DiskReserve = 42 * gib
	total := int64(212 * gib)
	if got := m.trimMargin(total); got != total/20 {
		t.Errorf("margin %d, want 5%% of the disk", got)
	}
	if got := m.trimMargin(40 * gib); got != 5*gib {
		t.Errorf("margin of a small disk %d, want 5 GiB", got)
	}
	m.opts.CacheTrimMargin = 10 * gib
	m.ct.diskTotal, m.ct.diskAt = total, time.Now()
	for _, c := range []struct {
		free  int64
		tight bool
	}{{60 * gib, false}, {52*gib + 1, false}, {52*gib - 1, true}, {39 * gib, true}} {
		m.ct.diskFree = c.free
		tight, aim := m.liveTightLocked(time.Now())
		if tight != c.tight || (tight && aim != 52*gib) {
			t.Errorf("free %s: tight %t aim %s, want %t", fmtGiB(c.free), tight, fmtGiB(aim), c.tight)
		}
	}
	m.ct.diskAt = time.Now().Add(-time.Hour)
	if tight, _ := m.liveTightLocked(time.Now()); tight {
		t.Error("a stale measurement must not count as tight")
	}
}

// A live pass that leaves the disk at its reserve ends a pause for a
// starved trim (container jobs start again); one that leaves it below
// does not; a live pass that deleted nothing marks the cadence idle.
func TestALivePassAtTheReserveEndsThePause(t *testing.T) {
	var logs []string
	m := &manager{now: time.Now, logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
	for _, c := range []struct {
		free    int64
		removed int
		ends    bool
	}{{30 * gib, 4, false}, {43 * gib, 4, true}, {43 * gib, 0, true}} {
		m.ct.pause, m.ct.live = time.Now().Add(-5*time.Minute), true
		m.ct.mu.Lock()
		m.trimEndedLocked(cacheReport{Total: 212 * gib, Free: c.free, Reserve: 42 * gib, Removed: c.removed}, nil)
		m.ct.mu.Unlock()
		if ended := m.ct.pause.IsZero(); ended != c.ends {
			t.Errorf("free %s: pause ended %t, want %t", fmtGiB(c.free), ended, c.ends)
		}
		if m.ct.liveIdle != (c.removed == 0) {
			t.Errorf("removed %d: liveIdle %t", c.removed, m.ct.liveIdle)
		}
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "container jobs start again") {
		t.Errorf("no log of the pause's end: %q", logs)
	}
}

// Idle workspaces on the Docker disk go below the reserve plus the margin
// (the volume layouts), on this machine's own disk below the reserve only,
// and an urgent want is never widened.
func TestSlotAimOnTheDockerDisk(t *testing.T) {
	m := &manager{now: time.Now}
	m.opts.DiskReserve, m.opts.CacheTrimMargin = 42*gib, 10*gib
	total := int64(212 * gib)
	if got := m.slotAim(locVolume, total, 0); got != 52*gib {
		t.Errorf("Docker disk: aim %s, want reserve plus margin", fmtGiB(got))
	}
	if got := m.slotAim(locHost, total, 0); got != 42*gib {
		t.Errorf("host disk: aim %s, want the reserve", fmtGiB(got))
	}
	if got := m.slotAim(locVolume, total, 60*gib); got != 60*gib {
		t.Errorf("urgent want: aim %s, want the want", fmtGiB(got))
	}
}

// The step that hands the read to the trim (review 2026-11-30, mutations
// M3 and M4): a reader of 3 hours reaches the trim as --reader-age of at
// least 10800 and no --cutoff; a failed read leaves the job-start cutoff
// (--cutoff) and no --reader-age; the wall-clock time since the read (a
// Mac asleep in between) is added to the age, never taken from it.
func TestLiveArgsHandTheReadAgeToTheTrim(t *testing.T) {
	mp := "/v/kran-cache/_data"
	good := readerDocker{
		"/volumes/kran-cache": map[string]string{"Mountpoint": mp},
		"/info":               map[string]any{"SystemTime": sysNow},
		"/containers/json":    []map[string]any{ctr("job", "kran-job-1", 10800, map[string]string{"Type": "volume", "Name": "kran-cache"})},
		topPath("job"):        topOf([3]string{"1", "10800", "docker-init"}, [3]string{"6", "10800", "go"}),
	}
	clock := time.Date(2026, 11, 30, 12, 5, 0, 0, time.UTC)
	m := &manager{ns: "kran", now: func() time.Time { return clock }}
	cutoff := clock.Add(-4 * time.Hour)
	flag := func(args []string, name string) (int64, bool) {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == name {
				var v int64
				fmt.Sscan(args[i+1], &v)
				return v, true
			}
		}
		return 0, false
	}
	live := &liveArgs{cutoff: cutoff, readerAge: -1}
	m.readLiveArgs(context.Background(), good.get, live)
	args := liveCLIArgs(live, clock)
	if age, has := flag(args, "--reader-age"); !has || age < 10800 {
		t.Errorf("a 3 h reader: %v, want --reader-age >= 10800", args)
	}
	if _, has := flag(args, "--cutoff"); has {
		t.Errorf("a read age and a cutoff both: %v", args)
	}
	// Two hours on the wall clock between the read and the trim's start.
	if age, _ := flag(liveCLIArgs(live, clock.Add(2*time.Hour)), "--reader-age"); age < 10800+7200 {
		t.Errorf("after 2 h asleep: --reader-age %d, want >= %d", age, 10800+7200)
	}
	failed := readerDocker{}
	for k, v := range good {
		failed[k] = v
	}
	failed[topPath("job")] = errors.New("ps: unknown option etimes")
	live = &liveArgs{cutoff: cutoff, readerAge: -1}
	m.readLiveArgs(context.Background(), failed.get, live)
	args = liveCLIArgs(live, clock)
	if _, has := flag(args, "--reader-age"); has {
		t.Errorf("a failed read reached the trim: %v", args)
	}
	if c, has := flag(args, "--cutoff"); !has || c != cutoff.Unix() {
		t.Errorf("a failed read: %v, want --cutoff %d", args, cutoff.Unix())
	}
}

// until is a promise: past it the runtime is no longer held, though the
// reaper ends the pause only at its next tick.
func TestTheHoldEndsAtItsUntil(t *testing.T) {
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	m := &manager{now: func() time.Time { return clock }}
	m.ct.pause = clock
	if _, h := m.cachePause(); h == nil || !h.Until.Equal(clock.Add(cachePauseMax)) {
		t.Fatalf("hold %+v", h)
	}
	clock = clock.Add(cachePauseMax + time.Second)
	if r, h := m.cachePause(); h != nil || r != "" {
		t.Errorf("past until: %q %+v", r, h)
	}
}
