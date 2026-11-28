package execenv

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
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
const (
	cacheStarveAfter = 15 * time.Minute
	cachePauseMax    = 15 * time.Minute
)

// cachePausePrefix starts the container runtime's reason while it pauses.
const cachePausePrefix = "kran is trimming its caches on the Docker disk"

type cacheTrim struct {
	mu       sync.Mutex
	holds    int                // container jobs being started
	running  context.CancelFunc // non-nil while a trim runs
	live     bool               // the running trim is a live pass (jobs may run beside it)
	lastLive time.Time          // when the last live pass started
	trimAt   time.Time          // when the running trim started
	pause    time.Time          // new container jobs wait for a starved trim since then (zero: none)
	done     chan struct{}
	last     time.Time
	report   *cacheReport
	reportAt time.Time

	// The Docker disk as last measured (trim or slot check).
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
// already running is stopped first.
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
		if m.ct.pause.IsZero() && m.trimStarvedLocked(now) {
			m.ct.pause = now
			m.logf("container caches: the Docker disk has %s free, less than kran's reserve, and the caches could not be trimmed for %s (container jobs kept running): new container jobs wait until the running ones end, at most %s",
				fmtGiB(m.ct.diskFree), now.Sub(m.ct.last).Round(time.Minute), cachePauseMax)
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
	}
	if err == nil && rep.Total > 0 { // measured (a trim skipped for a running job was not)
		m.ct.report, m.ct.reportAt = &rep, m.now()
		m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = rep.Free, rep.Total, m.now()
	}
}

// cachePauseReason is the container runtime's reason while it pauses for a
// starved trim ("" when it does not): since when, what it waits for, until
// when at most.
func (m *manager) cachePauseReason() string {
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	if m.ct.pause.IsZero() {
		return ""
	}
	clock := func(t time.Time) string { return t.Local().Format("15:04") }
	r := cachePausePrefix
	if m.ct.diskTotal > 0 {
		r += fmt.Sprintf(" (%s free, it keeps %s)", fmtGiB(m.ct.diskFree), fmtGiB(m.reserveFor(m.ct.diskTotal)))
	}
	if m.ct.running != nil {
		r += ": the trim runs since " + clock(m.ct.trimAt)
	} else {
		n := m.containerJobs()
		jobs := "1 running container job"
		if n != 1 {
			jobs = fmt.Sprintf("%d running container jobs", n)
		}
		r += fmt.Sprintf(": since %s container jobs wait for %s to end", clock(m.ct.pause), jobs)
	}
	return r + ", at most until " + clock(m.ct.pause.Add(cachePauseMax))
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
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	now := m.now()
	active := m.containerJobsActive()
	live := false
	var cutoff time.Time
	if !m.pauseStepLocked(now, active) {
		// Container jobs run: a live pass deletes what may go beside them
		// (Go's build cache, SPEC §6.2), once per period; the full pass
		// waits for its chance as before.
		if !active || m.ct.running != nil || now.Sub(m.ct.lastLive) < m.tun.cacheTrimEvery {
			return // the next pass tries again
		}
		live = true
		cutoff = m.liveCutoff()
	}
	// Checked at most once per period: most nodes never run a container
	// job, and these ask Docker.
	if live {
		m.ct.lastLive = now
	} else {
		m.ct.last = now
	}
	if !m.imageBuilt(ctx, dk) || !m.volumeExists(ctx, dk, m.volume("cache")) {
		if !live {
			m.ct.pause = time.Time{} // nothing to trim: never hold jobs back for it
		}
		return // no container job ran here yet
	}
	tctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	done := make(chan struct{})
	m.ct.running, m.ct.done, m.ct.trimAt, m.ct.live = cancel, done, now, live
	go func() {
		defer close(done)
		defer cancel()
		rep, err := m.runCacheTrimIn(tctx, dk, m.imageTag(), live, cutoff)
		m.ct.mu.Lock()
		m.trimEndedLocked(rep, err)
		m.ct.mu.Unlock()
		if err == nil && !live && rep.Total > 0 && rep.Free < rep.Reserve {
			// The caches alone did not free enough: idle slots next.
			m.reclaimVolumeSlots(tctx, true)
		}
		what := "container caches"
		if live {
			what = "container caches (while jobs run, Go's build cache only)"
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

// trimStarvedLocked: a trim is overdue by cacheStarveAfter and the Docker
// disk, as last measured, keeps less free than the reserve (m.ct.mu held).
func (m *manager) trimStarvedLocked(now time.Time) bool {
	if m.ct.last.IsZero() || now.Sub(m.ct.last) < m.tun.cacheTrimEvery+cacheStarveAfter {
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

func (m *manager) volumeExists(ctx context.Context, dk *dockerEnv, name string) bool {
	var v struct{ Name string }
	return dk.api.get(ctx, "/volumes/"+name, &v) == nil && v.Name == name
}

// runCacheTrim runs `kran internal cache-trim` in the runner image with
// both cache volumes, as the node's user, without network.
func (m *manager) runCacheTrim(ctx context.Context, dk *dockerEnv) (cacheReport, error) {
	return m.runCacheTrimIn(ctx, dk, m.imageTag(), false, time.Time{})
}

// runCacheTrimIn runs the trim in the runner image image (the build guard
// uses the image of an earlier version while this version's is not built).
// A live pass gets a cutoff (liveCutoff; zero: none).
func (m *manager) runCacheTrimIn(ctx context.Context, dk *dockerEnv, image string, live bool, cutoff time.Time) (cacheReport, error) {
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
	if live {
		args = append(args, "--live")
		if !cutoff.IsZero() {
			args = append(args, "--cutoff", strconv.FormatInt(cutoff.Unix(), 10))
		}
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

// checkDockerDiskFloor applies the disk floor to the Docker disk, where
// container jobs write (slots in the volume on macOS, the caches, each
// job's /tmp), as the last cache trim measured it. Below it, the next
// reaper pass trims at once; until that frees enough, container jobs are
// refused with reason disk.
func (m *manager) checkDockerDiskFloor() error {
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	free, total := m.ct.diskFree, m.ct.diskTotal
	if total <= 0 || m.now().Sub(m.ct.diskAt) > 2*cacheTrimEvery {
		return nil // unknown or stale: do not block jobs on it
	}
	floor := m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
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
		Reserve: r.Reserve, Reclaimed: r.Reclaimed, At: m.ct.reportAt.UTC()}
	if m.ct.diskAt.After(m.ct.reportAt) {
		cs.DiskFree, cs.DiskTotal = m.ct.diskFree, m.ct.diskTotal
	}
	return cs
}
