package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The daemon's side of the cache trim (ctrcache.go, SPEC §6.2): the
// reaper starts one in a container about once an hour, never while a
// container job of this node runs or starts; a job that starts meanwhile
// stops it first (a trim is safe to interrupt).

// cacheTrimEvery spaces trims; each walks both volumes.
const cacheTrimEvery = time.Hour

// A node that always runs a container job never trims its caches. When a
// trim is overdue by cacheStarveAfter while the Docker disk keeps less free
// than its reserve, and the last trim left entries it may delete, new
// container jobs pause (the runtime reports itself unavailable, so jobs
// queue or go elsewhere) until the running ones end and the trim ran: at
// most cachePauseMax in all, waiting and trimming together (SPEC §6.2).
// Any end of the trim ends the pause.
//
// The same pause holds the caches to their budget (SPEC §6.2): while jobs
// run only the live pass deletes, and it deletes Go's build cache alone, so
// a node that always runs a container job would stay over its budget with
// every other kind of cache. When the last measure shows the caches over
// the budget by a quarter or more, and what a full pass may delete would
// bring them under it, and no full pass was started for cacheOverBudgetAfter,
// the same pause makes room for one.
const (
	cacheStarveAfter = 15 * time.Minute
	cachePauseMax    = 5 * time.Minute
	// cacheOverBudgetAfter spaces the full passes that only the budget asks
	// for (a pause costs new container jobs up to cachePauseMax).
	cacheOverBudgetAfter = 6 * time.Hour
)

// cachePausePrefix starts the container runtime's reason while it pauses.
const cachePausePrefix = CachePausePrefix

// CachePausePrefix starts the reason of a pause for the caches (SPEC §6.2);
// an older node answers a slot request with it inside a generic failure,
// which an origin recognises by it (daemon, slotsBusy).
const CachePausePrefix = "kran is trimming its caches on the Docker disk"

// ErrCachePause marks a refusal of a slot request for a pause for the caches
// (it is also ErrRuntimeUnavailable): the node is busy for a while, not
// broken, and the daemon answers it as busy (SPEC §6.2).
var ErrCachePause = errors.New("new container jobs wait for a pause for the caches")

// cachePauseError is the refusal: the runtime's reason with ErrRuntimeUnavailable's
// words in front, as before, and both errors for errors.Is.
type cachePauseError struct{ reason string }

func (e *cachePauseError) Error() string { return ErrRuntimeUnavailable.Error() + ": " + e.reason }
func (e *cachePauseError) Is(target error) bool {
	return target == ErrRuntimeUnavailable || target == ErrCachePause
}

type cacheTrim struct {
	mu       sync.Mutex
	holds    int                // container jobs being started
	running  context.CancelFunc // non-nil while a trim runs
	live     bool               // the running trim is a live pass (jobs may run beside it)
	lastLive time.Time          // when the last live pass started
	// liveIdle: the last live pass deleted nothing; a tight disk then
	// waits the full period for the next, instead of liveTightEvery.
	liveIdle bool
	trimAt   time.Time // when the running trim started
	pause    time.Time // new container jobs wait for a starved trim since then (zero: none)
	// pauseUsed and pauseBudget: the pause is for the caches' budget, not
	// for the disk (0: for the disk); what the caches held and the budget.
	pauseUsed, pauseBudget int64
	// heldBusy: a job of the node's held class runs or waits here, as read
	// before the last pass (HeldClassBusy); no pause starts while it does.
	heldBusy atomic.Bool
	// born is when this manager started: a node that has not started a full
	// pass since counts from then (starveRefLocked).
	born     time.Time
	done     chan struct{}
	last     time.Time
	report   *cacheReport
	reportAt time.Time

	// The Docker disk as last measured by trim, slot check or VM probe.
	diskFree, diskTotal int64
	diskAt              time.Time
	slotCheck           time.Time // last volume slot check (slotreclaim.go)
	// vmPipePages: fs.pipe-user-pages-soft in the Docker VM, read with the
	// slot check (0 = not read yet).
	vmPipePages int64
}

