package execenv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A pass says what a full pass may delete of the caches (the entries of
// kinds kran knows), measured by its scan before a live pass drops the
// rest: the caches that stay whatever a pass does are Used less that.
func TestTrimReportsWhatAFullPassMayDelete(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	base := t.TempDir()
	cache := base + "/cache"
	cacheFixture(t, cache, cacheLockFile, 0, now)
	cacheFixture(t, cache, "go-build/aa/f", 1<<20, now.Add(-9*24*time.Hour))
	cacheFixture(t, cache, "npm/_cacache/index", 2<<20, now.Add(-5*24*time.Hour))
	cacheFixture(t, cache, "home/.gitconfig", 4<<20, now.Add(-30*24*time.Hour)) // never a cache
	for _, live := range []bool{false, true} {
		o := cacheTrimOpts{Cache: cache, Budget: 100 * gib, Floor: 10 * gib, Recent: time.Hour, Live: live,
			Now:       func() time.Time { return now },
			DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
		rep, err := trimCaches(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		// A live pass deletes Go's build cache only; the figure is still what
		// a full pass could take (the npm cache counts).
		if !rep.Scanned || rep.Deletable < 3<<20 || rep.Deletable > 3<<20+64<<10 {
			t.Errorf("live=%v: deletable %d scanned %v", live, rep.Deletable, rep.Scanned)
		}
		if rest := rep.After - rep.Deletable; rest < 4<<20 {
			t.Errorf("live=%v: %d bytes stay whatever a pass does, want the home's 4 MiB", live, rest)
		}
	}
}

// A pass over budget reports what is left to delete after it.
func TestTrimReportDeletableFallsWithWhatItRemoved(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	cache := t.TempDir() + "/cache"
	cacheFixture(t, cache, cacheLockFile, 0, now)
	for i, name := range []string{"a", "b", "c"} {
		cacheFixture(t, cache, "go-build/"+name+"/f", 4<<20, now.Add(-time.Duration(10+i)*24*time.Hour))
	}
	o := cacheTrimOpts{Cache: cache, Budget: 8 << 20, Floor: 1, Reserve: 1, Recent: time.Hour,
		Now:       func() time.Time { return now },
		DiskSpace: func(string) (int64, int64, error) { return 50 * gib, 100 * gib, nil }}
	rep, err := trimCaches(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Removed == 0 || rep.Deletable > rep.After {
		t.Fatalf("removed %d, after %d, deletable %d", rep.Removed, rep.After, rep.Deletable)
	}
	if rep.Deletable >= 12<<20 {
		t.Fatalf("deletable %d was not lowered by the %d bytes removed", rep.Deletable, rep.Reclaimed)
	}
}

// A daemon that has not started a full pass since it came up counts its
// start as the time the trim is overdue from. Before, its last full pass
// stayed zero on a node that always runs a container job, and the pause
// for a starved trim could never come (2026-12-02, macbook-main: the caches
// at 24.7 GB against a budget of 15 GiB and the Docker disk at its floor).
func TestStarvedTrimCountsFromTheDaemonsStart(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	set := func(born, last time.Time) bool {
		m.ct.mu.Lock()
		defer m.ct.mu.Unlock()
		m.ct.born, m.ct.last = born, last
		m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = 15*gib, 100*gib, now
		return m.trimStarvedLocked(now)
	}
	long := now.Add(-(cacheTrimEvery + cacheStarveAfter + time.Minute))
	if !set(long, time.Time{}) {
		t.Error("a daemon up for over an hour and a quarter that never started a full pass is not starved")
	}
	if set(now.Add(-10*time.Minute), time.Time{}) {
		t.Error("starved right after the daemon started")
	}
	if set(long, now.Add(-time.Minute)) {
		t.Error("a full pass a minute ago counts for nothing")
	}
	if set(time.Time{}, time.Time{}) {
		t.Error("starved with no time to count from")
	}
}

// The caches over their budget by a quarter or more, with room for a full
// pass to bring them under it, and none started for six hours: the same
// pause that waits for a starved trim makes room for one.
func TestOverBudgetCachesPauseNewContainerJobsForAFullPass(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	old := now.Add(-(cacheOverBudgetAfter + time.Minute))
	budget := 15 * gib
	set := func(after, deletable int64, scanned bool, last time.Time, reportAge time.Duration) {
		m.ct.mu.Lock()
		m.ct.born, m.ct.last = old, last
		m.ct.pause, m.ct.pauseUsed, m.ct.pauseBudget = time.Time{}, 0, 0
		m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = 40*gib, 100*gib, now // above reserve (not disk pause), below 2× reserve
		m.ct.report, m.ct.reportAt = &cacheReport{Used: after, After: after, Budget: budget, Total: 100 * gib, Free: 40 * gib, Deletable: deletable, Scanned: scanned}, now.Add(-reportAge)
		m.ct.mu.Unlock()
	}
	paused := func() bool {
		m.ct.mu.Lock()
		defer m.ct.mu.Unlock()
		m.pauseStepLocked(now, true) // container jobs run
		return !m.ct.pause.IsZero()
	}
	for _, tc := range []struct {
		name      string
		after     int64
		deletable int64
		scanned   bool
		last      time.Time
		age       time.Duration
		want      bool
	}{
		{"24.7 GB of a 15 GiB budget, all of it deletable", 24_720_000_000, 20 * gib, true, old, time.Minute, true},
		{"over by under a quarter", 18 * gib, 18 * gib, true, old, time.Minute, false},
		{"over, but the home alone holds more than the target", 24 * gib, 8 * gib, true, old, time.Minute, false},
		{"a full pass started within six hours", 24 * gib, 20 * gib, true, now.Add(-time.Hour), time.Minute, false},
		{"a report two trim periods old", 24 * gib, 20 * gib, true, old, 3 * time.Hour, false},
		{"over, deletable not measured (a resumed plan)", 24 * gib, 0, false, old, time.Minute, true},
	} {
		set(tc.after, tc.deletable, tc.scanned, tc.last, tc.age)
		if got := paused(); got != tc.want {
			t.Errorf("%s: paused %v, want %v", tc.name, got, tc.want)
		}
	}

	// Abundant disk headroom (>= 2× reserve) skips the disruptive budget pause.
	set(24_720_000_000, 20*gib, true, old, time.Minute)
	m.ct.mu.Lock()
	m.ct.diskFree = 80 * gib
	m.ct.mu.Unlock()
	if paused() {
		t.Errorf("abundant disk free (80 GiB >= 2× 25 GiB reserve) must not pause container jobs for budget alone")
	}

	// Its reason and data say it is for the budget, with the prefix callers grep.
	set(24_720_000_000, 20*gib, true, old, time.Minute)
	if !paused() {
		t.Fatal("no pause")
	}
	r, h := m.cachePause()
	if !strings.HasPrefix(r, cachePausePrefix+" (they hold 23 GiB, over their budget of 15 GiB)") || h == nil || h.Used != 24_720_000_000 || h.Budget != budget {
		t.Fatalf("reason %q hold %+v", r, h)
	}
	if !strings.Contains(te.log.buf.String(), "they hold 23 GiB against a budget of 15 GiB") {
		t.Errorf("log lacks the pause:\n%s", te.log.buf.String())
	}
	// A pause for the disk says the disk's words.
	m.ct.mu.Lock()
	m.ct.pause, m.ct.pauseUsed, m.ct.pauseBudget = now, 0, 0
	m.ct.diskFree = 15 * gib
	m.ct.mu.Unlock()
	if r, h := m.cachePause(); !strings.Contains(r, "(15 GiB free, it keeps 25 GiB)") || h.Budget != 0 {
		t.Fatalf("disk reason %q hold %+v", r, h)
	}
}

// A resumed pass does not scan: what a full pass may delete is what the
// last scan found less what the resumed pass removed.
func TestResumedPassKeepsWhatWasDeletable(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	m.trimEndedLocked(cacheReport{Total: 100 * gib, Used: 20 * gib, After: 20 * gib, Budget: 15 * gib, Deletable: 18 * gib, Scanned: true}, nil)
	m.trimEndedLocked(cacheReport{Total: 100 * gib, Used: 20 * gib, After: 14 * gib, Budget: 15 * gib, Reclaimed: 6 * gib}, nil)
	if r := m.ct.report; !r.Scanned || r.Deletable != 12*gib {
		t.Fatalf("report %+v", r)
	}
}

// The status carries what doctor weighs the caches by.
func TestCacheStatusCarriesTheFloorAndMargin(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor = 10 * gib })
	m := te.m
	m.ct.mu.Lock()
	m.ct.report, m.ct.reportAt = &cacheReport{Total: 100 * gib, Free: 40 * gib, After: 20 * gib, Budget: 15 * gib, Deletable: 9 * gib, Scanned: true}, m.now()
	m.ct.mu.Unlock()
	cs := m.cacheStatus()
	if cs.Floor != 10*gib || cs.Margin != 5*gib || cs.Deletable != 9*gib || !cs.Scanned {
		t.Fatalf("status %+v", cs)
	}
}

// A pause for the caches never refuses a job of the node's held class
// (SPEC §6.2): the gate's jobs get their slot while the others are told the
// caches are being trimmed, and a full pass still running is stopped by that
// job's start (holdCaches), not waited for.
func TestAHeldClassJobGetsItsSlotDuringACachePause(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	m.ct.mu.Lock()
	m.ct.pause, m.ct.pauseUsed, m.ct.pauseBudget = m.now(), 24*gib, 15*gib
	m.ct.mu.Unlock()
	_, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "trimming its caches") {
		t.Fatalf("a job outside the class: %v", err)
	}
	_, err = m.AcquireSlot(WithHeldClass(context.Background()), testRepo, "wt", proto.RuntimeContainer)
	if errors.Is(err, ErrRuntimeUnavailable) && strings.Contains(err.Error(), "trimming its caches") {
		t.Fatalf("a job of the held class was refused for the pause: %v", err)
	}
}

// No pause starts while a job of the held class runs or waits on the node,
// for the budget or for the disk; the same state without it pauses.
func TestNoCachePauseStartsWhileAHeldClassJobIsHere(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	m.tun.cacheTrimEvery = cacheTrimEvery
	now := m.now()
	old := now.Add(-(cacheOverBudgetAfter + time.Minute))
	for _, tc := range []struct {
		name string
		set  func()
	}{
		{"over the budget", func() {
			m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = 40*gib, 100*gib, now
			m.ct.report, m.ct.reportAt = &cacheReport{After: 24 * gib, Budget: 15 * gib, Deletable: 20 * gib, Scanned: true, Total: 100 * gib}, now
		}},
		{"starved for the disk", func() {
			m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = 15*gib, 100*gib, now
			m.ct.report = nil
		}},
	} {
		for _, held := range []bool{false, true} {
			m.ct.mu.Lock()
			m.ct.born, m.ct.last, m.ct.pause = old, old, time.Time{}
			tc.set()
			m.ct.heldBusy.Store(held)
			m.pauseStepLocked(now, true) // container jobs run
			paused := !m.ct.pause.IsZero()
			m.ct.mu.Unlock()
			if paused == held {
				t.Errorf("%s, a held-class job here=%v: paused=%v", tc.name, held, paused)
			}
		}
	}
}
