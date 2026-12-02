package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// daemonFor is a daemon's docker probe over dir, whose inspect answers
// from ctrs (ID -> StartedAt).
func daemonFor(dir string, logs *[]string, ctrs map[string]string) *dockerProbe {
	var mu sync.Mutex
	run := func(ctx context.Context, _ time.Duration, name string, args ...string) ([]byte, error) {
		var out strings.Builder
		for _, id := range args {
			if started, ok := ctrs[id]; ok {
				fmt.Fprintf(&out, "%s\t<no value>\t%s\t%d\t0hjobgone\n", id, started, int64(4<<30))
			}
		}
		return []byte(out.String()), nil
	}
	opts := Options{StateDir: dir, Logf: func(f string, a ...any) {
		mu.Lock()
		defer mu.Unlock()
		if logs != nil {
			*logs = append(*logs, fmt.Sprintf(f, a...))
		}
	}}
	p := newProberWith(opts, run)
	return p.docker
}

func readAt(d *dockerProbe, now time.Time, id string, mem int64) {
	d.trackOthers(context.Background(), DockerInfo{Binary: "docker"}, []dockerStat{{id: id, name: id, mem: mem}}, now)
}

const startedA = "2026-11-29T20:00:00Z"

func TestARestartKeepsALiveContainersPeakAndRecentUse(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA})
	readAt(d, now, "db", 3<<30)
	for i := 0; i < 160; i++ { // 13 minutes at 400 MiB: at rest
		now = now.Add(dockerStatsEvery)
		readAt(d, now, "db", 400<<20)
	}
	before := d.othersList
	if len(before) != 1 || before[0].Counted != 3<<30 || before[0].Lends != 3<<30-recentBooking(400<<20) {
		t.Fatalf("before the restart: %+v, want db counted by its recent use", before)
	}
	// The daemon restarts: a new probe over the same directory, its first read 5 s later.
	d2 := daemonFor(dir, nil, map[string]string{"db": startedA})
	now = now.Add(5 * time.Second)
	readAt(d2, now, "db", 400<<20)
	if len(d2.othersList) != 1 || d2.othersList[0].Counted != 3<<30 {
		t.Fatalf("after the restart: %+v, want the 3 GiB peak kept (not its 400 MiB use)", d2.othersList)
	}
	if d2.othersList[0].Lends != before[0].Lends {
		t.Fatalf("after the restart it lends %d, before %d: its recent use is kept", d2.othersList[0].Lends, before[0].Lends)
	}
	// A reading above its old peak is its peak, counted whole.
	now = now.Add(dockerStatsEvery)
	readAt(d2, now, "db", 3500<<20)
	if d2.othersList[0].Lends != 0 || d2.othersList[0].Counted != 3500<<20 {
		t.Fatalf("growth after the restart: %+v", d2.othersList[0])
	}
}

func TestARestartAfterALongGapKeepsThePeakButNotTheRecentUse(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA})
	readAt(d, now, "db", 3<<30)
	for i := 0; i < 160; i++ {
		now = now.Add(dockerStatsEvery)
		readAt(d, now, "db", 400<<20)
	}
	d2 := daemonFor(dir, nil, map[string]string{"db": startedA})
	now = now.Add(5 * time.Minute)
	readAt(d2, now, "db", 400<<20)
	if o := d2.othersList[0]; o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("after a long gap: %+v, want the peak counted and nothing lent", o)
	}
}

