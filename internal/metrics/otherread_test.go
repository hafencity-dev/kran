package metrics

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// heldFeed is a probe whose containers (all created by an ended job) answer
// held reads from held; an ID missing there fails to be read.
type heldFeed struct {
	t     *testing.T
	d     *dockerProbe
	now   time.Time
	held  map[string]int64
	asked []string
}

func newHeldFeed(t *testing.T, opts Options, limits map[string]int64) *heldFeed {
	f := &heldFeed{t: t, now: time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), held: map[string]int64{}}
	run := func(_ context.Context, _ time.Duration, _ string, args ...string) ([]byte, error) {
		var out strings.Builder
		for _, id := range args {
			if lim, ok := limits[id]; ok {
				fmt.Fprintf(&out, "%s\t<no value>\t%s\t%d\t0hjobgone\n", id, startedA, lim)
			}
		}
		return []byte(out.String()), nil
	}
	f.d = newProberWith(opts, run).docker
	f.d.held = func(_ context.Context, _, id string) (int64, bool, error) {
		f.asked = append(f.asked, id)
		n, ok := f.held[id]
		if !ok {
			return 0, false, errors.New("no answer")
		}
		return n, true, nil
	}
	return f
}

var unixInfo = DockerInfo{Binary: "docker", Endpoint: "unix:///run/docker.sock"}

// read is one stats read after d with docker stats' own figures.
func (f *heldFeed) read(d time.Duration, stats ...dockerStat) []proto.OtherContainer {
	f.t.Helper()
	f.now = f.now.Add(d)
	f.d.trackOthers(context.Background(), unixInfo, stats, f.now)
	return f.d.othersList
}

// A container counts what it holds, not what docker stats shows, which
// keeps the file pages it read; one first seen by docker stats alone starts
// again at its first reading of what it holds.
func TestAContainerCountsWhatItHolds(t *testing.T) {
	f := newHeldFeed(t, Options{}, map[string]int64{"db": 4 << 30})
	db := dockerStat{id: "db", name: "db", mem: 4 << 30}
	if l := f.read(0, db); l[0].Counted != 4<<30 || l[0].Used != 4<<30 {
		t.Fatalf("not read yet: %+v, want docker stats' figure", l[0])
	}
	f.held["db"] = 500 << 20
	if l := f.read(dockerStatsEvery, db); l[0].Counted != 500<<20 || l[0].Used != 500<<20 || f.d.othersBooked != 500<<20 {
		t.Fatalf("read: %+v, want the 500 MiB it holds", l[0])
	}
	f.held["db"] = 900 << 20
	f.read(dockerStatsEvery, db)
	f.held["db"] = 300 << 20
	if l := f.read(dockerStatsEvery, db); l[0].Counted != 900<<20 || l[0].Used != 300<<20 {
		t.Fatalf("after 900 MiB: %+v, want counted at the most it held", l[0])
	}
}

