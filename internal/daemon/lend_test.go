package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// Bookings follow use (SPEC §6.3): a node says what it lends, the most its
// jobs may ask for together, and what they book and use, in its own state
// and across the link, so every scheduler lends on it (or not) by the
// node's own setting.
func TestLendsTravelInStatus(t *testing.T) {
	none, both := []string{}, []string{proto.LendCPUs, proto.LendMem}
	for _, tc := range []struct {
		name string
		cfg  *[]string
		want []string
	}{{"default", nil, []string{proto.LendCPUs}}, {"cpus and mem", &both, both}, {"nothing", &none, nil}} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCluster(t, "a", "b")
			a, b := c.nodes["a"], c.nodes["b"]
			b.cfg.Accept.Lend = tc.cfg
			b.start()
			a.start()
			var ns proto.NodeState
			waitFor(t, 10*time.Second, "b's lend list at a", func() bool {
				ns = viewOf(a, "b")
				return ns.Status == proto.NodeOnline && ns.AskLimit != nil
			})
			check := func(who string, n proto.NodeState) {
				t.Helper()
				if !sameLends(n.Lends, tc.want) || n.Booked == nil || n.InUse == nil || n.AskLimit == nil {
					t.Fatalf("%s: lends %q booked %v in_use %v ask_limit %v, want %q and the figures", who, n.Lends, n.Booked, n.InUse, n.AskLimit, tc.want)
				}
				capacity := n.Capacity
				if n.AskLimit.CPUs != 2*capacity.CPUs || n.AskLimit.Mem != int64(1.25*float64(capacity.Mem)) {
					t.Fatalf("%s: ask limit %+v for capacity %+v, want 2 × CPUs and 1.25 × memory", who, *n.AskLimit, capacity)
				}
			}
			check("b at a", ns)
			check("b's own view", viewOf(b, "b"))
		})
	}
}

func sameLends(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// A job's memory cap comes from its ask (the placement's alloc, which
// lending never changes) and the memory measured when it starts, never
// from a booking or the scheduler's free figure, which counts lent room
// (SPEC §6.3, §6.8). Two jobs placed into lent room are each capped by
// what the machine really has then, not by what lending made look free.
func TestCapFromAskAndMeasuredMemory(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	ask := proto.Resources{CPUs: 2, Mem: 10 << 30}
	for _, tc := range []struct {
		name     string
		explicit bool
		avail    int64
		want     int64
	}{
		// --mem 10G: twice the ask, at most what is available.
		{"--mem, little available", true, 12 << 30, 12 << 30},
		{"--mem, much available", true, 40 << 30, 20 << 30},
		// The default cap (no kran.slice here): twice the estimate, at
		// least 8 GiB, at most what is available, never below the ask.
		{"estimate, little available", false, 12 << 30, 12 << 30},
		{"estimate, less than the ask available", false, 6 << 30, 10 << 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a.prober.mu.Lock()
			a.prober.m.MemAvailable = tc.avail
			a.prober.mu.Unlock()
			e := &jobEntry{d: d, id: "j"}
			if tc.explicit {
				e.job.Spec.Req.Mem = ask.Mem
			}
			env := d.localEnvelope(e, scheduler.Placement{JobID: "j", Node: "a", Local: true, Alloc: ask})
			if env.MemMax != tc.want {
				t.Fatalf("cap %d GiB, want %d GiB (ask %d GiB, %d GiB measured available)",
					env.MemMax>>30, tc.want>>30, ask.Mem>>30, tc.avail>>30)
			}
		})
	}
}

// TestGuestLendingFactsReachTheTargetAndSurviveARestart (SPEC §6.3, review
// P2): a guest job's --firm and its Docker-socket choice reach the target's
// admission, are kept in the record of its started jobs, and are the
// target's again after its daemon restarted while the job ran, so a
// restored firm job never lends there.
func TestGuestLendingFactsReachTheTargetAndSurviveARestart(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo x; sleep 3; echo y")
	spec.Req.Node, spec.Req.Firm, spec.Req.NoDocker = "b", true, true
	facts := func(j *tjob) bool {
		return j != nil && j.Firm && j.NoDocker && j.Node == "b" && j.asJob().Spec.Req.Firm
	}
	guest := func() *tjob {
		tg := b.daemon().target
		tg.mu.Lock()
		defer tg.mu.Unlock()
		for _, j := range tg.jobs {
			return j
		}
		return nil
	}
	var once sync.Once
	checked := make(chan string, 1)
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft != proto.FrameStdout {
				return nil
			}
			once.Do(func() {
				go func() {
					why := ""
					defer func() { checked <- why }()
					if j := guest(); !facts(j) {
						why = fmt.Sprintf("at admission: %+v", j)
						return
					}
					var recs map[string]tjobRecord
					waitFor(t, 5*time.Second, "the record of b's started jobs", func() bool {
						v, ok, _ := b.store.Get(context.Background(), targetJobsKey)
						recs = nil
						return ok && json.Unmarshal([]byte(v), &recs) == nil && len(recs) == 1
					})
					for _, r := range recs {
						if !r.Firm || !r.NoDocker || r.Node != "b" {
							why = fmt.Sprintf("record: %+v", r)
							return
						}
					}
					b.stop()
					b.start()
					if j := guest(); !facts(j) {
						why = fmt.Sprintf("after b's restart: %+v", j)
					}
				}()
			})
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if why := <-checked; why != "" {
		t.Fatal(why)
	}
	if res.exit == nil || res.exit.Code != 0 {
		t.Fatalf("exit %+v", res.exit)
	}
}
