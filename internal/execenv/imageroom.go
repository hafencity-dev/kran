package execenv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Disk room for a runner image (SPEC §6.2, §6.8): kran never pushes a node
// under its disk floor with its own image. Before a build the Docker disk
// must keep the floor plus the image's expected size (the size of the last
// image built here, 2 GiB when unknown). When it would not, the cache trim
// and the slot reclaim run first; when it still would not, the build is
// refused with an error that names the disk, its free space and the floor.

// imageSizeUnknown is the expected size of an image kran has not built on
// this node before.
const imageSizeUnknown = 2 * gib

// imageSizeFile records the size of the last runner image built here.
const imageSizeFile = "runner-image-size"

type imageGuard struct{ mu sync.Mutex }

type guardKey struct{}

func inImageGuard(ctx context.Context) bool { return ctx.Value(guardKey{}) != nil }

func (m *manager) lastImageSize() int64 {
	b, err := os.ReadFile(filepath.Join(m.l.state, imageSizeFile))
	if err != nil {
		return imageSizeUnknown
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n > 0 {
		return n
	}
	return imageSizeUnknown
}

// recordImageSize remembers how big the image just built is.
func (m *manager) recordImageSize(ctx context.Context, dk *dockerEnv, tag string) {
	out, err := dk.run(ctx, nil, "image", "inspect", "--format", "{{.Size}}", tag)
	if err != nil {
		return
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || n <= 0 {
		return
	}
	p := filepath.Join(m.l.state, imageSizeFile)
	tmp := p + fmt.Sprintf(".tmp.%d", os.Getpid())
	if os.WriteFile(tmp, []byte(strconv.FormatInt(n, 10)), 0o600) != nil || os.Rename(tmp, p) != nil {
		os.Remove(tmp)
	}
}

// dockerDiskNow measures the Docker disk: through the running sync helper
// (the volume layout), else the Docker root of a Linux node, else the last
// measurement. An error when none is known.
func (m *manager) dockerDiskNow(ctx context.Context, dk *dockerEnv) (free, total int64, err error) {
	if h := m.tun.dockerDisk; h != nil {
		return h()
	}
	if m.useVolume() {
		if free, total, err = m.volumeDiskSpace(ctx, dk); err == nil {
			return free, total, nil
		}
	} else if root := dk.info.DockerRootDir; root != "" {
		if free, total, err = diskSpace(root); err == nil {
			return free, total, nil
		}
	}
	m.ct.mu.Lock()
	defer m.ct.mu.Unlock()
	if m.ct.diskTotal > 0 {
		return m.ct.diskFree, m.ct.diskTotal, nil
	}
	return 0, 0, fmt.Errorf("the Docker disk is not measured")
}

// imageRoom: the need of a build (floor plus expected size), what is free,
// and whether it fits. ok is true when the disk is unknown (nothing to
// judge by).
func (m *manager) imageRoom(ctx context.Context, dk *dockerEnv) (free, total, floor, size int64, ok bool) {
	var err error
	free, total, err = m.dockerDiskNow(ctx, dk)
	if err != nil || total <= 0 {
		return 0, 0, 0, 0, true
	}
	floor = m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
	size = m.lastImageSize()
	return free, total, floor, size, free-size >= floor
}

func (m *manager) imageRoomError(free, floor, size int64) error {
	return fmt.Errorf("%w: not building the runner image %s on %s: the Docker disk has %s free, kran keeps %s free (its floor) and the image needs about %s; free space on that disk first (docker system prune, or other data on it)",
		ErrDiskFloor, m.imageTag(), m.opts.NodeName, fmtGiB(free), fmtGiB(floor), fmtGiB(size))
}

// checkImageRoom refuses a build that does not fit (no trimming here: the
// callers did that before, outside the locks the build runs under).
func (m *manager) checkImageRoom(ctx context.Context, dk *dockerEnv) error {
	free, _, floor, size, ok := m.imageRoom(ctx, dk)
	if ok {
		return nil
	}
	return m.imageRoomError(free, floor, size)
}

// makeRoomForImage runs before a runner image is built (a job's first use,
// or the preparation after an upgrade): when the disk would cross its floor,
// the cache trim runs, then the slot reclaim; the build is refused when it
// would still cross. It does nothing when the image is built or building.
func (m *manager) makeRoomForImage(ctx context.Context, dk *dockerEnv) error {
	if dk == nil || inImageGuard(ctx) || m.imageBuilt(ctx, dk) {
		return nil
	}
	m.img.mu.Lock()
	building := m.img.building != nil
	m.img.mu.Unlock()
	if building {
		return nil
	}
	m.img.guard.mu.Lock()
	defer m.img.guard.mu.Unlock()
	free, total, floor, size, ok := m.imageRoom(ctx, dk)
	if ok {
		return nil
	}
	m.logf("container runtime: the Docker disk has %s free; the runner image (about %s) and kran's floor of %s need more: trimming the caches and idle slots first", fmtGiB(free), fmtGiB(size), fmtGiB(floor))
	gctx := context.WithValue(ctx, guardKey{}, true)
	if prev := m.previousRunnerImage(); prev != "" && dk.api != nil {
		tctx, cancel := context.WithTimeout(gctx, 10*time.Minute)
		if rep, err := m.runCacheTrimIn(tctx, dk, prev); err != nil {
			m.logf("container runtime: cache trim before the image build: %v", err)
		} else if rep.Removed > 0 {
			m.logf("container caches: removed %d least recently used entries, reclaimed %s, before the image build", rep.Removed, fmtGiB(rep.Reclaimed))
		}
		cancel()
	}
	if m.useVolume() {
		m.reclaimVolumeSlots(gctx, true)
	}
	m.reclaimHostSlots(gctx)
	free, total, floor, size, ok = m.imageRoom(ctx, dk)
	_ = total
	if ok {
		return nil
	}
	err := m.imageRoomError(free, floor, size)
	m.logf("container runtime: %v", err)
	return err
}

// previousRunnerImage is the runner image of another version this node used
// most recently ("" when none): the cache trim runs in it while this
// version's image is not built.
func (m *manager) previousRunnerImage() string {
	cur := m.imageTag()
	best, bestAt := "", time.Time{}
	for tag, at := range m.imageUses() {
		if tag != cur && strings.HasPrefix(tag, m.ns+"-runner:") && (best == "" || at.After(bestAt)) {
			best, bestAt = tag, at
		}
	}
	return best
}