// A container whose reading fails keeps the last good one, marked with its
// age, never 0 and never docker stats' larger figure; past the time it is
// kept it counts at its peak and gives nothing back.
func TestAnUnreadContainerKeepsItsLastReading(t *testing.T) {
	f := newHeldFeed(t, Options{}, map[string]int64{"db": 4 << 30})
	db := dockerStat{id: "db", name: "db", mem: 2 << 30}
	f.held["db"] = 3 << 30
	f.read(0, db)
	f.held["db"] = 400 << 20
	for i := 0; i < 160; i++ {
		f.read(dockerStatsEvery, db)
	}
	low := int64(400<<20) + othersMargin
	delete(f.held, "db")
	gone := dockerStat{id: "db", name: "db"} // docker stats shows nothing of it either
	for _, tc := range []struct {
		name string
		step time.Duration
		stat dockerStat
		want proto.OtherContainer
	}{
		{"one failed read", dockerStatsEvery, db, proto.OtherContainer{Counted: 3 << 30, Used: 400 << 20, Lends: 3<<30 - low}},
		{"a minute", time.Minute - dockerStatsEvery, gone, proto.OtherContainer{Counted: 3 << 30, Used: 400 << 20, Lends: 3<<30 - low, AgeS: 60}},
		{"past the bound", othersStaleKeep - time.Minute + time.Second, db, proto.OtherContainer{Counted: 3 << 30, Used: 400 << 20, AgeS: 181}},
		{"past it, docker stats shows less", dockerStatsEvery, dockerStat{id: "db", name: "db", mem: 100 << 20}, proto.OtherContainer{Counted: 3 << 30, Used: 100 << 20, AgeS: 186}},
		{"past it, docker stats shows nothing", dockerStatsEvery, gone, proto.OtherContainer{Counted: 3 << 30, Used: 400 << 20, AgeS: 191}},
	} {
		got := f.read(tc.step, tc.stat)[0]
		got.Name, got.CreatedBy, got.Kept = "", "", false
		if got != tc.want {
			t.Fatalf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// A container nothing could be read of is not listed: no figure is known,
// and 0 would be one.
func TestAContainerNeverReadIsNotReportedAsZero(t *testing.T) {
	f := newHeldFeed(t, Options{}, map[string]int64{"db": 4 << 30})
	if l := f.read(0, dockerStat{id: "db", name: "db"}); len(l) != 0 || f.d.othersBooked != 0 {
		t.Fatalf("never read: %+v", l)
	}
	f.held["db"] = 200 << 20
	if l := f.read(dockerStatsEvery, dockerStat{id: "db", name: "db"}); len(l) != 1 || l[0].Used != 200<<20 {
		t.Fatalf("read: %+v", l)
	}
}

// An engine reached over something else than a unix socket is not asked per
// container: docker stats' figures count, as before.
func TestWithoutAUnixSocketDockerStatsCounts(t *testing.T) {
	f := newHeldFeed(t, Options{}, map[string]int64{"db": 4 << 30})
	f.held["db"] = 100 << 20
	f.d.trackOthers(context.Background(), DockerInfo{Binary: "docker", Endpoint: "tcp://10.0.0.1:2375"}, []dockerStat{{id: "db", name: "db", mem: 2 << 30}}, f.now)
	if len(f.asked) != 0 || f.d.othersList[0].Counted != 2<<30 {
		t.Fatalf("asked %v, counted %+v", f.asked, f.d.othersList)
	}
}

// A round of reads that is cut short goes on where it stopped.
func TestACutRoundOfReadsGoesOnWhereItStopped(t *testing.T) {
	f := newHeldFeed(t, Options{}, nil)
	stats := []dockerStat{{id: "a"}, {id: "b"}, {id: "c"}}
	inspected := map[string]otherCtr{"a": {createdBy: "j"}, "b": {createdBy: "j"}, "c": {createdBy: "j"}}
	ctx, cancel := context.WithCancel(context.Background())
	var asked []string
	f.d.held = func(_ context.Context, _, id string) (int64, bool, error) {
		asked = append(asked, id)
		if len(asked) == 2 {
			cancel()
		}
		return 1, true, nil
	}
	f.d.readHeld(ctx, unixInfo, stats, inspected)
	got := f.d.readHeld(context.Background(), unixInfo, stats, inspected)
	if strings.Join(asked, "") != "abcab" || !got[2].split {
		t.Fatalf("asked %v, read %+v", asked, got)
	}
}

// The window and the number of wakes kept are the node's settings.
func TestTheWindowAndWakesAreSettings(t *testing.T) {
	wakes := 0
	f := newHeldFeed(t, Options{OthersWindow: time.Minute, OthersWakes: &wakes}, map[string]int64{"db": 4 << 30})
	db := dockerStat{id: "db", name: "db", mem: 3 << 30}
	f.held["db"] = 3 << 30
	f.read(0, db)
	f.held["db"] = 400 << 20
	for i := 0; i < 20; i++ {
		f.read(dockerStatsEvery, db)
	}
	if want := int64(3<<30) - (400<<20 + othersMargin); f.d.othersLent != want {
		t.Fatalf("after 100 s with a 1 minute window and no wake kept: %d given back, want %d", f.d.othersLent, want)
	}
}

// dockerAPIHeld reads usage less the page cache on the file LRUs from the
// Engine API; an answer without usage or without those figures is none.
func TestHeldOverTheDockerAPI(t *testing.T) {
	dir, err := os.MkdirTemp("", "k")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	answers := map[string]string{
		"/containers/db/stats":    `{"memory_stats":{"usage":2547986432,"stats":{"active_file":60604416,"inactive_file":1979596800,"shmem":327086080}}}`,
		"/containers/v1/stats":    `{"memory_stats":{"usage":1000,"stats":{"total_active_file":100,"total_inactive_file":200}}}`,
		"/containers/plain/stats": `{"memory_stats":{"usage":1000,"stats":{}}}`,
		"/containers/gone/stats":  `{"memory_stats":{}}`,
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.Path]
		if !ok || r.URL.Query().Get("one-shot") != "true" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(a))
	})}
	go srv.Serve(l)
	defer srv.Close()
	for _, tc := range []struct {
		id    string
		held  int64
		split bool
		fails bool
	}{
		{"db", 507785216, true, false},
		{"v1", 700, true, false},
		{"plain", 0, false, false},
		{"gone", 0, false, false},
		{"unknown", 0, false, true},
	} {
		held, split, err := dockerAPIHeld(context.Background(), "unix://"+sock, tc.id)
		if held != tc.held || split != tc.split || (err != nil) != tc.fails {
			t.Fatalf("%s: %d %v %v", tc.id, held, split, err)
		}
	}
}
