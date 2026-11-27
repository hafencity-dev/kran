package execenv

import (
	"context"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// trimSlotsMax bounds the idle slots a trim by hand removes per location.
const trimSlotsMax = 64

// trimBlobKeep: a trim by hand leaves the blobs used this recently (a sync
// that uploaded them commits within minutes).
const trimBlobKeep = 15 * time.Minute

// Trim runs the trim pass now (SPEC §6.2), in the order of the reaper's
// own: this node's idle workspaces (those unused for slotReclaimMinIdle,
// none in use), then the job spool down to its budget, then the blobs down
// to their cap. It touches nothing else: no volume, image or container,
// no running job's dir.
func (m *manager) Trim(ctx context.Context, dry bool) proto.TrimResult {
	m.ht.trimMu.Lock() // one trim by hand at a time: each sizes every job dir
	defer m.ht.trimMu.Unlock()
	r := proto.TrimResult{Node: m.opts.NodeName, DryRun: dry, BlobCap: m.blobCap(), JobSpoolBound: m.jobSpoolBudget()}
	m.trimSlotsNow(ctx, dry, &r)
	if budget := r.JobSpoolBound; budget > 0 {
		b := m.applyJobSpoolBudget(budget, dry)
		r.JobOuts, r.JobOutsFreed, r.JobDirs, r.JobDirsFreed = b.outs, b.outsFreed, b.dirs, b.dirsFreed
		r.SpoolBefore, r.SpoolAfter = b.before, b.after
	} else {
		r.Notes = append(r.Notes, "the job spool has no bound here (runtime.job_spool_budget)")
	}
	n, freed, err := m.blobs.trimTo(r.BlobCap, dry, m.now().Add(-trimBlobKeep))
	r.Blobs, r.BlobsFreed = n, freed
	if err != nil {
		r.Notes = append(r.Notes, fmt.Sprintf("blobs: %v", err))
	}
	if !dry {
		m.logf("trim by hand on %s: removed %d idle workspaces (%s), %d job output spools (%s), %d job dirs (%s), %d blobs (%s)",
			m.opts.NodeName, r.Slots, fmtGiB(r.SlotsFreed), r.JobOuts, fmtGiB(r.JobOutsFreed), r.JobDirs, fmtGiB(r.JobDirsFreed), r.Blobs, fmtGiB(r.BlobsFreed))
	}
	return r
}

// trimSlotsNow removes (dry: counts) the idle slots on the host disk and,
// where the container runtime keeps them in the kran-slots volume, in it.
func (m *manager) trimSlotsNow(ctx context.Context, dry bool, r *proto.TrimResult) {
	const all = int64(1) << 60
	cut := m.pool.now().Add(-slotReclaimMinIdle)
	hostSpace := func() (int64, error) {
		free, _, err := diskSpace(m.l.slotsDir())
		return free, err
	}
	if dry {
		r.Slots = m.pool.idleCount(locHost, cut, m.slotStuck)
	} else {
		n, freed := m.trimIdleSlotsMax(ctx, locHost, hostSpace, all, trimSlotsMax)
		r.Slots, r.SlotsFreed = r.Slots+n, r.SlotsFreed+freed
	}
	if !m.useVolume() {
		return
	}
	dk, _ := m.docker()
	if dk == nil {
		r.Notes = append(r.Notes, "the container runtime is not reachable: the workspaces in its volume were left")
		return
	}
	if dry {
		r.Slots += m.pool.idleCount(locVolume, cut, m.slotStuck)
		return
	}
	n, freed := m.trimIdleSlotsMax(ctx, locVolume, func() (int64, error) {
		free, total, err := m.volumeDiskSpace(ctx, dk)
		if err == nil {
			m.setDockerDisk(free, total)
		}
		return free, err
	}, all, trimSlotsMax)
	r.Slots, r.SlotsFreed = r.Slots+n, r.SlotsFreed+freed
}
