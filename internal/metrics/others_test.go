package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// restFeed reads one container "db" (created by job 0hjobgone, 4 GiB
// limit) every dockerStatsEvery, as the probe does, and returns how it is
// counted at each read.
type restFeed struct {
	t               *testing.T
	known           map[string]*otherCtr
	now             time.Time
	active, running map[string]bool
}

func newRestFeed(t *testing.T) *restFeed {
	return &restFeed{t: t, known: map[string]*otherCtr{}, now: time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)}
}

func (f *restFeed) read(mem int64) proto.OtherContainer {
	f.t.Helper()
	f.now = f.now.Add(dockerStatsEvery)
	return f.readAt(mem)
}

func (f *restFeed) readAt(mem int64) proto.OtherContainer {
	f.t.Helper()
	inspected := map[string]otherCtr{"db": {started: "2026-11-29T20:00:00Z", limit: 4 << 30, createdBy: "0hjobgone"}}
	booked, _, list := sumOthers(f.known, inspected, []dockerStat{{id: "db", name: "db", mem: mem}}, f.now, f.active, f.running, DefaultOthersWindow)
	if len(list) == 0 {
		return proto.OtherContainer{}
	}
	// One container alone gives nothing back: its wake is kept (lentOf marks
	// it Kept).
	if booked != list[0].Counted || lentOf(list, DefaultOthersWakes) != 0 {
		f.t.Fatalf("sums %d / %d do not match the one container %+v", booked, lentOf(list, DefaultOthersWakes), list[0])
	}
	o := list[0]
	o.Kept = false
	return o
}

// readFor reads mem for d and returns the last count.
func (f *restFeed) readFor(d time.Duration, mem int64) proto.OtherContainer {
	f.t.Helper()
	var o proto.OtherContainer
	for end := f.now.Add(d); f.now.Before(end); {
		o = f.read(mem)
	}
	return o
}

// SPEC §6.3, "a container at rest is booked by its use": a test database server whose
// creator has ended peaked at 3 GiB and holds 400 MiB since. While its peak
// is among its last 10 minutes it counts at it; then it is booked at what it
// held in them and the margin (400 MiB + 256 MiB), and says what of its
// peak it gives back (Lends). Counted stays its peak, for an older origin.
func TestAnEndedCreatorsContainerIsCountedByItsRecentUse(t *testing.T) {
	f := newRestFeed(t)
	if o := f.read(3 << 30); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("at its peak: %+v", o)
	}
	if o := f.readFor(DefaultOthersWindow, 400<<20); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("10 minutes after its peak: %+v, want it at its peak still", o)
	}
	o := f.readFor(othersBucket+dockerStatsEvery, 400<<20)
	if want := int64(3<<30 - (400<<20 + othersMargin)); o.Counted != 3<<30 || o.Lends != want || o.Used != 400<<20 {
		t.Fatalf("settled: %+v, want counted at its 3 GiB peak giving back %d MiB (booked at 656 MiB)", o, want>>20)
	}
	// It falls further: the booking follows the most of the last 10 minutes.
	if o := f.readFor(DefaultOthersWindow+othersBucket+dockerStatsEvery, 100<<20); o.Lends != 3<<30-(100<<20+othersMargin) {
		t.Fatalf("down to 100 MiB: %+v", o)
	}
	// A large server has a quarter of its recent most as the margin.
	g := newRestFeed(t)
	g.read(4 << 30)
	if o := g.readFor(DefaultOthersWindow+othersBucket+2*dockerStatsEvery, 2<<30); o.Counted != 4<<30 || o.Lends != 4<<30-(2<<30+512<<20) {
		t.Fatalf("2 GiB recently: %+v, want it booked at 2.5 GiB", o)
	}
	// One whose recent most and margin reach its peak gives nothing back.
	h := newRestFeed(t)
	h.read(600 << 20)
	if o := h.readFor(2*DefaultOthersWindow, 400<<20); o.Lends != 0 {
		t.Fatalf("400 MiB recently, peak 600 MiB: %+v, want nothing given back", o)
	}
}