func (m *manager) trimName() string { return m.ns + "-cache-trim" }

// holdCaches keeps the cache trim away while a container job starts (the
// started job is then active, which keeps it away until it ends); a trim
// already running is stopped first. A job of the held class that arrives
// while a full pass runs therefore waits for that pass's stop, not its end:
// the container is removed (15 s at most) and the stop awaited (20 s at
// most), so 35 s at the very most, usually a second or two, whatever the
// size of the caches (a stopped pass resumes from its plan, SPEC §6.2).
func (m *manager) holdCaches(ctx context.Context) (release func()) {
	m.ct.mu.Lock()
	m.ct.holds++
	cancel, done := m.ct.running, m.ct.done
	if m.ct.live {
		// A live pass deletes only what may go while jobs run: the job
		// starts beside it (SPEC §6.2).
		cancel = nil
	}
	m.ct.mu.Unlock()
	if cancel != nil {
		m.logf("stopping the cache trim: a container job starts")
		cancel()
		if dk, _ := m.docker(); dk != nil {
			rctx, rcancel := context.WithTimeout(context.Background(), 15*time.Second)
			dk.run(rctx, nil, "rm", "--force", m.trimName())
			rcancel()
		}
		select {
		case <-done:
		case <-ctx.Done():
		case <-time.After(20 * time.Second):
		}
	}
	return func() {
		m.ct.mu.Lock()
		m.ct.holds--
		m.ct.mu.Unlock()
	}
}

// containerJobsActive reports container jobs this manager supervises.
func (m *manager) containerJobsActive() bool { return m.containerJobs() > 0 }

// cacheClockMargin is subtracted from the cutoff as well: on a Mac the
// cutoff is read on the macOS clock and the file times come from the
// Docker VM's, which can run behind; the margin keeps that from weakening it.
const cacheClockMargin = 5 * time.Minute

// liveCutoff is the time before which a file must have been last used for
// a live pass to delete it, besides being older than liveRecent: the start
// of the oldest running container job less an hour (zero: no job runs). A
// go command keeps the paths of its hits for its whole run, and the newest
// time a file shows (Go moves a mtime forward only when it is an hour old)
// can be about an hour older than the hit; a job that starts later starts
// after the pass's own two hours.
func (m *manager) liveCutoff() time.Time {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	var oldest time.Time
	for _, js := range m.jobs {
		if js.spec.Docker == nil || js.isDone() {
			continue
		}
		st := js.started
		if st.IsZero() {
			st = m.now()
		}
		if oldest.IsZero() || st.Before(oldest) {
			oldest = st
		}
	}
	if oldest.IsZero() {
		return time.Time{}
	}
	return oldest.Add(-time.Hour - cacheClockMargin)
}

// containerJobs counts the container jobs this manager supervises.
func (m *manager) containerJobs() int {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	n := 0
	for _, js := range m.jobs {
		if js.spec.Docker != nil && !js.isDone() {
			n++
		}
	}
	return n
}

