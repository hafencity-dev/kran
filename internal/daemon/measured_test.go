package daemon

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Measure, do not declare (SPEC §6.6, §6.8): a job booked at its measured
// 3 GiB under --mem 12G runs under the cap the flag gives (24 GiB, at most
// what is available), never one derived from the booking; without a flag
// the booking is the base, as before.
func TestCapComesFromTheFlagNotTheBooking(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	a.prober.mu.Lock()
	a.prober.m.MemAvailable = 40 << 30
	a.prober.mu.Unlock()
	e := &jobEntry{d: d, id: "j"}
	e.job.Spec.Req = proto.Requirements{CPUs: 8, Mem: 12 << 30}
	env := d.localEnvelope(e, scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: proto.Resources{CPUs: 2, Mem: 3 << 30}})
	if env.MemMax != 24<<30 || env.CPUs != 8 {
		t.Fatalf("cap %d GiB, CPUs %g; want 24 GiB from --mem 12G and 8 CPUs from --cpus 8", env.MemMax>>30, env.CPUs)
	}
	e2 := &jobEntry{d: d, id: "k"}
	env = d.localEnvelope(e2, scheduler.Placement{JobID: "k", Node: "a", Local: true, Alloc: proto.Resources{CPUs: 2, Mem: 3 << 30}})
	if env.CPUs != 2 {
		t.Fatalf("no flag: CPUs %g, want the booking's 2", env.CPUs)
	}
}

// A node says it books by measurement, across the link (SPEC §6.6).
func TestMeasuredBookingTravels(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.start()
	a.start()
	waitFor(t, 10e9, "b says it books by measurement", func() bool {
		ns := viewOf(a, "b")
		return ns.Status == proto.NodeOnline && ns.MeasuredBooking
	})
}