// A wake ends the rest at the reading that shows it: from it on the server
// counts at its peak again and gives nothing back, for a window; then it is
// booked at the most it held in that window, the wake, and once the wake has
// left it, at the rest again.
func TestAWakeIsCountedAtOnceAndForgottenAfterTheWindow(t *testing.T) {
	f := newRestFeed(t)
	f.read(3 << 30)
	low := recentBooking(400 << 20)
	if o := f.readFor(DefaultOthersWindow+othersBucket+dockerStatsEvery, 400<<20); o.Lends != 3<<30-low {
		t.Fatalf("not settled: %+v", o)
	}
	if o := f.read(1 << 30); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("woke to 1 GiB: %+v, want it counted at its 3 GiB peak at once", o)
	}
	if o := f.readFor(DefaultOthersWindow-dockerStatsEvery, 400<<20); o.Lends != 0 {
		t.Fatalf("9 min 55 s after the wake: %+v, want its peak still", o)
	}
	if o := f.read(400 << 20); o.Lends != 3<<30-recentBooking(1<<30) {
		t.Fatalf("10 minutes after the wake: %+v, want it booked at the wake and its margin", o)
	}
	if o := f.readFor(othersBucket+dockerStatsEvery, 400<<20); o.Lends != 3<<30-low {
		t.Fatalf("the wake out of the window: %+v", o)
	}
	// Growing past its old peak: a new peak, counted at once.
	if o := f.read(3584 << 20); o.Counted != 3584<<20 || o.Lends != 0 {
		t.Fatalf("a new peak: %+v", o)
	}
}

// The level a server rests at only falls: a reading within its booking
// leaves the booking where it was, so a server that climbs in steps smaller
// than the margin ends its rest at the first reading above that booking, and
// the booking never creeps up after it.
func TestASlowClimbEndsTheRestAtTheFirstReadingAboveTheBooking(t *testing.T) {
	f := newRestFeed(t)
	f.read(3 << 30)
	rest := int64(3<<30) - recentBooking(400<<20)
	f.readFor(DefaultOthersWindow+othersBucket+dockerStatsEvery, 400<<20)
	if o := f.read(600 << 20); o.Lends != rest {
		t.Fatalf("600 MiB, within the 656 MiB booked: %+v, want the booking unchanged", o)
	}
	if o := f.read(800 << 20); o.Lends != 0 {
		t.Fatalf("800 MiB, above the 656 MiB booked: %+v, want it counted at its peak", o)
	}
}

// While the job that created it runs, a container is its creator's (not
// counted among the others) and never rests, however idle; from the
// creator's end it counts at its peak, and by its recent use only 10 minutes
// later. A creator that runs without reading it (an older supervisor, a
// lapsed reading: RunningJobs, not ActiveJobs) keeps it at its peak too,
// and a creator seen running again between reads starts the window again.
func TestARunningCreatorKeepsThePeakRule(t *testing.T) {
	f := newRestFeed(t)
	f.active = map[string]bool{"0hjobgone": true}
	f.read(3 << 30)
	if o := f.readFor(30*time.Minute, 400<<20); o != (proto.OtherContainer{}) {
		t.Fatalf("creator running: %+v, want it in its creator's reading", o)
	}
	f.active = nil
	if o := f.read(400 << 20); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("creator just ended: %+v, want its peak", o)
	}
	if o := f.readFor(DefaultOthersWindow-2*dockerStatsEvery, 400<<20); o.Lends != 0 {
		t.Fatalf("under 10 minutes after its creator ended: %+v, want its peak", o)
	}
	if o := f.readFor(2*dockerStatsEvery, 400<<20); o.Lends == 0 {
		t.Fatalf("10 minutes after its creator ended: %+v, want it counted by its recent use", o)
	}
	// The creator runs again (a restarted attempt) between two reads.
	countOthers(f.known, f.now, map[string]bool{"0hjobgone": true}, nil)
	if o := f.read(400 << 20); o.Lends != 0 {
		t.Fatalf("after its creator ran again: %+v, want its peak", o)
	}
	// Running, not reading it: counted among the others at its peak, for
	// as long as it runs.
	g := newRestFeed(t)
	g.running = map[string]bool{"0hjobgone": true}
	g.read(3 << 30)
	if o := g.readFor(30*time.Minute, 400<<20); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("creator running unread: %+v, want its peak", o)
	}
}

// Recent use is judged by readings: a gap longer than the figures are kept
// starts the window again; a shorter one (a stressed machine's failed read)
// does not.
func TestRecentUseNeedsReadingsWithoutLongGaps(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gap   time.Duration
		lends bool
	}{
		{"a gap of the kept time", othersStaleKeep, true},
		{"a longer one", othersStaleKeep + time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestFeed(t)
			f.read(3 << 30)
			f.readFor(DefaultOthersWindow+othersBucket+dockerStatsEvery, 400<<20)
			f.now = f.now.Add(tc.gap)
			if o := f.readAt(400 << 20); (o.Lends > 0) != tc.lends {
				t.Fatalf("after the gap: %+v", o)
			}
			if o := f.readFor(DefaultOthersWindow, 400<<20); o.Lends == 0 {
				t.Fatalf("a window after the gap: %+v, want it counted by its recent use", o)
			}
		})
	}
}