// pauseStepLocked moves the starved-trim pause on (m.ct.mu held) and says
// whether a trim may start now: never while one runs or a container job
// starts; not before it is due, unless a pause waits for it; not while
// container jobs run, which may start a pause. A pause older than
// cachePauseMax ends, whatever it waits for: container jobs start again,
// and the trim waits for its next chance.
func (m *manager) pauseStepLocked(now time.Time, active bool) bool {
	if !m.ct.pause.IsZero() && now.Sub(m.ct.pause) > cachePauseMax {
		waited := "the running container jobs did not end"
		if m.ct.running != nil {
			waited = "the trim did not finish"
		}
		m.ct.pause, m.ct.last = time.Time{}, now
		m.logf("container caches: %s within %s; container jobs start again (one that starts stops a trim still running) and the trim waits for its next chance", waited, cachePauseMax)
	}
	if m.ct.running != nil || m.ct.holds > 0 {
		return false
	}
	if m.ct.pause.IsZero() && now.Sub(m.ct.last) < m.tun.cacheTrimEvery {
		return false
	}
	if active {
		// A job of the held class (the land gate's) is never made to wait
		// for the caches, so no pause starts while one runs or waits here:
		// a cache over its budget costs less than a gate run held back
		// (SPEC §6.2). A pause that is already on refuses no such job
		// either (AcquireSlot, the scheduler).
		if m.ct.pause.IsZero() && !m.ct.heldBusy.Load() {
			if m.trimStarvedLocked(now) {
				m.ct.pause, m.ct.pauseUsed, m.ct.pauseBudget = now, 0, 0
				m.logf("container caches: the Docker disk has %s free, less than kran's reserve, and the caches could not be trimmed for %s (container jobs kept running): new container jobs wait until the running ones end, at most %s",
					fmtGiB(m.ct.diskFree), now.Sub(m.starveRefLocked()).Round(time.Minute), cachePauseMax)
			} else if used, budget, ok := m.budgetStarvedLocked(now); ok {
				m.ct.pause, m.ct.pauseUsed, m.ct.pauseBudget = now, used, budget
				m.logf("container caches: they hold %s against a budget of %s and no full trim ran for %s (container jobs kept running, and a trim while they run deletes Go's build cache only): new container jobs wait until the running ones end, at most %s",
					fmtGiB(used), fmtGiB(budget), now.Sub(m.starveRefLocked()).Round(time.Minute), cachePauseMax)
			}
		}
		return false
	}
	return true
}

// trimEndedLocked records the end of a trim (m.ct.mu held): any end ends
// the pause (a trim that failed or timed out would otherwise keep it and
// start again at once), and a measured report is kept.
func (m *manager) trimEndedLocked(rep cacheReport, err error) {
	live := m.ct.live
	m.ct.running, m.ct.done, m.ct.trimAt, m.ct.live = nil, nil, time.Time{}, false
	if !live {
		m.ct.pause = time.Time{} // a pause waits for a full pass, never a live one
	} else {
		m.ct.liveIdle = err != nil || rep.Removed == 0
		if err == nil && rep.Total > 0 && rep.Free >= rep.Reserve && !m.ct.pause.IsZero() {
			// A live pass brought the disk back to its reserve: nothing is
			// left for the pause to wait for (SPEC §6.2).
			m.ct.pause = time.Time{}
			m.logf("container caches: a trim while jobs run left the Docker disk %s free, at least kran's reserve of %s: container jobs start again", fmtGiB(rep.Free), fmtGiB(rep.Reserve))
		}
	}
	if err == nil && rep.Total > 0 { // measured (a trim skipped for a running job was not)
		if prev := m.ct.report; !rep.Scanned && prev != nil && prev.Scanned {
			// A resumed plan does not scan: what a full pass may delete is
			// what the last scan found less what this one removed.
			rep.Deletable, rep.Scanned = max(0, prev.Deletable-rep.Reclaimed), true
		}
		m.ct.report, m.ct.reportAt = &rep, m.now()
		m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = rep.Free, rep.Total, m.now()
	}
}

// cachePauseReason is the container runtime's reason while it pauses for a
// starved trim ("" when it does not): since when, what it waits for, until
// when at most.
func (m *manager) cachePauseReason() string {
	r, _ := m.cachePause()
	return r
}

