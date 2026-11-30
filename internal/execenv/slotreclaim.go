package execenv

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Slots under disk pressure (SPEC §6.2): idle slots are kran's to delete
// (a sync recreates them), so when a disk kran fills keeps less free than
// its reserve, the reaper deletes idle slots there, least recently used
// first, until the reserve is back. A slot in use is never touched; the
// 3-day TTL (gcSlots) still applies on top.

// slotReclaimMax bounds the slots one pass deletes.
const slotReclaimMax = 8

// slotReclaimMinIdle keeps slots used this recently while the disk is
// still above its floor: they are small next to the caches, and the next
// job would sync the whole workspace again (on a busy node, every few
// minutes). The cache trim frees space first (ctrtrim.go).
const slotReclaimMinIdle = 30 * time.Minute

// volumeDiskEvery spaces the Docker disk checks of the volume layout
// (each is a docker exec).
const volumeDiskEvery = 5 * time.Minute

// reserveFor is the free space kran keeps on a disk of total bytes: the
// configured accept.disk_reserve, or the default, never below the disk's
// floor. A reserve under the floor left a node degraded (below the floor)
// with no idle slot removed, since the reaper only reclaimed below the
// reserve (mariuspc 2026-11-24: disk_reserve 8 GiB under a 10 GiB floor,
// 74 GB in slots, 8.4 GiB free); now the reaper reclaims as soon as the disk
// reaches its floor (the next 30 s pass), as the cache trim already did.
func (m *manager) reserveFor(total int64) int64 {
	floor := m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
	if m.opts.DiskReserve > 0 {
		return max(m.opts.DiskReserve, floor)
	}
	return max(diskReserve(total), floor)
}

// reclaimHostSlots: slots on this machine's disk (native slots, and
// container slots on Linux).
func (m *manager) reclaimHostSlots(ctx context.Context) { m.reclaimHostSlotsTo(ctx, 0) }

// reclaimHostSlotsTo is reclaimHostSlots that reaches at least want free
// (0: the reserve), taking recently used slots too.
func (m *manager) reclaimHostSlotsTo(ctx context.Context, want int64) {
	m.reclaimSlotsTo(ctx, locHost, "the disk", func() (int64, int64, error) { return diskSpace(m.l.slotsDir()) }, want)
}

// reclaimVolumeSlots: slots in the kran-slots volume, on the Docker disk
// (macOS). It measures that disk through the sync helper, at most every
// volumeDiskEvery unless now.
func (m *manager) reclaimVolumeSlots(ctx context.Context, now bool) {
	m.reclaimVolumeSlotsTo(ctx, now, 0)
}

// reclaimVolumeSlotsTo: reclaimVolumeSlots that reaches at least want free
// (0: the reserve).
func (m *manager) reclaimVolumeSlotsTo(ctx context.Context, now bool, want int64) {
	if !m.useVolume() {
		return
	}
	dk, _ := m.docker()
	if dk == nil {
		return
	}
	m.ct.mu.Lock()
	due := now || m.now().Sub(m.ct.slotCheck) >= volumeDiskEvery
	if due {
		m.ct.slotCheck = m.now()
	}
	m.ct.mu.Unlock()
	if !due {
		return
	}
	m.reclaimSlotsTo(ctx, locVolume, "the Docker disk", func() (int64, int64, error) {
		free, total, err := m.volumeDiskSpace(ctx, dk)
		if err == nil {
			m.setDockerDisk(free, total)
		}
		return free, total, err
	}, want)
	m.readVMPipePages(ctx, dk)
}

// readVMPipePages reads fs.pipe-user-pages-soft of the Docker VM's kernel
// through the running sync helper (any container sees the kernel's value),
// for kran doctor. kran does not configure that VM (Colima, Docker Desktop
// and the like own it), so it only reports the value.
func (m *manager) readVMPipePages(ctx context.Context, dk *dockerEnv) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := dk.run(ctx, nil, "exec", m.syncName(), "cat", "/proc/sys/fs/pipe-user-pages-soft")
	if err != nil {
		return
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
		m.ct.mu.Lock()
		m.ct.vmPipePages = n
		m.ct.mu.Unlock()
	}
}

// volumeDiskSpace asks the running sync helper how full the Docker disk
// is (it mounts kran-slots). An error when it does not run: then no slot
// was synced since Docker started, and nothing grew.
func (m *manager) volumeDiskSpace(ctx context.Context, dk *dockerEnv) (free, total int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := dk.run(ctx, nil, "exec", m.syncName(), "df", "-B1", "--output=avail,size", ctrSlots)
	if err != nil {
		return 0, 0, err
	}
	return parseDF(string(out))
}

// parseDF reads `df -B1 --output=avail,size` (a header, then one line).
func parseDF(out string) (free, total int64, err error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) != 2 {
		return 0, 0, strconv.ErrSyntax
	}
	if free, err = strconv.ParseInt(f[0], 10, 64); err != nil {
		return 0, 0, err
	}
	if total, err = strconv.ParseInt(f[1], 10, 64); err != nil {
		return 0, 0, err
	}
	return free, total, nil
}

func (m *manager) reclaimSlots(ctx context.Context, loc slotLoc, disk string, space func() (int64, int64, error)) {
	m.reclaimSlotsTo(ctx, loc, disk, space, 0)
}

