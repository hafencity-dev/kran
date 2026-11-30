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
	booked, _, list := sumOthers(f.known, inspected, []dockerStat{{id: "db", name: "db", mem: mem}}, f.now, f.active, f.running)
	if len(list) == 0 {
		return proto.OtherContainer{}
	}
	// One container alone gives nothing back: its wake is kept.
	if booked != list[0].Counted || lentOf(list) != 0 {
		f.t.Fatalf("sums %d / %d do not match the one container %+v", booked, lentOf(list), list[0])
	}
	return list[0]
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

// SPEC §6.3, "a container at rest is booked by its use": a test database
// server whose creator has ended peaked at 3 GiB and idles at 400 MiB.
// Until it has been quiet for 10 minutes with its peak out of those 10
// minutes it counts at its peak; then it rests, booked at its level and
// the margin (400 MiB + 256 MiB), and says what of its peak it gives back
// (Lends). Counted stays its peak, for an older origin.
func TestAnEndedCreatorsSettledContainerIsBookedAtItsUse(t *testing.T) {
	f := newRestFeed(t)
	if o := f.read(3 << 30); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("at its peak: %+v", o)
	}
	// Ten minutes of quiet, but its 3 GiB bucket is still among them.
	if o := f.readFor(othersSettle, 400<<20); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("10 minutes after its peak: %+v, want it at its peak still", o)
	}
	// Once the peak is out of the last 10 minutes it rests.
	o := f.readFor(othersRestBucket+dockerStatsEvery, 400<<20)
	if want := int64(3<<30 - (400<<20 + othersRestMargin)); o.Counted != 3<<30 || o.Lends != want || o.Used != 400<<20 {
		t.Fatalf("settled: %+v, want counted at its 3 GiB peak giving back %d MiB (booked at 656 MiB)", o, want>>20)
	}
	// It falls further: the level follows the most of the last 10 minutes
	// down.
	if o := f.readFor(othersSettle+othersRestBucket+dockerStatsEvery, 100<<20); o.Lends != 3<<30-(100<<20+othersRestMargin) {
		t.Fatalf("down to 100 MiB: %+v", o)
	}
	// A large server rests with a quarter of its level as the margin.
	g := newRestFeed(t)
	g.read(4 << 30)
	if o := g.readFor(othersSettle+othersRestBucket+2*dockerStatsEvery, 2<<30); o.Counted != 4<<30 || o.Lends != 4<<30-(2<<30+512<<20) {
		t.Fatalf("2 GiB level: %+v, want it booked at 2.5 GiB", o)
	}
	// One whose level and margin reach its peak gives nothing back.
	h := newRestFeed(t)
	h.read(600 << 20)
	if o := h.readFor(2*othersSettle, 400<<20); o.Lends != 0 {
		t.Fatalf("level 400 MiB, peak 600 MiB: %+v, want nothing given back", o)
	}
}

// Growth brings the peak back at the read that shows it, and the 10
// minutes start again; a reading within the margin keeps the rest and does
// not raise the booking, so it cannot creep up to the peak.
func TestGrowthBringsThePeakBack(t *testing.T) {
	f := newRestFeed(t)
	f.read(3 << 30)
	booked := int64(400<<20 + othersRestMargin)
	if o := f.readFor(othersSettle+othersRestBucket+dockerStatsEvery, 400<<20); o.Lends != 3<<30-booked {
		t.Fatalf("not at rest: %+v", o)
	}
	// Within the margin, again and again: it rests, booked as before.
	for i := 0; i < 20; i++ {
		if o := f.read(booked); o.Lends != 3<<30-booked {
			t.Fatalf("read %d at its booking: %+v, want the rest kept at 656 MiB", i, o)
		}
	}
	// Above its booking: at its peak again at once.
	if o := f.read(booked + 1); o.Counted != 3<<30 || o.Lends != 0 {
		t.Fatalf("grew: %+v, want its 3 GiB peak", o)
	}
	// Back down at once: no rest for another 10 minutes.
	if o := f.readFor(othersSettle-dockerStatsEvery, 400<<20); o.Lends != 0 {
		t.Fatalf("9 min 55 s after it grew: %+v, want its peak", o)
	}
	if o := f.readFor(othersRestBucket+2*dockerStatsEvery, 400<<20); o.Lends != 3<<30-booked {
		t.Fatalf("10 quiet minutes after it grew: %+v", o)
	}
	// Growing past its old peak: a new peak, counted at once.
	if o := f.read(3584 << 20); o.Counted != 3584<<20 || o.Lends != 0 {
		t.Fatalf("a new peak: %+v", o)
	}
}