// cachePause is cachePauseReason with the same state as data
// (proto.RuntimeHold; nil when it does not pause). The prose stays as it
// was: callers grep it.
func (m *manager) cachePause() (string, *proto.RuntimeHold) {
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	if m.ct.pause.IsZero() || m.now().After(m.ct.pause.Add(cachePauseMax)) {
		// Past its bound it holds nothing back any more, though the
		// reaper ends it only at its next tick: until is a promise.
		return "", nil
	}
	clock := func(t time.Time) string { return t.Local().Format("15:04") }
	h := &proto.RuntimeHold{Reason: proto.RuntimeHoldCacheTrim, Since: m.ct.pause.UTC(), Until: m.ct.pause.Add(cachePauseMax).UTC()}
	r := cachePausePrefix
	if m.ct.diskTotal > 0 {
		h.Free, h.Reserve = m.ct.diskFree, m.reserveFor(m.ct.diskTotal)
	}
	switch {
	case m.ct.pauseBudget > 0:
		h.Used, h.Budget = m.ct.pauseUsed, m.ct.pauseBudget
		r += fmt.Sprintf(" (they hold %s, over their budget of %s)", fmtGiB(h.Used), fmtGiB(h.Budget))
	case m.ct.diskTotal > 0:
		r += fmt.Sprintf(" (%s free, it keeps %s)", fmtGiB(h.Free), fmtGiB(h.Reserve))
	}
	if m.ct.running != nil {
		h.Trimming = true
		r += ": the trim runs since " + clock(m.ct.trimAt)
	} else {
		n := m.containerJobs()
		h.Waiting = n
		jobs := "1 running container job"
		if n != 1 {
			jobs = fmt.Sprintf("%d running container jobs", n)
		}
		r += fmt.Sprintf(": since %s container jobs wait for %s to end", clock(m.ct.pause), jobs)
	}
	return r + ", at most until " + clock(m.ct.pause.Add(cachePauseMax)), h
}

// maybeTrimCaches starts a cache trim when one is due and nothing uses
// the caches. It returns at once; the trim runs in the background.
func (m *manager) maybeTrimCaches(ctx context.Context) {
	if m.tun.cacheTrimEvery <= 0 {
		return // tests
	}
	dk, _ := m.docker()
	if dk == nil {
		return
	}
	// Read before the lock: it asks the daemon, which holds locks of its own.
	m.ct.heldBusy.Store(m.opts.HeldClassBusy != nil && m.opts.HeldClassBusy())
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	now := m.now()
	active := m.containerJobsActive()
	var live *liveArgs
	if !m.pauseStepLocked(now, active) {
		// Container jobs run: a live pass deletes what may go beside them
		// (Go's build cache, SPEC §6.2), once per period, or every
		// liveTightEvery while the Docker disk keeps less free than the
		// reserve plus the margin; the full pass waits for its chance.
		every := m.tun.cacheTrimEvery
		aim := int64(0)
		if tight, a := m.liveTightLocked(now); tight {
			aim = a
			if !m.ct.liveIdle {
				every = min(every, liveTightEvery)
			}
		}
		if !active || m.ct.running != nil || now.Sub(m.ct.lastLive) < every {
			return // the next pass tries again
		}
		live = &liveArgs{cutoff: m.liveCutoff(), readerAge: -1, aim: aim}
	}
	// Checked at most once per period: most nodes never run a container
	// job, and these ask Docker.
	if live != nil {
		m.ct.lastLive = now
	} else {
		m.ct.last = now
	}
	if !m.imageBuilt(ctx, dk) || !m.volumeExists(ctx, dk, m.volume("cache")) {
		if live == nil {
			m.ct.pause = time.Time{} // nothing to trim: never hold jobs back for it
		}
		return // no container job ran here yet
	}
	tctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	done := make(chan struct{})
	m.ct.running, m.ct.done, m.ct.trimAt, m.ct.live = cancel, done, now, live != nil
	go func() {
		defer close(done)
		defer cancel()
		if live != nil && dk.api != nil {
			// The processes that may hold a cache path, read just before
			// the pass (liveproc.go); their age as of the pass's start.
			m.readLiveArgs(tctx, dk.api.get, live)
		}
		rep, err := m.runCacheTrimIn(tctx, dk, m.imageTag(), live)
		m.ct.mu.Lock()
		m.trimEndedLocked(rep, err)
		m.ct.mu.Unlock()
		if err == nil && live == nil && rep.Total > 0 && rep.Free < rep.Reserve {
			// The caches alone did not free enough: idle slots next.
			m.reclaimVolumeSlots(tctx, true)
		}
		what := "container caches"
		if live != nil {
			what = "container caches (while jobs run, Go's build cache only"
			if live.readerAge >= 0 {
				what += fmt.Sprintf(", unused since the oldest process that may hold a cache path started %s ago", (time.Duration(live.readerAge) * time.Second).Round(time.Second))
			}
			what += ")"
		}
		switch {
		case err != nil && tctx.Err() == nil:
			m.logf("%s: trim failed: %v", what, err)
		case err != nil:
		case rep.Skipped != "":
			m.logf("%s: trim skipped: %s", what, rep.Skipped)
		case rep.Removed > 0:
			m.logf("%s: removed %d least recently used entries, reclaimed %s (%s → %s, budget %s; Docker disk %s free)",
				what, rep.Removed, fmtGiB(rep.Reclaimed), fmtGiB(rep.Used), fmtGiB(rep.After), fmtGiB(rep.Budget), fmtGiB(rep.Free))
		}
	}()
}

