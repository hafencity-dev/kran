package metrics

import (
	"context"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// readInside reads the memory figures of the runtime's own kernel
// (SPEC §6.2): /proc/meminfo as a container sees it, which is the kernel
// the engine runs on. It runs in the node's own long-lived helper
// container and starts nothing: without the helper there is no reading,
// and the scheduler keeps the host as the gate for jobs in this runtime.
func (d *dockerProbe) readInside(ctx context.Context, info DockerInfo, now time.Time, stressed bool) {
	helper := d.p.opts.RuntimeHelper
	if helper == "" {
		return
	}
	d.mu.Lock()
	listed := !d.statsAt.IsZero() && now.Sub(d.statsAt) <= dockerStatsFresh
	_, running := d.byName[helper]
	d.mu.Unlock()
	if !listed {
		return // which containers run is not known right now
	}
	if !running {
		d.insideVerdict(nil, "its helper container "+helper+" is not running (the first container job starts it)")
		return
	}
	if !d.insideGate.allow(now, stressed) {
		return
	}
	out, err := d.p.run(ctx, 5*time.Second, info.Binary, hostArgs(info.Host, "exec", helper, "cat", "/proc/meminfo")...)
	if ctx.Err() != nil {
		return
	}
	d.insideGate.done(now, err == nil)
	if err != nil {
		d.insideVerdict(nil, "reading /proc/meminfo in "+helper+" failed: "+firstLine(err.Error()))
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
		d.insideVerdict(&proto.RuntimeInside{Time: now.UTC(), MemTotal: total, MemAvailable: avail, MemFree: free}, "")
	}
}

// insideVerdict stores a reading (nil: none; the last one stands until it
// is too old) and logs when the verdict changes.
func (d *dockerProbe) insideVerdict(in *proto.RuntimeInside, why string) {
	state := why
	if in != nil {
		state = "ok"
	}
	d.mu.Lock()
	if in != nil {
		d.inside = in
	}
	changed := d.insideState != state
	d.insideState = state
	d.mu.Unlock()
	if !changed {
		return
	}
	if in != nil {
		d.p.logf("metrics: container runtime measured from inside: %d of %d MiB free, %d MiB available; a job in it is admitted by the room there",
			in.MemFree>>20, in.MemTotal>>20, in.MemAvailable>>20)
		return
	}
	d.p.logf("metrics: container runtime not measured from inside: %s; a job in it must also fit this machine's free memory", why)
}
