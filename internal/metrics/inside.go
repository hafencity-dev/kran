package metrics

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// readInside reads the memory figures of the runtime's own kernel
// (SPEC §6.2): /proc/meminfo as a container sees it, which is the kernel
// the engine runs on. It runs in the node's own long-lived helper
// container and starts nothing: without the helper the read fails, there
// is no reading, and the scheduler keeps the host as the gate for jobs in
// this runtime.
//
// The read keeps its interval when the node is overloaded, unlike the
// other probes that fork a helper: a reading counts for
// proto.RuntimeInsideFresh against the host sample it travels with, so a
// read paced down to every 30 s would count half the time and the node
// would switch between two admission rules. It is one short exec; a read
// that fails (a timeout on a node too loaded to answer) backs off like any
// probe, and the log says the runtime is no longer measured.
func (d *dockerProbe) readInside(ctx context.Context, info DockerInfo, now time.Time) {
	helper := d.p.opts.RuntimeHelper
	if helper == "" {
		return
	}
	if !d.insideGate.allow(now, false) {
		return
	}
	// What the host holds for the VM first, then the VM's own figures: a
	// page the VM touches in between shows as used inside and not yet as
	// held, which the check below takes for a reading of another VM, never
	// as room.
	held := d.readVMHeld(ctx, info.Endpoint, now)
	out, err := d.p.run(ctx, 5*time.Second, info.Binary, hostArgs(info.Host, "exec", helper, "cat", "/proc/meminfo")...)
	if ctx.Err() != nil {
		return
	}
	d.insideGate.done(now, err == nil)
	if err != nil {
		msg := firstLine(err.Error())
		if strings.Contains(msg, "No such container") || strings.Contains(msg, "is not running") {
			d.insideVerdict(nil, "its helper container "+helper+" is not running (kran starts it with the first container job whose workspace it syncs into the runtime)")
			return
		}
		d.insideVerdict(nil, "reading /proc/meminfo in "+helper+" failed: "+msg)
		return
	}
	mi := parseMeminfo(string(out))
	total := mi["MemTotal"]
	avail, okA := mi["MemAvailable"]
	free, okF := mi["MemFree"]
	switch {
	case total <= 0 || !okA || !okF:
		d.insideVerdict(nil, "/proc/meminfo in "+helper+" lacks MemTotal, MemAvailable or MemFree")
	case total != info.MemTotal:
		// Another kernel than the engine's, or a filtered /proc: it says
		// nothing about the memory the engine's containers get.
		d.insideVerdict(nil, fmt.Sprintf("%s sees %d bytes of memory, the engine reports %d: not the same kernel", helper, total, info.MemTotal))
	default:
		held = checkVMHeld(held, total, free)
		diskFree, diskTotal, diskAt := d.readInsideDisk(ctx, info, helper, now)
		d.insideVerdict(&proto.RuntimeInside{Time: now.UTC(), MemTotal: total, MemAvailable: avail, MemFree: free,
			VMTouched: held.touched, VMCompressed: held.compressed, VMWhy: held.why, VMReturnsFree: held.returns,
			FileCache: max(0, mi["Active(file)"]) + max(0, mi["Inactive(file)"]), SwapTotal: max(0, mi["SwapTotal"]),
			DiskFree: diskFree, DiskTotal: diskTotal, DiskReadAt: diskAt.UTC()}, "")
		if held.why != "" {
			d.p.logOnce("vm-held:"+held.kind, "metrics: what this machine holds for its container runtime's VM is not measured: %s; all free memory inside the VM counts as new to the machine", held.why)
		}
	}
}

// insideVerdict stores the outcome of a read. A reading replaces the last
// one; without one the last reading stands until it is too old
// (insidePublished says so then). While no reading counts, a new reason
// is logged once.
func (d *dockerProbe) insideVerdict(in *proto.RuntimeInside, why string) {
	d.mu.Lock()
	if in != nil {
		d.inside = in
	}
	d.insideWhy = why
	say := in == nil && !d.insidePub && d.insideSaid != why
	if say {
		d.insideSaid = why
	}
	d.mu.Unlock()
	if say {
		d.p.logf("metrics: container runtime not measured from inside: %s; a job in it must also fit this machine's free memory", why)
	}
}

// insidePublished records whether the sample taken at carries a reading
// and returns the line to log when that changed, once each way: when a
// reading counts (again), and when the last one stops counting, with why.
// Callers hold d.mu and log after releasing it.
func (d *dockerProbe) insidePublished(in *proto.RuntimeInside, at time.Time) string {
	pub := in != nil
	if pub == d.insidePub {
		return ""
	}
	d.insidePub = pub
	if pub {
		d.insideSaid = ""
		return fmt.Sprintf("metrics: container runtime measured from inside: %d of %d MiB free, %d MiB available; a job in it is admitted by the room there",
			in.MemFree>>20, in.MemTotal>>20, in.MemAvailable>>20)
	}
	why := d.insideWhy
	if d.inside != nil {
		old := fmt.Sprintf("its last reading is %s old (it counts for %s)", at.Sub(d.inside.Time).Round(time.Second), proto.RuntimeInsideFresh)
		if why == "" {
			why = old
		} else {
			why = old + ": " + why
		}
	}
	d.insideSaid = d.insideWhy
	return fmt.Sprintf("metrics: container runtime no longer measured from inside: %s; a job in it must also fit this machine's free memory", why)
}

// readInsideDisk is the runtime's own disk under the job workspaces
// (/kran/slots in the helper, a VM's disk and not the host's), read at
// most every proto.RuntimeDiskEvery; between reads, and after a read that
// fails, the last good figures stand for up to three intervals, then 0
// (not read). On 2026-11-26 a job on macbook-temp ended "no space left on
// device" with its krunkit VM's 160-GiB disk full while the Mac had 450
// GiB free: the scheduler only knew the Mac's disk (SPEC §6.3).
func (d *dockerProbe) readInsideDisk(ctx context.Context, info DockerInfo, helper string, now time.Time) (free, total int64, readAt time.Time) {
	d.mu.Lock()
	due := now.Sub(d.diskReadAt) >= proto.RuntimeDiskEvery
	free, total, at := d.diskFree, d.diskTotal, d.diskAt
	d.mu.Unlock()
	if due {
		d.mu.Lock()
		d.diskReadAt = now
		d.mu.Unlock()
		out, err := d.p.run(ctx, 5*time.Second, info.Binary, hostArgs(info.Host, "exec", helper, "df", "-B1", "--output=avail,size", "/kran/slots")...)
		if err == nil {
			if f, t, perr := parseDFAvailSize(string(out)); perr == nil && t > 0 {
				d.mu.Lock()
				d.diskFree, d.diskTotal, d.diskAt = f, t, now
				d.mu.Unlock()
				return f, t, now
			}
		} else if ctx.Err() == nil {
			d.p.logOnce("inside-disk", "metrics: the container runtime's own disk is not read (df in %s: %s); only this machine's disk gates its jobs", helper, firstLine(err.Error()))
		}
	}
	if at.IsZero() || now.Sub(at) > 3*proto.RuntimeDiskEvery {
		return 0, 0, time.Time{}
	}
	return free, total, at
}