// starveRefLocked is the time a trim counts as overdue from (m.ct.mu held):
// when the last full pass started, or, for a daemon that has not started
// one since it came up, when it came up. Without that, a node that always
// runs a container job never started a pass, its last time stayed zero and
// the pause below could never come (2026-12-02, macbook-main: caches of
// 24.7 GB against a budget of 15 GiB).
func (m *manager) starveRefLocked() time.Time {
	if !m.ct.last.IsZero() {
		return m.ct.last
	}
	return m.ct.born
}

// trimStarvedLocked: a trim is overdue by cacheStarveAfter and the Docker
// disk, as last measured, keeps less free than the reserve (m.ct.mu held).
func (m *manager) trimStarvedLocked(now time.Time) bool {
	ref := m.starveRefLocked()
	if ref.IsZero() || now.Sub(ref) < m.tun.cacheTrimEvery+cacheStarveAfter {
		return false
	}
	free, total := m.ct.diskFree, m.ct.diskTotal
	if total <= 0 || now.Sub(m.ct.diskAt) > 2*volumeDiskEvery {
		return false // unknown or stale
	}
	if r := m.ct.report; r != nil && r.Futile && now.Sub(m.ct.reportAt) < m.tun.cacheTrimEvery && free >= r.Free {
		// The last trim could not bring the disk to its reserve and left
		// nothing it may delete: waiting for another would only stop jobs.
		// That judgement lapses after a trim period, or as soon as the disk
		// has less free than that trim left (caches or slots grew, so there
		// may be something to delete again).
		return false
	}
	return free < m.reserveFor(total)
}

// budgetStarvedLocked: the caches stand over their budget by a quarter or
// more as the last pass measured them (not older than two trim periods),
// what a full pass may delete would bring them under it (the rest, the
// persistent home and installed binaries, stays whatever it does: a pause
// for that would stop jobs for nothing), and no full pass was started for
// cacheOverBudgetAfter. It returns what the caches hold and the budget
// (m.ct.mu held).
func (m *manager) budgetStarvedLocked(now time.Time) (used, budget int64, ok bool) {
	r := m.ct.report
	ref := m.starveRefLocked()
	if r == nil || r.Budget <= 0 || ref.IsZero() || now.Sub(ref) < cacheOverBudgetAfter || now.Sub(m.ct.reportAt) > 2*m.tun.cacheTrimEvery {
		return 0, 0, false
	}
	if r.After <= r.Budget+r.Budget/4 {
		return 0, 0, false
	}
	if r.Scanned && r.After-r.Deletable >= r.Budget*8/10 {
		return 0, 0, false
	}
	// If disk space is measured fresh and comfortably above 2x reserve, do not
	// black out incoming container jobs solely to enforce cache budget.
	if m.ct.diskTotal > 0 && now.Sub(m.ct.diskAt) <= 2*volumeDiskEvery && m.ct.diskFree >= 2*m.reserveFor(m.ct.diskTotal) {
		return 0, 0, false
	}
	return r.After, r.Budget, true
}

func (m *manager) volumeExists(ctx context.Context, dk *dockerEnv, name string) bool {
	var v struct{ Name string }
	return dk.api.get(ctx, "/volumes/"+name, &v) == nil && v.Name == name
}

// runCacheTrim runs `kran internal cache-trim` in the runner image with
// both cache volumes, as the node's user, without network.
func (m *manager) runCacheTrim(ctx context.Context, dk *dockerEnv) (cacheReport, error) {
	return m.runCacheTrimIn(ctx, dk, m.imageTag(), nil)
}

