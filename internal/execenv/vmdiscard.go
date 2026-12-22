package execenv

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Giving a Mac its disk back (SPEC §6.2, "returning a VM's disk"). The VM's
// disk is a file on the Mac that grows as the guest writes and shrinks only
// when the guest says which blocks it no longer uses. Nothing said so: the
// guest's weekly fstrim goes by /etc/fstab, and a colima data disk is not in
// it. Measured 2026-12-22 on three Macs: 109 GiB held for 42 GiB in use, 297
// for 95, 176 for 64; the first was below kran's floor (24 GiB free) and had taken no job for 14 hours,
// and got 65 GiB back in 23 seconds.
//
// kran asks the guest's kernel itself, from a container of its own like the
// memory return (vmreturn.go), never through a shell into the VM. It frees
// nothing that is in use: the kernel names only blocks no file holds.
const (
	// discardMinWaste: less than this held beyond what the guest uses is
	// left alone (its next jobs fill it again).
	discardMinWaste = 15 * gib
	// discardEvery spaces the runs; a host below the floor, whose VM takes
	// no job for it, is helped sooner. A run that gave less than
	// discardPoor back (a hypervisor that does not pass it on) is not
	// repeated for discardAfterPoor.
	discardEvery      = 6 * time.Hour
	discardEveryShort = 30 * time.Minute
	discardPoor       = 1 * gib
	discardAfterPoor  = 24 * time.Hour
	// discardWaitIdle: a run waits this long for a moment without a
	// container job, then it runs beside them.
	discardWaitIdle = 12 * time.Hour
	discardTimeout  = 3 * time.Minute
	// discardRetry: after a run that failed (no runner image yet, Docker
	// restarting).
	discardRetry = 10 * time.Minute
)

// discardState is the last run (hostTrimState.mu held).
type discardState struct {
	at       time.Time // the last run's start
	failed   bool      // it did not run
	returned int64     // what the Mac had more after it
	wanted   time.Time // since when a run waits for an idle moment
}

// discardDue says whether the VM's disk is to be given back now. held is
// what its files hold on the host, used what the guest uses of them.
func discardDue(d *discardState, held, used int64, short, idle bool, now time.Time) bool {
	if used <= 0 || held-used < discardMinWaste {
		d.wanted = time.Time{}
		return false
	}
	every := discardEvery
	if short {
		every = discardEveryShort
	}
	switch {
	case d.failed:
		every = discardRetry
	case !d.at.IsZero() && d.returned < discardPoor:
		every = discardAfterPoor
	}
	if !d.at.IsZero() && now.Sub(d.at) < every {
		return false
	}
	if d.wanted.IsZero() {
		d.wanted = now
	}
	return short || idle || now.Sub(d.wanted) >= discardWaitIdle
}

func (m *manager) vmDiscardName() string { return m.volume("discard") }

// vmDiscardArgs is the one-shot container: fstrim on the file system that
// holds kran's slots volume, which is the Docker disk. The kernel wants
// CAP_SYS_ADMIN for it, so the container has that one capability and
// nothing to use it on: no network, a read-only root, and as its only mount
// the volume, read-only.
func (m *manager) vmDiscardArgs() []string {
	return []string{"run", "--rm", "--name", m.vmDiscardName(), "--label", "kran.ns=" + m.ns, "--label", "kran.role=discard",
		"--pull=never", "--network", "none", "--user", "0:0", "--cap-drop", "ALL", "--cap-add", "SYS_ADMIN",
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "64m", "--pids-limit", "16",
		"--mount", "type=volume,src=" + m.volume("slots") + ",dst=" + ctrSlots + ",readonly",
		"--entrypoint", "/usr/sbin/fstrim", m.imageTag(), ctrSlots}
}

// discardVMDisk runs it.
func (m *manager) discardVMDisk(ctx context.Context) error {
	if f := m.tun.vmDiscard; f != nil {
		return f(ctx)
	}
	dk, reason := m.docker()
	if dk == nil {
		return fmt.Errorf("%w: %s", ErrRuntimeUnavailable, reason)
	}
	ctx, cancel := context.WithTimeout(ctx, discardTimeout)
	defer cancel()
	dk.run(ctx, nil, "rm", "--force", m.vmDiscardName()) // one left by a run cut short
	_, err := dk.run(ctx, nil, m.vmDiscardArgs()...)
	if err != nil && ctx.Err() != nil {
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 10*time.Second)
		dk.run(rmCtx, nil, "rm", "--force", m.vmDiscardName())
		rmCancel()
		return errors.Join(ctx.Err(), err)
	}
	return err
}

// returnVMDisk is the reaper's pass.
func (m *manager) returnVMDisk(ctx context.Context) {
	h := m.vmHostDisk()
	if h == nil || !m.vmLayout() && m.tun.vmDiscard == nil {
		return
	}
	now := m.now()
	if now.Before(m.opts.HostTrimOffUntil) || h.Allocated < discardMinWaste {
		return
	}
	dk, _ := m.docker()
	if dk == nil && m.tun.dockerDisk == nil {
		return
	}
	free, total, err := m.dockerDiskNow(ctx, dk)
	if err != nil || total <= 0 {
		return
	}
	m.ht.mu.Lock()
	due := discardDue(&m.ht.discard, h.Allocated, total-free, h.Short(), !m.containerJobsActive(), now)
	if due {
		m.ht.discard.at, m.ht.discard.wanted = now, time.Time{}
	}
	m.ht.mu.Unlock()
	if !due {
		return
	}
	file := h.Files[0]
	before, err := m.hostFreeOf(file)
	if err != nil {
		return
	}
	err = m.discardVMDisk(ctx)
	after, aerr := m.hostFreeOf(file)
	returned := int64(0)
	if aerr == nil {
		returned = max(0, after-before)
	}
	m.ht.mu.Lock()
	m.ht.discard.returned, m.ht.discard.failed = returned, err != nil
	m.ht.mu.Unlock()
	if err != nil {
		m.logf("disk: giving %s of the Linux VM's disk back to %s: %v", fmtGiB(h.Allocated-(total-free)), m.opts.NodeName, err)
		return
	}
	m.logf("disk: the Linux VM's disk held %s on %s for %s in use: gave %s back (free there: %s before, %s after)",
		fmtGiB(h.Allocated), m.opts.NodeName, fmtGiB(total-free), fmtGiB(returned), fmtGiB(before), fmtGiB(after))
}

// status adds the last run to the runtime's status.
func (d *discardState) status(r *proto.VMHostTrim) {
	if !d.at.IsZero() && !d.failed {
		r.Returned, r.ReturnedAt = d.returned, d.at.UTC()
	}
}
