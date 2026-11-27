package daemon

import (
	"os"
	"path/filepath"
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
	for _, on := range []bool{true, false} {
		c := newCluster(t, "a", "b")
		a, b := c.nodes["a"], c.nodes["b"]
		if !on {
			// accept.measured_booking = false (review round 2 M3).
			b.cfg.Accept.MeasuredBooking = &on
		}
		b.start()
		a.start()
		waitFor(t, 10e9, "b's status at a", func() bool { return viewOf(a, "b").Status == proto.NodeOnline })
		if got := viewOf(a, "b").MeasuredBooking; got != on {
			t.Fatalf("measured_booking %v: b says %v at a", on, got)
		}
		if got := viewOf(b, "b").MeasuredBooking; got != on {
			t.Fatalf("measured_booking %v: b's own view says %v", on, got)
		}
	}
}

// accept.measured_booking is read from config.toml: absent is on, false is
// off (review round 2 M3).
func TestMeasuredBookingFromTheConfigFile(t *testing.T) {
	for body, want := range map[string]bool{"": true, "measured_booking = true\n": true, "measured_booking = false\n": false} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"box\"\n[accept]\n"+body), 0o600)
		c, err := loadNodeConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Accept.measuredBooking(); got != want {
			t.Errorf("%q: measured booking %v, want %v", body, got, want)
		}
	}
}

// A small origin-only job placed under the reserve (SPEC §6.3) runs beside
// kran.slice, first in the kill order, capped at what keeps the machine
// above half its reserve at its start and at proto.SmallHereCap, never
// below its ask; a --mem below that still caps it.
func TestUnderTheReserveCapKeepsHalfTheReserve(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	a.prober.mu.Lock()
	a.prober.m.MemAvailable = 31 << 30
	a.prober.mu.Unlock()
	half := d.reserve().Mem / 2
	e := &jobEntry{d: d, id: "j"}
	pl := scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: proto.Resources{CPUs: 1, Mem: 600 << 20}, UnderReserve: true}
	env := d.localEnvelope(e, pl)
	if !env.UnderReserve || env.Slice != "" || !env.Borrower || env.LendsMem || env.Kept || env.MemMax != proto.SmallHereCap {
		t.Fatalf("envelope %+v; want beside the slice, first in the kill order, capped at %d", env, proto.SmallHereCap)
	}
	a.prober.mu.Lock()
	a.prober.m.MemAvailable = half + 3<<30
	a.prober.mu.Unlock()
	if env := d.localEnvelope(e, pl); env.MemMax != 3<<30 {
		t.Fatalf("cap %d, want the 3 GiB above half the reserve", env.MemMax)
	}
	e.job.Spec.Req = proto.Requirements{Mem: 1 << 30}
	if env := d.localEnvelope(e, pl); env.MemMax != 2<<30 {
		t.Fatalf("--mem 1G: cap %d, want its 2 GiB", env.MemMax)
	}
	a.prober.mu.Lock()
	a.prober.m.MemAvailable = half // gone since its admission
	a.prober.mu.Unlock()
	e.job.Spec.Req = proto.Requirements{}
	if env := d.localEnvelope(e, pl); env.MemMax != 600<<20 {
		t.Fatalf("cap %d, want its ask", env.MemMax)
	}
}