// liveArgs are a live pass's bounds: the cutoff by the oldest running
// job's start (liveCutoff; zero: none), the age of the oldest process that
// may hold a cache path as read at readAt (liveproc.go; -1: not read, the
// cutoff applies), and the free space to aim for (0: the reserve).
type liveArgs struct {
	cutoff    time.Time
	readerAge int64
	readAt    time.Time
	aim       int64
}

// readLiveArgs reads the age of the oldest process that may hold a cache
// path into live (unchanged when the read fails: the cutoff by the oldest
// job's start applies). The age counts from before the read: a Mac that
// sleeps during it adds the sleep to the age (liveCLIArgs), never the
// other way.
func (m *manager) readLiveArgs(ctx context.Context, get apiGetter, live *liveArgs) {
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	at := m.now()
	if age, ok := cacheReaderAge(rctx, get, m.volume("cache"), m.trimName()); ok {
		live.readerAge, live.readAt = age, at
	}
}

// liveCLIArgs are the trim's flags for a live pass at now: the reader age
// as of now (on the wall clock: Round(0) drops the monotonic reading, which
// on a Mac stops while it sleeps), else the job-start cutoff; and the aim.
func liveCLIArgs(live *liveArgs, now time.Time) []string {
	args := []string{"--live"}
	if live.readerAge >= 0 {
		elapsed := max(0, now.Round(0).Sub(live.readAt.Round(0)))
		age := live.readerAge + int64(elapsed/time.Second) + 1
		args = append(args, "--reader-age", strconv.FormatInt(age, 10))
	} else if !live.cutoff.IsZero() {
		args = append(args, "--cutoff", strconv.FormatInt(live.cutoff.Unix(), 10))
	}
	if live.aim > 0 {
		args = append(args, "--aim", strconv.FormatInt(live.aim, 10))
	}
	return args
}

// liveTightEvery spaces live passes while the Docker disk keeps less free
// than the reserve plus the margin (liveTightLocked), unless the last one
// deleted nothing.
const liveTightEvery = 10 * time.Minute

// trimMargin is how far above the reserve the Docker disk should stay:
// runtime.container.cache_trim_margin, else max(5 GiB, 5% of the disk).
func (m *manager) trimMargin(total int64) int64 {
	if m.opts.CacheTrimMargin > 0 {
		return m.opts.CacheTrimMargin
	}
	return max(5*gib, total/20)
}

// liveTightLocked reports whether the Docker disk, as last measured (and
// not stale), keeps less free than the reserve plus the margin, and that
// sum (m.ct.mu held).
func (m *manager) liveTightLocked(now time.Time) (bool, int64) {
	free, total := m.ct.diskFree, m.ct.diskTotal
	if total <= 0 || now.Sub(m.ct.diskAt) > 2*volumeDiskEvery {
		return false, 0
	}
	aim := m.reserveFor(total) + m.trimMargin(total)
	return free < aim, aim
}

// runCacheTrimIn runs the trim in the runner image image (the build guard
// uses the image of an earlier version while this version's is not built).
// A live pass gets a cutoff (liveCutoff; zero: none).
func (m *manager) runCacheTrimIn(ctx context.Context, dk *dockerEnv, image string, live *liveArgs) (cacheReport, error) {
	name := m.trimName()
	dk.run(ctx, nil, "rm", "--force", name)
	args := []string{"run", "--rm", "--pull=never", "--name", name, "--label", "kran.ns=" + m.ns, "--label", "kran.role=trim",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--network", "none",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--cpus", "1", "--cpu-shares", "256", "--memory", "1g",
		"--mount", "type=volume,src=" + m.volume("cache") + ",dst=" + ctrCache,
		"--mount", "type=volume,src=" + m.volume("tools") + ",dst=" + ctrTools,
		"--entrypoint", ctrKran, image, "internal", "cache-trim",
		"--cache", ctrCache, "--tools", ctrTools,
		"--budget", strconv.FormatInt(m.opts.CacheBudget, 10), "--floor", strconv.FormatInt(m.opts.DiskFloor, 10),
		"--reserve", strconv.FormatInt(m.opts.DiskReserve, 10)}
	if live != nil {
		// The age as of now: the container judges it on its own clock.
		args = append(args, liveCLIArgs(live, m.now())...)
	}
	out, err := dk.run(ctx, nil, args...)
	if err != nil {
		return cacheReport{}, err
	}
	var rep cacheReport
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &rep); err != nil {
		return cacheReport{}, fmt.Errorf("trim report: %v (%q)", err, out)
	}
	return rep, nil
}