func TestAGoneContainersEntryIsDropped(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA, "gone": startedA})
	d.trackOthers(context.Background(), DockerInfo{Binary: "docker"}, []dockerStat{{id: "db", name: "db", mem: 2 << 30}, {id: "gone", name: "gone", mem: 1 << 30}}, now)
	if b, _ := os.ReadFile(filepath.Join(dir, othersStateFile)); !strings.Contains(string(b), `"gone"`) {
		t.Fatalf("both are saved: %s", b)
	}
	d2 := daemonFor(dir, nil, map[string]string{"db": startedA})
	now = now.Add(5 * time.Second)
	readAt(d2, now, "db", 100<<20)
	if _, ok := d2.restored["gone"]; ok || len(d2.restored) != 0 {
		t.Fatalf("restored still holds %v", d2.restored)
	}
	b, _ := os.ReadFile(filepath.Join(dir, othersStateFile))
	if strings.Contains(string(b), `"gone"`) || !strings.Contains(string(b), `"db"`) {
		t.Fatalf("the file after the first read: %s, want db only", b)
	}
	if d2.othersList[0].Counted != 2<<30 {
		t.Fatalf("db counts %d, want its 2 GiB peak", d2.othersList[0].Counted)
	}
}

func TestAChangedContainerStartsFresh(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA})
	readAt(d, now, "db", 3<<30)
	// Same ID, started again (a new StartedAt): a new life.
	d2 := daemonFor(dir, nil, map[string]string{"db": "2026-11-30T01:59:00Z"})
	now = now.Add(5 * time.Second)
	readAt(d2, now, "db", 200<<20)
	if d2.othersList[0].Counted != 200<<20 {
		t.Fatalf("a restarted container counts %d, want its own 200 MiB", d2.othersList[0].Counted)
	}
	// A different ID is no entry of its own.
	d3 := daemonFor(dir, nil, map[string]string{"db2": startedA})
	readAt(d3, now.Add(10*time.Second), "db2", 100<<20)
	if d3.othersList[0].Counted != 100<<20 {
		t.Fatalf("a new container counts %d, want 100 MiB", d3.othersList[0].Counted)
	}
}

func TestACorruptStateFileIsIgnoredWithALogLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), []byte(`{"version":1,"measure":"held","containers":{"db":`), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	d := daemonFor(dir, &logs, map[string]string{"db": startedA})
	readAt(d, time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC), "db", 300<<20)
	if len(logs) == 0 || !strings.Contains(logs[0], "ignoring") {
		t.Fatalf("logs %q, want an ignoring line", logs)
	}
	if d.othersList[0].Counted != 300<<20 {
		t.Fatalf("counts %d, want its use", d.othersList[0].Counted)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, othersStateFile)); !strings.Contains(string(b), `"peak"`) {
		t.Fatalf("the corrupt file is replaced by a good one: %s", b)
	}
}

func TestTheStateIsBoundedAndKranOwnAreLeftOut(t *testing.T) {
	d := daemonFor(t.TempDir(), nil, nil)
	for i := 0; i < othersStateCap+50; i++ {
		d.others[fmt.Sprintf("c%03d", i)] = &otherCtr{createdBy: "j", started: "s", peak: int64(i + 1)}
	}
	d.others["own"] = &otherCtr{kran: true, createdBy: "j", started: "s", peak: 1 << 40}
	d.others["svc"] = &otherCtr{started: "s", peak: 1 << 40}
	st := d.snapshotOthers()
	if len(st.Containers) != othersStateCap {
		t.Fatalf("%d entries, want %d", len(st.Containers), othersStateCap)
	}
	if _, ok := st.Containers["c000"]; ok {
		t.Fatalf("the smallest peak stays")
	}
	if _, ok := st.Containers["own"]; ok {
		t.Fatalf("kran's own container is saved")
	}
	if _, ok := st.Containers["svc"]; ok {
		t.Fatalf("a container no job created is saved")
	}
}

