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
// measurement when it is not older than 2*cacheTrimEvery (as
// checkDockerDiskFloor reads it). An error when none is known.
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
	if m.ct.diskTotal > 0 && m.now().Sub(m.ct.diskAt) <= 2*cacheTrimEvery {
		return m.ct.diskFree, m.ct.diskTotal, nil
	}
	return 0, 0, fmt.Errorf("the Docker disk is not measured")
}

// imageRoom: what is free, the floor, the expected image size and whether
// the image fits above the floor. known is false when the disk cannot be
// measured.
func (m *manager) imageRoom(ctx context.Context, dk *dockerEnv) (free, total, floor, size int64, fits, known bool) {
	var err error
	free, total, err = m.dockerDiskNow(ctx, dk)
	if err != nil || total <= 0 {
		return 0, 0, 0, 0, true, false
	}
	floor = m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
	size = m.lastImageSize()
	return free, total, floor, size, free-size >= floor, true
}

func (m *manager) imageRoomError(free, floor, size int64) error {
	return fmt.Errorf("%w: not building the runner image %s on %s: the Docker disk has %s free, kran keeps %s free (its floor) and the image needs about %s; free space on that disk first (docker system prune, or other data on it)",
		ErrDiskFloor, m.imageTag(), m.opts.NodeName, fmtGiB(free), fmtGiB(floor), fmtGiB(size))
}

// warnUnmeasured says, loudly and once per start of a build, that the
// Docker disk could not be measured: the image is then built without a
// judgement (kran judges only what it measures; on a fresh node there is
// no helper and no trim to measure with).
func (m *manager) warnUnmeasured() {
	m.logf("container runtime: WARNING: the Docker disk of %s could not be measured; the runner image %s is built without checking the disk floor", m.opts.NodeName, m.imageTag())
}

// checkImageRoom refuses a build that does not fit (no trimming here: the
// callers did that before, outside the locks the build runs under).
func (m *manager) checkImageRoom(ctx context.Context, dk *dockerEnv) error {
	free, _, floor, size, fits, known := m.imageRoom(ctx, dk)
	if !known || fits {
		return nil
	}
	return m.imageRoomError(free, floor, size)
}

// makeRoomForImage runs before a runner image is built (a job's first use,
// or the preparation after an upgrade): when the disk would cross its floor,
// the cache trim runs, then the slot reclaim up to max(reserve, floor +
// image size); the build is refused when it would still cross. It does
// nothing when the image is built or building. Slot removal goes through
// the running sync helper as root (removeVolumeSlot), never through
// ensureContainerReady, so it does not wait for the image it makes room for.
func (m *manager) makeRoomForImage(ctx context.Context, dk *dockerEnv) error {
	if dk == nil || m.imageBuilt(ctx, dk) {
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
	free, total, floor, size, fits, known := m.imageRoom(ctx, dk)
	if !known {
		m.warnUnmeasured()
		return nil
	}
	if fits {
		return nil
	}
	m.logf("container runtime: the Docker disk has %s free; the runner image (about %s) and kran's floor of %s need more: trimming the caches and idle slots first", fmtGiB(free), fmtGiB(size), fmtGiB(floor))
	m.trimBeforeBuild(ctx, dk)
	want := max(m.reserveFor(total), floor+size)
	if m.useVolume() {
		m.reclaimVolumeSlotsTo(ctx, true, want)
	}
	m.reclaimHostSlotsTo(ctx, want)
	free, _, floor, size, fits, known = m.imageRoom(ctx, dk)
	if !known || fits {
		return nil
	}
	err := m.imageRoomError(free, floor, size)
	m.logf("container runtime: %v", err)
	return err
}

// trimBeforeBuild runs the cache trim in the runner image of an earlier
// version (this version's is not built). It needs that image to exist
// (checked, never pulled) and uses only the flags every kran with a cache
// trim knows; where it cannot run it is skipped, and said so once.
func (m *manager) trimBeforeBuild(ctx context.Context, dk *dockerEnv) {
	prev := m.previousRunnerImage()
	skip := func(why string) {
		if m.img.trimSkipSaid.CompareAndSwap(false, true) {
			m.logf("container runtime: the cache trim before the image build is skipped: %s; idle slots are reclaimed without it", why)
		}
	}
	if prev == "" || dk.api == nil {
		skip("no earlier runner image to run it in")
		return
	}
	ictx, icancel := context.WithTimeout(ctx, 20*time.Second)
	_, err := dk.run(ictx, nil, "image", "inspect", "--format", "{{.Id}}", prev)
	icancel()
	if err != nil {
		skip("the earlier runner image " + prev + " is gone")
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	rep, err := m.runCacheTrimIn(tctx, dk, prev)
	if err != nil {
		skip("the older kran in " + prev + " could not run it: " + err.Error())
		return
	}
	if rep.Removed > 0 {
		m.logf("container caches: removed %d least recently used entries, reclaimed %s, before the image build", rep.Removed, fmtGiB(rep.Reclaimed))
	}
}

// previousRunnerImage is the runner image of another version this node used
// most recently ("" when none).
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

// removeVolumeSlot deletes a slot of the kran-slots volume as root, in the
// running sync helper's container (`rm -rf --one-file-system`), the way
// nothing a job left in it (a directory without permissions, a file of
// another uid) can stop it. It waits for no image: the helper that runs is
// used as it is. Where no helper runs (Docker restarted), a throwaway
// container of the newest earlier runner image does the same with the
// volume mounted, never pulling. The path comes only from the pool's slot
// reference, validated by slotSubpath.
func (m *manager) removeVolumeSlot(ctx context.Context, s *slot) error {
	sub, err := slotSubpath(m.pool.ref(s).Path)
	if err != nil {
		return err
	}
	dk, why := m.docker()
	if dk == nil {
		return fmt.Errorf("%w: %s", ErrRuntimeUnavailable, why)
	}
	target := ctrSlots + "/" + sub
	rctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	_, err = dk.run(rctx, nil, "exec", "--user", "0", m.syncName(), "rm", "-rf", "--one-file-system", "--", target)
	if err == nil {
		return nil
	}
	msg := err.Error()
	if !strings.Contains(msg, "No such container") && !strings.Contains(msg, "is not running") && !strings.Contains(msg, "is restarting") {
		return slotRemovalError(err)
	}
	prev := m.previousRunnerImage()
	if prev == "" {
		return fmt.Errorf("%w: no sync helper runs and there is no earlier runner image to remove the slot with", ErrRuntimeUnavailable)
	}
	_, err = dk.run(rctx, nil, "run", "--rm", "--pull=never", "--user", "0", "--network", "none",
		"--label", "kran.ns="+m.ns, "--label", "kran.role=trim",
		"--mount", "type=volume,src="+m.volume("slots")+",dst="+ctrSlots,
		"--entrypoint", "rm", prev, "-rf", "--one-file-system", "--", target)
	if err != nil {
		return slotRemovalError(err)
	}
	return nil
}

// slotRemovalError keeps what rm said; slotOwnedError reads it. An error
// that is not about the slot's content is the runtime's.
func slotRemovalError(err error) error {
	if slotOwnedError(err) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
}
