package metrics

import (
	"fmt"
	"testing"
)

// A Mac's VM on 2026-12-01 with six test database servers a job had left
// running and 21 small containers a test had left: each server's memory
// limit, the figure the node counted it at (the most docker stats had shown
// since it started), what docker stats showed at that read, and what it held
// (usage less all file pages, read 25 minutes later; the sixth had been
// stopped by then, so docker stats' figure stands for it).
var macServers = []struct {
	name                     string
	limit, was, stats, holds int64
}{
	{"db-dev-pg16", 4 << 30, 4277787426, 302828748, 291573760},
	{"db-dev", 4 << 30, 4258460073, 465777459, 507785216},
	{"db-gate1", 3 << 30, 2325724790, 418067251, 414965760},
	{"db-gate2-pg16", 3 << 30, 1265941610, 197971148, 188805120},
	{"db-gate2", 3 << 30, 527433728, 365219020, 365219020},
	{"db-left", 512 << 20, 50981765, 45613056, 43061248},
}

const (
	macSmall     = 21
	macSmallEach = 260136960 / macSmall // what the 21 held together
)

// macRead runs the node's count over the case: every server held peak(i)
// once, then for longer than the window what it holds.
func macRead(t *testing.T, wakes int, peak func(i int) int64) (peaks, held, given int64) {
	t.Helper()
	limits := map[string]int64{}
	for _, s := range macServers {
		limits[s.name] = s.limit
	}
	for i := range macSmall {
		limits[fmt.Sprintf("small%02d", i)] = 0
	}
	f := newHeldFeed(t, Options{OthersWakes: &wakes}, limits)
	var stats []dockerStat
	for _, s := range macServers {
		stats = append(stats, dockerStat{id: s.name, name: s.name, mem: s.stats})
	}
	for i := range macSmall {
		id := fmt.Sprintf("small%02d", i)
		stats = append(stats, dockerStat{id: id, name: id, mem: macSmallEach})
		f.held[id] = macSmallEach
	}
	for i, s := range macServers {
		f.held[s.name] = peak(i)
	}
	f.read(0, stats...)
	for _, s := range macServers {
		f.held[s.name] = s.holds
	}
	for end := f.now.Add(DefaultOthersWindow + 2*othersBucket); f.now.Before(end); {
		f.read(dockerStatsEvery, stats...)
	}
	return f.d.othersBooked, f.d.othersUsed, f.d.othersLent
}

// What the node counts for that case: the peaks less what is given back.
// The older rule counted 12977925246 bytes (12.09 GiB), 2320163143 of them
// given back at rest (9.93 GiB counted), and nothing given back on a stale
// read. What the servers had held at most, page cache left out, was never
// measured: the two ends are that it was what they hold now, and that it was
// all of the older figure (none of it cache). An upgraded node carries the
// older peaks over (persist.go), so it counts the "before" rows until its
// containers start anew. The scheduler's room beside
// these figures: TestTheRoomBesideContainersCountedByWhatTheyHold.
func TestTheMacCase(t *testing.T) {
	now := func(i int) int64 { return macServers[i].holds }
	all := func(i int) int64 { return macServers[i].was }
	const held = 2071547078
	for _, tc := range []struct {
		name         string
		wakes        int
		peak         func(int) int64
		peaks, given int64
	}{
		{"peaks as they hold now", 2, now, held, 0},                             // 1.93 GiB counted
		{"peaks as counted before, two wakes", 2, all, 12966466346, 2451024608}, // 9.79 GiB
		{"peaks as counted before, one wake", 1, all, 12966466346, 5933264009},  // 6.55 GiB
		{"peaks as counted before, none kept", 0, all, 12966466346, 9651042219}, // 3.09 GiB
	} {
		peaks, used, given := macRead(t, tc.wakes, tc.peak)
		if peaks != tc.peaks || used != held || given != tc.given {
			t.Errorf("%s: peaks %d, held %d, given back %d; want %d, %d, %d", tc.name, peaks, used, given, tc.peaks, int64(held), tc.given)
		}
	}
}
