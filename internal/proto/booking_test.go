package proto

import (
	"strings"
	"testing"
	"time"
)

func TestBookingSummary(t *testing.T) {
	n := NodeState{Info: NodeInfo{Name: "laptop"}, Allocated: Resources{CPUs: 6, Mem: 12 << 30}}
	if s := n.BookingSummary(); s != "" {
		t.Errorf("an older node: %q", s)
	}
	n.InUse = &Resources{CPUs: 1.2, Mem: 3 << 30}
	if s, want := n.BookingSummary(), "booked 6 cpus, 12.0 GiB · using 1.2 cpus, 3.0 GiB"; s != want {
		t.Errorf("%q, want %q", s, want)
	}
	// A node that lends says what was asked for beside the bookings.
	n.Booked = &Resources{CPUs: 6, Mem: 12 << 30}
	if s, want := n.BookingSummary(), "booked 6 cpus, 12.0 GiB · using 1.2 cpus, 3.0 GiB"; s != want {
		t.Errorf("nothing lent: %q, want %q", s, want)
	}
	n.Booked = &Resources{CPUs: 2, Mem: 5 << 30}
	if s, want := n.BookingSummary(), "asked 6 cpus, 12.0 GiB · booked 2 cpus, 5.0 GiB · using 1.2 cpus, 3.0 GiB"; s != want {
		t.Errorf("lending: %q, want %q", s, want)
	}
	n.Allocated = Resources{}
	if s := n.BookingSummary(); s != "" {
		t.Errorf("nothing booked: %q", s)
	}
}

// A node whose jobs asked for more CPUs than kran may use there says so in
// one line, with what they use of its cores (SPEC §6.3); at or below its
// cores, or from a node that does not say what its jobs use, nothing.
func TestOversubscribedWords(t *testing.T) {
	for _, tc := range []struct {
		name  string
		asked float64
		inUse *Resources
		want  string
	}{
		{"above its cores", 30, &Resources{CPUs: 4.25}, "oversubscribed: jobs asked for 30, use 4.2 of 22 cores"},
		{"busy above its cores", 44.5, &Resources{CPUs: 25}, "oversubscribed: jobs asked for 44.5, use 25 of 22 cores"},
		{"at its cores", 22, &Resources{CPUs: 4}, ""},
		{"below", 21, &Resources{CPUs: 3.6}, ""},
		{"older node", 30, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := NodeState{Capacity: Resources{CPUs: 22, Mem: 60 << 30}, Allocated: Resources{CPUs: tc.asked, Mem: 40 << 30}, InUse: tc.inUse,
				Booked: &Resources{CPUs: 9, Mem: 12 << 30}}
			if got := n.OversubscribedWords(); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
			if sum := n.BookingSummary(); tc.want != "" && !strings.HasSuffix(sum, " · "+tc.want) {
				t.Fatalf("the booking line does not end with it: %q", sum)
			}
		})
	}
}

func TestReserveSummary(t *testing.T) {
	n := NodeState{Info: NodeInfo{Name: "laptop"}, Reserve: Resources{CPUs: 2, Mem: 8 << 30}}
	if s := n.ReserveSummary(); s != "keeps 2 cpus, 8.0 GiB free" {
		t.Errorf("%q", s)
	}
	n.ReserveBy, n.ReserveAt = "desktop", time.Date(2026, 11, 19, 14, 3, 0, 0, time.Local)
	if s := n.ReserveSummary(); s != "keeps 2 cpus, 8.0 GiB free (set from desktop at Nov 19 14:03; kran reserve laptop --clear)" {
		t.Errorf("%q", s)
	}
}

// A job booked below its flag keeps the limits its flag gives (SPEC §6.6).
func TestLimitsFor(t *testing.T) {
	r := Requirements{CPUs: 8, Mem: 12 << 30}
	if got := r.LimitsFor(Resources{CPUs: 2, Mem: 3 << 30}); got != (Resources{CPUs: 8, Mem: 12 << 30}) {
		t.Errorf("flag above the booking: %+v", got)
	}
	if got := (Requirements{}).LimitsFor(Resources{CPUs: 2, Mem: 3 << 30}); got != (Resources{CPUs: 2, Mem: 3 << 30}) {
		t.Errorf("no flag: %+v", got)
	}
}

func TestJobBookingWords(t *testing.T) {
	j := Job{Spec: JobSpec{Req: Requirements{CPUs: 8, Mem: 12 << 30}}, Estimate: Estimate{CPUs: 2, Mem: 3 << 30}}
	if s := j.BookingWords(); s != "" {
		t.Errorf("not placed: %q", s)
	}
	j.Alloc = Resources{CPUs: 2, Mem: 3 << 30}
	j.Live = &Resources{CPUs: 0.5, Mem: 1 << 30}
	if s, want := j.BookingWords(), "asked 8 cpus, 12.0 GiB · booked 2 cpus, 3.0 GiB · using 0.5 cpus, 1.0 GiB"; s != want {
		t.Errorf("%q, want %q", s, want)
	}
	// Lending: the booking now, below the alloc.
	j.Booked = &Resources{CPUs: 1, Mem: 2 << 30}
	if s, want := j.BookingWords(), "asked 8 cpus, 12.0 GiB · booked 1 cpus, 2.0 GiB · using 0.5 cpus, 1.0 GiB"; s != want {
		t.Errorf("%q, want %q", s, want)
	}
}