// While the job that created it runs, a container is its creator's (not
// counted among the others) and never rests, however idle; from the
// creator's end it counts at its peak, and rests only 10 quiet minutes
// later. A creator that runs without reading it (an older supervisor, a
// lapsed reading: RunningJobs, not ActiveJobs) keeps it at its peak too,
// and a creator seen running again between reads ends a rest.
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
	if o := f.readFor(othersSettle-2*dockerStatsEvery, 400<<20); o.Lends != 0 {
		t.Fatalf("under 10 minutes after its creator ended: %+v, want its peak", o)
	}
	if o := f.readFor(2*dockerStatsEvery, 400<<20); o.Lends == 0 {
		t.Fatalf("10 minutes after its creator ended: %+v, want it at rest", o)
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

// A rest is judged by readings: a gap of more than a minute between two
// (failed or skipped stats reads) starts the 10 minutes again.
func TestARestNeedsReadingsWithoutGaps(t *testing.T) {
	f := newRestFeed(t)
	f.read(3 << 30)
	f.readFor(5*time.Minute, 400<<20)
	f.now = f.now.Add(othersSettleGap + time.Second)
	f.readAt(400 << 20)
	if o := f.readFor(othersSettle-dockerStatsEvery, 400<<20); o.Lends != 0 {
		t.Fatalf("15 min after its peak with a gap at 5: %+v, want its peak", o)
	}
	if o := f.readFor(2*dockerStatsEvery, 400<<20); o.Lends == 0 {
		t.Fatalf("10 quiet minutes after the gap: %+v, want it at rest", o)
	}
}

// Together, the containers at rest give back what each lends less the two
// largest: servers wake together (the jobs placed on their room are the
// ones whose tests wake them), and that room stays counted.
func TestTheLargestWakesAreKept(t *testing.T) {
	list := []proto.OtherContainer{{Name: "a", Lends: 2 << 30}, {Name: "b", Lends: 1 << 30}, {Name: "c"}, {Name: "d", Lends: 512 << 20}, {Name: "e", Lends: 1 << 30}}
	if got := lentOf(list); got != 1<<30+512<<20 {
		t.Fatalf("given back %d MiB, want 1536 (a's 2 GiB and one 1 GiB kept)", got>>20)
	}
	if got := lentOf(list[:2]); got != 0 {
		t.Fatalf("two alone give back %d MiB, want 0", got>>20)
	}
}

// The node reports what containers at rest give back only with a fresh
// stats read; without one their peaks count in full, as before, and
// nothing is given back (others_lent and each one's lends).
func TestTheRestIsReportedOnlyWithAFreshRead(t *testing.T) {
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
	for end := now.Add(othersSettle + othersRestBucket + 2*dockerStatsEvery); now.Before(end); {
		now = now.Add(dockerStatsEvery)
		d.refresh(context.Background())
	}
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: now})
	booked := int64(400<<20 + othersRestMargin)
	if rm.OthersBooked != 6<<30 || rm.OthersLent != 1<<30-booked || len(rm.Others) != 3 || rm.Others[0].Lends != 3<<30-booked || rm.Others[2].Lends != 1<<30-booked {
		t.Fatalf("fresh: booked %d MiB, given back %d MiB, %+v; want 6144 and db3's %d (the two largest wakes kept)", rm.OthersBooked>>20, rm.OthersLent>>20, rm.Others, (1<<30-booked)>>20)
	}
	rm, _ = d.runtimeMetrics(proto.NodeMetrics{Time: now.Add(dockerStatsFresh + time.Second)})
	if rm.OthersBooked != 6<<30 || rm.OthersLent != 0 || rm.Others[0].Lends != 0 || rm.Others[2].Lends != 0 {
		t.Fatalf("stale: %+v, want their peaks and nothing given back", rm)
	}
}