// refreshGuestDisk shares the scheduler's workspace df with slot reports
// and admission. Its own timestamp survives memory-only samples, so a
// cached df cannot override a more recent trim or slot measurement.
func (m *manager) refreshGuestDisk() {
	if m.opts.VMInside == nil {
		return
	}
	in := m.opts.VMInside()
	if in == nil || in.DiskTotal <= 0 || in.DiskFree < 0 || in.DiskFree > in.DiskTotal {
		return
	}
	if age := m.now().Sub(in.DiskReadAt); age < 0 || age > 3*proto.RuntimeDiskEvery {
		return
	}
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	if in.DiskReadAt.After(m.ct.diskAt) {
		m.ct.diskAt, m.ct.diskFree, m.ct.diskTotal = in.DiskReadAt, in.DiskFree, in.DiskTotal
	}
}

// checkDockerDiskFloor applies the disk floor to the Docker disk, where
// container jobs write (slots in the volume on macOS, the caches, each
// job's /tmp), using the newest measurement. Below it, the next
// reaper pass trims at once; until that frees enough, container jobs are
// refused with reason disk.
func (m *manager) checkDockerDiskFloor() error {
	m.refreshGuestDisk()
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	free, total := m.ct.diskFree, m.ct.diskTotal
	if total <= 0 || m.now().Sub(m.ct.diskAt) > 2*cacheTrimEvery {
		return nil // unknown or stale: do not block jobs on it
	}
	floor := m.floorFor(total)
	if free >= floor {
		return nil
	}
	m.ct.last, m.ct.slotCheck = time.Time{}, time.Time{}
	return fmt.Errorf("%w: the Docker disk on %s has %s free, needs at least %s; kran is trimming its caches and idle slots, or free space with `docker system prune`",
		ErrDiskFloor, m.opts.NodeName, fmtGiB(free), fmtGiB(floor))
}

// cacheStatus is the last trim's report for the container runtime's
// status ("" fields when none ran yet).
func (m *manager) cacheStatus() *proto.CacheStatus {
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	r := m.ct.report
	if r == nil {
		return nil
	}
	cs := &proto.CacheStatus{Used: r.After, Budget: r.Budget, DiskFree: r.Free, DiskTotal: r.Total,
		Reserve: r.Reserve, Reclaimed: r.Reclaimed, At: m.ct.reportAt.UTC(),
		Deletable: r.Deletable, Scanned: r.Scanned, ScratchRemoved: r.ScratchRemoved, ScratchBytes: r.ScratchBytes}
	if r.Total > 0 {
		cs.Floor, cs.Margin = m.floorFor(r.Total), m.trimMargin(r.Total)
	}
	if m.ct.diskAt.After(m.ct.reportAt) {
		cs.DiskFree, cs.DiskTotal = m.ct.diskFree, m.ct.diskTotal
	}
	return cs
}

type heldClassKey struct{}

// WithHeldClass marks ctx as a request of a job of the node's held class
// (accept.hold, SPEC §6.12): a pause for the caches does not refuse it.
func WithHeldClass(ctx context.Context) context.Context {
	return context.WithValue(ctx, heldClassKey{}, true)
}

// HeldClass reports whether ctx was marked by WithHeldClass.
func HeldClass(ctx context.Context) bool { return heldClass(ctx) }

func heldClass(ctx context.Context) bool {
	v, _ := ctx.Value(heldClassKey{}).(bool)
	return v
}