// Together, the containers give back what each lends less the largest
// wakes (two by default): servers wake together (the jobs placed on their
// room are the ones whose tests wake them), and that room stays counted.
func TestTheLargestWakesAreKept(t *testing.T) {
	list := []proto.OtherContainer{{Name: "a", Lends: 2 << 30}, {Name: "b", Lends: 1 << 30}, {Name: "c"}, {Name: "d", Lends: 512 << 20}, {Name: "e", Lends: 1 << 30}}
	for _, tc := range []struct {
		wakes int
		given int64
		kept  string
	}{
		{0, 4<<30 + 512<<20, ""},
		{1, 2<<30 + 512<<20, "a"},
		{DefaultOthersWakes, 1<<30 + 512<<20, "ab"},
		{9, 0, "abde"},
	} {
		got := lentOf(list, tc.wakes)
		kept := ""
		for _, o := range list {
			if o.Kept {
				kept += o.Name
			}
		}
		if got != tc.given || kept != tc.kept {
			t.Fatalf("%d wakes: given back %d MiB keeping %q, want %d MiB keeping %q", tc.wakes, got>>20, kept, tc.given>>20, tc.kept)
		}
	}
	if got := lentOf(list[:2], DefaultOthersWakes); got != 0 {
		t.Fatalf("two alone give back %d MiB, want 0", got>>20)
	}
}

// Without a fresh stats read the node keeps what the containers hold, marked
// with its age, and takes it off the runtime's available memory, so the
// scheduler does not take it off twice; it gives nothing back from the first
// stale moment on. Past the time the figures are kept it reports none, and
// the peaks count whole.
func TestStaleFiguresAreKeptForABoundedTime(t *testing.T) {
	ids := []string{"aaaa1111", "bbbb2222", "cccc3333"}
	fr := &fakeRunner{out: map[string]string{"info --format": "8 8305770496\n"}}
	for _, id := range ids {
		fr.out["inspect --format"] += id + "\t\t2026-11-29T20:00:00Z\t4294967296\t0hjobgone\n"
	}
	set := func(uses ...string) {
		fr.mu.Lock()
		fr.out["stats --no-stream"] = ""
		for i, id := range ids {
			fr.out["stats --no-stream"] += "db" + string(rune('1'+i)) + "\t0.01%\t" + uses[i] + " / 4GiB\t" + id + "\n"
		}
		fr.mu.Unlock()
	}
	p := newProberWith(Options{}, fr.run)
	now := time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return now }
	d := p.docker
	d.vm = true
	d.lookup = func() string { return "/usr/local/bin/docker" }
	set("3GiB", "2GiB", "1GiB")
	d.refresh(context.Background())
	set("400MiB", "400MiB", "400MiB")
	for end := now.Add(DefaultOthersWindow + othersBucket + 2*dockerStatsEvery); now.Before(end); {
		now = now.Add(dockerStatsEvery)
		d.refresh(context.Background())
	}
	booked := int64(400<<20 + othersMargin)
	given, held, total := int64(1<<30)-booked, int64(1200<<20), int64(8305770496)
	for _, tc := range []struct {
		name             string
		after            time.Duration
		lent, used, free int64
		age              int64
	}{
		{"fresh", 0, given, held, total - held, 0},
		{"still fresh", dockerStatsFresh, given, held, total - held, 0},
		{"stressed cadence (30s) stays at full lending", 30 * time.Second, given, held, total - held, 30},
		{"at dockerStatsMaxAge (45s) stays at full lending", dockerStatsMaxAge, given, held, total - held, 45},
		{"a minute decays smoothly from 45s to 90s", time.Minute, int64(float64(given) * float64(dockerStatsFadeOut-time.Minute) / float64(dockerStatsFadeOut-dockerStatsMaxAge)), held, total - held, 60},
		{"faded out", dockerStatsFadeOut, 0, held, total - held, 90},
		{"at the bound", othersStaleKeep, 0, held, total - held, 180},
		{"past it", othersStaleKeep + time.Second, 0, 0, total, 181},
	} {
		rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: now.Add(tc.after)})
		if rm.OthersBooked != 6<<30 || rm.OthersLent != tc.lent || rm.OthersUsed != tc.used || rm.MemAvailable != tc.free || rm.OthersAgeS != tc.age || len(rm.Others) != 3 {
			t.Fatalf("%s: booked %d MiB, lent %d, used %d MiB, available %d, age %d s; want 6144, %d, %d MiB, %d, %d s",
				tc.name, rm.OthersBooked>>20, rm.OthersLent, rm.OthersUsed>>20, rm.MemAvailable, rm.OthersAgeS, tc.lent, tc.used>>20, tc.free, tc.age)
		}
		var lends int64
		kept := 0
		for _, o := range rm.Others {
			lends += o.Lends
			if o.Kept {
				kept++
			}
		}
		if got := rm.Others[0].Used; (got == 0) != (tc.used == 0) || (lends > 0) != (tc.lent > 0) || (kept > 0) != (tc.lent > 0) {
			t.Fatalf("%s: db1 used %d, they lend %d with %d kept", tc.name, got, lends, kept)
		}
	}
}
