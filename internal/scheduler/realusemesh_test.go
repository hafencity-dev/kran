package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The shape of 2026-11-26 (SPEC §6.3): mariuspc, 57 GiB with an 8-GiB
// reserve (49 GiB kran may book, mem_asks 1.5), runs five jobs that asked
// 9.8 GiB each, 49 GiB together, and use 4.4 GiB each, 22 GiB together,
// while jobs of 8 GiB that may be started again wait. Booked by their asks
// (memory not lent: real_use_booking off and lend = ["cpus"]) none of them
// starts; booked by real use (the default now) they start until the
// machine's real memory, its reserve and the ask bound say stop, and what
// the machine then holds stays within it.
func TestRealUseBookingAdmitsMoreWithinTheMachine(t *testing.T) {
	const running = 5
	ask, use, waitAsk := fgib(9.8), fgib(4.4), int64(8*gib)
	for _, tc := range []struct {
		name  string
		lends []string
	}{{"by ask", []string{proto.LendCPUs}}, {"by real use", []string{proto.LendCPUs, proto.LendMem}}} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			var placedAsk int64 // memory of the waiting jobs placed so far, not read yet
			avail := int64(57 * gib)
			node := func(now time.Time) proto.NodeState {
				n := lender(now)
				n.Info.Name, n.Info.CPUs, n.Info.PerfCPUs, n.Info.MemTotal = "there", 24, 24, 57*gib
				n.Info.Runtimes[0].CPUs, n.Info.Runtimes[0].Mem = 24, 57*gib
				n.Reserve = proto.Resources{CPUs: 2, Mem: 8 * gib}
				n.AskLimit = &proto.Resources{CPUs: 44, Mem: 49*gib + 49*gib/2}
				n.Lends = tc.lends
				n.Metrics.MemAvailable = avail
				return n
			}
			s := schedAt(t, clk, "here", smallOrigin(t0), node(t0))
			ids := []string{"r1", "r2", "r3", "r4", "r5"}
			for _, id := range ids {
				placed(t, s.Submit(newJob(id, "x", 2, ask, 3600, onNode("there"), rerunnable())))
			}
			// Once they run, what the five use is gone from it too.
			avail = 57*gib - running*use
			for d := time.Duration(0); d <= lendWarmup+10*time.Second; d += 2 * time.Second {
				clk.Advance(2 * time.Second)
				for _, id := range ids {
					s.UpdateJobUsage(id, proto.Resources{CPUs: 1.5, Mem: use})
				}
				s.UpdateNode(node(clk.Now()))
				s.UpdateNode(smallOrigin(clk.Now()))
			}
			started := 0
			for i := 0; i < 6; i++ {
				tk := s.Submit(newJob("w"+string(rune('a'+i)), "y", 2, waitAsk, 600, onNode("there"), rerunnable()))
				if placedOrNot(tk) {
					started++
					placedAsk += waitAsk
				}
			}
			t.Logf("%s: %d of 6 waiting jobs of 8 GiB started beside five jobs asking 49 GiB and using 22", tc.name, started)
			n := node(clk.Now())
			switch tc.name {
			case "by ask":
				if started != 0 {
					t.Fatalf("by ask %d jobs started on a machine whose 49 GiB are all asked for", started)
				}
			default:
				if started < 2 {
					t.Fatalf("by real use only %d jobs started", started)
				}
				// What the machine holds once every placed job is at its ask
				// (the new ones have not been read): within its available
				// memory less its reserve, and the asks within the bound.
				if placedAsk > n.Metrics.MemAvailable-n.Reserve.Mem {
					t.Fatalf("placed %s beside the five jobs, more than the %s the machine has above its reserve", fmtBytes(placedAsk), fmtBytes(n.Metrics.MemAvailable-n.Reserve.Mem))
				}
				if asks := running*ask + placedAsk; asks > n.AskLimit.Mem {
					t.Fatalf("the jobs asked for %s, above the bound %s", fmtBytes(asks), fmtBytes(n.AskLimit.Mem))
				}
			}
		})
	}
}

// placedOrNot reports whether the ticket was placed at once.
func placedOrNot(tk Ticket) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := tk.Wait(ctx)
	return err == nil
}