// A reading that changes what a container counts at is saved at once, not
// within the minute: a restart then never finds less than the daemon knew.
func TestAChangeOfTheRecentUseIsSavedAtOnce(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA})
	readAt(d, now, "db", 3<<30)
	for i := 0; i < 12; i++ { // a minute of quiet
		now = now.Add(dockerStatsEvery)
		readAt(d, now, "db", 400<<20)
	}
	// A reading of 2 GiB, below the peak, and nothing else: its bucket is saved now.
	now = now.Add(dockerStatsEvery * 7) // a new bucket (30 s later)
	readAt(d, now, "db", 2<<30)
	d2 := daemonFor(dir, nil, map[string]string{"db": startedA})
	now = now.Add(5 * time.Second)
	readAt(d2, now, "db", 400<<20)
	kept := false
	for _, sp := range d2.others["db"].spans {
		kept = kept || sp.hi == 2<<30
	}
	if !kept {
		t.Fatalf("restored buckets %+v, want the 2 GiB reading kept", d2.others["db"].spans)
	}
}

// olderState writes an older kran's state file (version 1) into dir: every
// container peaked at 3 GiB and, by that file, rests at 400 MiB.
func olderState(t *testing.T, dir string, ids ...string) {
	t.Helper()
	var ctrs []string
	for _, id := range ids {
		ctrs = append(ctrs, `"`+id+`":{"started":"`+startedA+`","created_by":"0hjobgone","peak":3221225472,`+
			`"quiet":"2026-12-01T08:00:00Z","last":"2026-12-01T08:59:55Z","spans":[{"at":"2026-12-01T08:59:30Z","hi":419430400}],`+
			`"rests":true,"level":419430400}`)
	}
	b := []byte(`{"version":1,"containers":{` + strings.Join(ctrs, ",") + `}}`)
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// An upgrade keeps the peaks of an older kran's file, which counted page
// cache and so are never below what the containers held: they stand at the
// first reading of what each holds, an hour later and after the next
// restart. That file's readings and rests are not taken, so nothing is given
// back until the new readings cover a window.
func TestAnOlderKransPeaksAreCarriedOver(t *testing.T) {
	dir := t.TempDir()
	ids := []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	olderState(t, dir, ids...)
	limits := map[string]int64{}
	var stats []dockerStat
	for _, id := range ids {
		limits[id] = 4 << 30
		stats = append(stats, dockerStat{id: id, name: id, mem: 500 << 20})
	}
	var logs []string
	opts := Options{StateDir: dir, Logf: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
	newDaemon := func() *heldFeed {
		f := newHeldFeed(t, opts, limits)
		for _, id := range ids {
			f.held[id] = 400 << 20
		}
		return f
	}
	f := newDaemon()
	f.read(0, stats...)
	if f.d.othersBooked != 18<<30 || f.d.othersUsed != 6*400<<20 || f.d.othersLent != 0 {
		t.Fatalf("first held reading: booked %d MiB, held %d MiB, given back %d MiB; want 18432, 2400, 0",
			f.d.othersBooked>>20, f.d.othersUsed>>20, f.d.othersLent>>20)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "its peaks are kept") {
		t.Fatalf("logs %q", logs)
	}
	for end := f.now.Add(time.Hour); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	if want := 4 * (3<<30 - recentBooking(400<<20)); f.d.othersBooked != 18<<30 || f.d.othersLent != want {
		t.Fatalf("an hour later: booked %d MiB, given back %d; want 18432 MiB, %d", f.d.othersBooked>>20, f.d.othersLent, want)
	}
	g := newDaemon()
	g.now = f.now
	g.read(dockerStatsEvery, stats...)
	if g.d.othersBooked != 18<<30 {
		t.Fatalf("after the next restart: booked %d MiB, want 18432", g.d.othersBooked>>20)
	}
}

// A peak taken from the file counts whole before anything of the container
// was read, its use not read; the rest that file names is not taken, so a
// first reading within it gives nothing back.
func TestACarriedPeakCountsBeforeItsFirstReading(t *testing.T) {
	dir := t.TempDir()
	olderState(t, dir, "db")
	f := newHeldFeed(t, Options{StateDir: dir}, map[string]int64{"db": 4 << 30})
	l := f.read(0, dockerStat{id: "db", name: "db"})
	if len(l) != 1 || f.d.othersBooked != 3<<30 {
		t.Fatalf("unread: %+v, booked %d MiB, want its 3 GiB peak", l, f.d.othersBooked>>20)
	}
	// Carried: an older kran's peak; nothing of it measured by this build yet.
	if want := (proto.OtherContainer{Name: "db", Counted: 3 << 30, CreatedBy: "0hjobgone", Carried: true}); l[0] != want {
		t.Fatalf("unread: %+v, want %+v", l[0], want)
	}
	l = f.read(dockerStatsEvery, dockerStat{id: "db", name: "db", mem: 400 << 20})
	if want := (proto.OtherContainer{Name: "db", Counted: 3 << 30, Used: 400 << 20, CreatedBy: "0hjobgone", Carried: true, Measured: 400 << 20}); l[0] != want {
		t.Fatalf("first read by docker stats: %+v, want %+v", l[0], want)
	}
}

// A restart keeps the level a server rests at, so a wake after it is still
// seen: not resting afresh at what the window then holds, the wake included.
func TestARestartKeepsTheRestLevel(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	d := daemonFor(dir, nil, map[string]string{"db": startedA})
	readAt(d, now, "db", 3<<30)
	for i := 0; i < 160; i++ {
		now = now.Add(dockerStatsEvery)
		readAt(d, now, "db", 400<<20)
	}
	now = now.Add(dockerStatsEvery)
	readAt(d, now, "db", 600<<20) // within its booking
	if o := d.othersList[0]; o.Lends != 3<<30-recentBooking(400<<20) {
		t.Fatalf("before the restart: %+v", o)
	}
	d2 := daemonFor(dir, nil, map[string]string{"db": startedA})
	now = now.Add(5 * time.Second)
	readAt(d2, now, "db", 800<<20)
	if o := d2.othersList[0]; o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("a wake right after the restart: %+v, want it counted at its peak", o)
	}
}

// parentSavedCtr, parentSavedSpan and parentSavedState are the state file as
// the build before held memory was counted declares it, copied from it: what
// a node that goes back to that build reads, and writes back.
type parentSavedCtr struct {
	Started   string            `json:"started"`
	CreatedBy string            `json:"created_by"`
	Peak      int64             `json:"peak"`
	Quiet     time.Time         `json:"quiet"`
	Last      time.Time         `json:"last"`
	Spans     []parentSavedSpan `json:"spans,omitempty"`
	Rests     bool              `json:"rests,omitempty"`
	Level     int64             `json:"level,omitempty"`
}

type parentSavedSpan struct {
	At time.Time `json:"at"`
	Hi int64     `json:"hi"`
}

type parentSavedState struct {
	Version    int                       `json:"version"`
	Containers map[string]parentSavedCtr `json:"containers"`
}

// parentRead is that build's read of the state file in dir: it takes a file
// of version 1 and no other.
func parentRead(t *testing.T, dir string) (parentSavedState, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, othersStateFile))
	if err != nil {
		t.Fatal(err)
	}
	var st parentSavedState
	err = json.Unmarshal(b, &st)
	return st, err == nil && st.Version == 1
}

