package metrics

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), []byte(`{"version":2,"containers":{"db":`), 0o600); err != nil {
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

// An older kran's file holds peaks that counted page cache: they are not
// read, and the log says why.
func TestAnOlderKransPeaksAreNotRead(t *testing.T) {
	dir := t.TempDir()
	old := `{"version":1,"containers":{"db":{"started":"` + startedA + `","created_by":"0hjobgone","peak":4294967296}}}`
	if err := os.WriteFile(filepath.Join(dir, othersStateFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs []string
	d := daemonFor(dir, &logs, map[string]string{"db": startedA})
	readAt(d, time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC), "db", 300<<20)
	if d.othersList[0].Counted != 300<<20 {
		t.Fatalf("counts %d, want what it holds", d.othersList[0].Counted)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "counted page cache") {
		t.Fatalf("logs %q", logs)
	}
}
