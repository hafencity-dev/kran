package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status says per machine how much of its held room is lent and to
// how many jobs, or why it lends none, and how many loans it ended for its
// class today, beside the memory evictions (SPEC §6.12).
func TestStatusShowsHoldLoans(t *testing.T) {
	gib := int64(1) << 30
	hold := &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 16, Mem: 24 * gib, For: []string{"class=ci"}, Lend: &proto.HoldLend{MaxRun: 600, Quiet: 180}}}
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, AcceptRule: hold, EvictedToday: 1,
			HoldLoans: &proto.HoldLoans{Open: true, EvictedToday: 2, Jobs: []proto.HoldLoan{
				{Job: "x", Booked: proto.Resources{CPUs: 4, Mem: 8 * gib}},
				{Job: "y", Booked: proto.Resources{CPUs: 6, Mem: 8 * gib}, Ending: time.Now()},
			}}},
		{Info: proto.NodeInfo{Name: "quiet"}, Status: proto.NodeOnline, AcceptRule: hold,
			HoldLoans: &proto.HoldLoans{Why: "a job of the class runs here"}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	got := out.String()
	for _, want := range []string{
		"10 cpus, 16.0 GiB of the held room lent to 2 jobs that may be started again (ended when the class needs it)",
		"1 of them being ended for the class",
		"2 jobs ended for the held class today",
		"1 job ended for lent memory today",
		"held room not lent: a job of the class runs here",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("status lacks %q:\n%s", want, got)
		}
	}
}

// Beside a running job of the class, kran status says what a new loan may
// still take of the held room and what it keeps for one more job of the
// class, with the setting that decides it (SPEC §6.12).
func TestStatusShowsWhatIsLentBesideTheClass(t *testing.T) {
	gib := int64(1) << 30
	for _, tc := range []struct {
		b    proto.HoldBeside
		want string
	}{
		{proto.HoldBeside{Room: proto.Resources{CPUs: 6.8, Mem: 11 * gib}, ClassAtOnce: 1},
			"beside the class's running job it lends 6.8 cpus, 11.0 GiB more of the held room, keeping none for a second one (class_at_once = 1: a second ends loans as the first does)"},
		{proto.HoldBeside{Kept: proto.Resources{CPUs: 8, Mem: 12 * gib}, ClassAtOnce: 2},
			"beside the class's running job it lends 0 cpus, 0 B more of the held room and keeps 8 cpus, 12.0 GiB for one more job of the class (class_at_once = 2)"},
	} {
		b := tc.b
		got := holdLoanWords(proto.NodeState{HoldLoans: &proto.HoldLoans{Open: true, Beside: &b}})
		if got != tc.want {
			t.Fatalf("got  %q\nwant %q", got, tc.want)
		}
	}
}

// A final loan (SPEC §6.12) is named apart from the loans the class ends:
// a job of the class waits for it, until its estimated end.
func TestStatusShowsAFinalLoan(t *testing.T) {
	gib := int64(1) << 30
	hold := &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 16, Mem: 24 * gib, For: []string{"class=ci"}, Lend: &proto.HoldLend{MaxRun: 600, Quiet: 180}}}
	until := time.Date(2026, 12, 5, 21, 4, 5, 0, time.UTC)
	st := &proto.State{Self: "here", Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "here"}, Self: true, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "box"}, Status: proto.NodeOnline, AcceptRule: hold,
			HoldLoans: &proto.HoldLoans{Open: true, Final: []proto.HoldLoan{{Job: "w", Booked: proto.Resources{CPUs: 6, Mem: 12 * gib}, Until: until}}}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	want := "job w on a final loan of the held room (ended there 2 times for the class before; not ended again, estimated to end at 21:04:05Z)"
	if got := out.String(); !strings.Contains(got, want) {
		t.Fatalf("status lacks %q:\n%s", want, got)
	}
}
