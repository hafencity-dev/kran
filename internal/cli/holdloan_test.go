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