// reclaimSlotsTo deletes idle slots until the disk keeps its reserve, or
// want when that is more (the room a runner image needs, imageroom.go); a
// want above zero is urgent: slots used within slotReclaimMinIdle go too.
func (m *manager) reclaimSlotsTo(ctx context.Context, loc slotLoc, disk string, space func() (int64, int64, error), want int64) {
	free, total, err := space()
	if err != nil || total <= 0 {
		return
	}
	reserve := max(m.reserveFor(total), want)
	floor := m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
	aim := m.slotAim(loc, total, want)
	for i := 0; i < slotReclaimMax && free < aim && ctx.Err() == nil; i++ {
		var before time.Time
		if free >= floor && want <= 0 {
			before = m.pool.now().Add(-slotReclaimMinIdle) // the clock lastUsed is kept on
		}
		s := m.pool.evictLRUSkipping(loc, before, m.slotStuck)
		if s == nil {
			if before.IsZero() {
				m.logf("disk: %s on %s has %s free, below the %s kran keeps free, and no idle slot is left to remove", disk, m.opts.NodeName, fmtGiB(free), fmtGiB(reserve))
			}
			return // the rest was used within slotReclaimMinIdle: kept above the floor
		}
		m.logf("disk: removing idle slot %s/%d (last used %s): %s has %s free, kran keeps %s free",
			short(s.repo), s.index, m.slotLastUsed(s).Format(time.DateTime), disk, fmtGiB(free), fmtGiB(aim))
		if err := m.removeSlot(ctx, s); err != nil {
			m.giveBackSlot(ctx, s, err)
			if !slotOwnedError(err) {
				// The runtime or the disk is the trouble, not this slot:
				// the pass ends, nothing is marked.
				m.logf("disk: removing slot %s/%d: %v", short(s.repo), s.index, err)
				return
			}
			m.markStuck(s, err)
			continue // the next least recently used idle slot; the pass stays bounded by slotReclaimMax
		}
		m.clearStuck(s)
		if free, total, err = space(); err != nil {
			return
		}
	}
}

// slotAim is the free space a reclaim pass on loc works towards: the
// reserve (or want when more). On the Docker disk, slots idle for
// slotReclaimMinIdle go already below the reserve plus the trim margin, as
// the caches do while jobs run (SPEC §6.2): a busy node then never reaches
// the reserve, where container jobs would wait for a cache trim. An urgent
// want (the room a runner image needs) is never widened.
func (m *manager) slotAim(loc slotLoc, total, want int64) int64 {
	reserve := max(m.reserveFor(total), want)
	if loc == locVolume && want <= 0 {
		return max(reserve, m.reserveFor(total)+m.trimMargin(total))
	}
	return reserve
}

// A slot whose deletion fails (a directory or file a job left that the
// helper cannot remove, even as root) must not hold the reclaim: it is
// skipped with a back-off that doubles from slotStuckBackoff to
// slotStuckBackoffMax, and logged once per back-off, not every pass
// (macbook-main 2026-11-24: the same slot retried every 5 minutes, the
// 49 GB of the other idle slots never touched).
const (
	slotStuckBackoff    = 10 * time.Minute
	slotStuckBackoffMax = 4 * time.Hour
)

type stuckSlot struct {
	until time.Time
	wait  time.Duration
}

// slotOwnedError: the error comes from the slot's own content (a permission
// that even root's removal met, a directory that stays non-empty, a mount):
// only these mark a slot stuck.
func slotOwnedError(err error) bool {
	if errors.Is(err, ErrRuntimeUnavailable) || errors.Is(err, ErrDiskFloor) {
		return false
	}
	if errors.Is(err, errSlotInUse) {
		return true
	}
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EBUSY) {
		return true
	}
	msg := strings.ToLower(err.Error())
	// The Docker CLI's own wording when the engine refuses or is away; a
	// path in rm's message (a slot holding a file named docker.sock) is not
	// this.
	for _, w := range []string{"to connect to the docker daemon socket", "cannot connect to the docker daemon", "is the docker daemon running", "error during connect"} {
		if strings.Contains(msg, w) {
			return false
		}
	}
	for _, w := range []string{"permission denied", "operation not permitted", "directory not empty", "resource busy", "mount point", "is a symlink", "does not resolve"} {
		if strings.Contains(msg, w) {
			return true
		}
	}
	return false
}

// slotStuck reports whether s is in its back-off (called with the pool lock
// held: it takes only stuckMu).
func (m *manager) slotStuck(s *slot) bool {
	m.stuckMu.Lock()
	defer m.stuckMu.Unlock()
	st, ok := m.stuck[s]
	return ok && m.pool.now().Before(st.until)
}

func (m *manager) markStuck(s *slot, err error) {
	m.stuckMu.Lock()
	if m.stuck == nil {
		m.stuck = map[*slot]stuckSlot{}
	}
	k := s
	wait := slotStuckBackoff
	if prev, ok := m.stuck[k]; ok {
		wait = min(prev.wait*2, slotStuckBackoffMax)
	}
	m.stuck[k] = stuckSlot{until: m.pool.now().Add(wait), wait: wait}
	m.stuckMu.Unlock()
	m.logf("disk: removing slot %s/%d: %v; skipped for %s, the next idle slot is taken", short(s.repo), s.index, err, wait)
}

func (m *manager) clearStuck(s *slot) {
	m.stuckMu.Lock()
	delete(m.stuck, s)
	m.stuckMu.Unlock()
}

func (m *manager) slotLastUsed(s *slot) time.Time {
	m.pool.mu.Lock()
	defer m.pool.mu.Unlock()
	return m.pool.lastUsed(s)
}

// setDockerDisk records a measurement of the Docker disk (the disk floor
// of container jobs reads it).
func (m *manager) setDockerDisk(free, total int64) {
	m.ct.mu.Lock()
	m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = free, total, m.now()
	m.ct.mu.Unlock()
}