// parentRewrite is a node gone back to that build: it keeps the peaks of a
// file it reads, or, of one it does not, knows only what it sees now (seen),
// and writes its own file over it, with its own fields alone.
func parentRewrite(t *testing.T, dir string, seen int64, ids ...string) {
	t.Helper()
	st, ok := parentRead(t, dir)
	if !ok {
		st = parentSavedState{Version: 1, Containers: map[string]parentSavedCtr{}}
	}
	for _, id := range ids {
		c := st.Containers[id]
		if !ok {
			c = parentSavedCtr{Started: startedA, CreatedBy: "0hjobgone"}
		}
		c.Peak = max(c.Peak, seen)
		st.Containers[id] = c
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// restedServers runs six servers that peaked at 3 GiB and have rested at
// 400 MiB for an hour, their state saved in dir, and returns what a daemon
// started over dir at a given time counts at its first read.
func restedServers(t *testing.T, dir string) (ids []string, last time.Time, restart func(now time.Time) *heldFeed) {
	t.Helper()
	ids = []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	limits := map[string]int64{}
	var stats []dockerStat
	for _, id := range ids {
		limits[id] = 4 << 30
		stats = append(stats, dockerStat{id: id, name: id, mem: 500 << 20})
	}
	daemon := func(held int64) *heldFeed {
		f := newHeldFeed(t, Options{StateDir: dir}, limits)
		for _, id := range ids {
			f.held[id] = held
		}
		return f
	}
	f := daemon(3 << 30)
	f.read(0, stats...)
	for _, id := range ids {
		f.held[id] = 400 << 20
	}
	for end := f.now.Add(time.Hour); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	if want := 4 * (3<<30 - recentBooking(400<<20)); f.d.othersBooked != 18<<30 || f.d.othersLent != want {
		t.Fatalf("rested: booked %d MiB, given back %d; want 18432 MiB, %d", f.d.othersBooked>>20, f.d.othersLent, want)
	}
	return ids, f.now, func(now time.Time) *heldFeed {
		g := daemon(400 << 20)
		g.now = now
		g.read(dockerStatsEvery, stats...)
		return g
	}
}

// A node that goes back to the build before keeps every peak: the file is of
// the version that build reads, and its fields mean there what they meant,
// the peaks and the rests.
func TestAnOlderKranReadsTheStateFile(t *testing.T) {
	dir := t.TempDir()
	ids, _, _ := restedServers(t, dir)
	st, ok := parentRead(t, dir)
	if !ok || len(st.Containers) != len(ids) {
		t.Fatalf("an older kran reads %v: version %d, %d containers; want version 1 with %d", ok, st.Version, len(st.Containers), len(ids))
	}
	for _, id := range ids {
		c := st.Containers[id]
		if c.Started != startedA || c.CreatedBy != "0hjobgone" || c.Peak != 3<<30 || !c.Rests || c.Level != 400<<20 || c.Last.IsZero() || len(c.Spans) == 0 {
			t.Fatalf("%s as an older kran reads it: %+v", id, c)
		}
	}
}

// A node that goes back and forward again keeps every peak: the older build
// writes the file back with its own fields alone, and from that file the
// peaks are taken and nothing is given back until new readings cover a
// window.
func TestPeaksSurviveGoingBackToAnOlderKranAndForwardAgain(t *testing.T) {
	dir := t.TempDir()
	ids, last, restart := restedServers(t, dir)
	parentRewrite(t, dir, 500<<20, ids...)
	g := restart(last.Add(time.Minute))
	if g.d.othersBooked != 18<<30 || g.d.othersLent != 0 {
		t.Fatalf("forward again: booked %d MiB, given back %d MiB; want 18432, 0", g.d.othersBooked>>20, g.d.othersLent>>20)
	}
}

// The mark says what the file's figures count: with it a restart takes the
// rests too and gives back at once; the same file without it is an older
// build's, of which only the peaks are taken.
func TestAStateFileWithoutTheMarkGivesOnlyItsPeaks(t *testing.T) {
	for _, marked := range []bool{true, false} {
		dir := t.TempDir()
		_, last, restart := restedServers(t, dir)
		path := filepath.Join(dir, othersStateFile)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file map[string]any
		if err := json.Unmarshal(b, &file); err != nil {
			t.Fatal(err)
		}
		if file["measure"] != "held" {
			t.Fatalf("the file is marked %v, want held", file["measure"])
		}
		if !marked {
			delete(file, "measure")
		}
		if b, err = json.Marshal(file); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		g := restart(last.Add(5 * time.Second))
		if g.d.othersBooked != 18<<30 || (g.d.othersLent > 0) != marked {
			t.Fatalf("marked %v: booked %d MiB, given back %d MiB", marked, g.d.othersBooked>>20, g.d.othersLent>>20)
		}
	}
}
