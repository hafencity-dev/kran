package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// A job placed on another node that waits for one of the origin's scan
// slots is placed: it reads `syncing`, its caller has had the `decision`,
// and it names nothing it waits for (no `wait_for`), while its room stays
// booked on the node (SPEC §6.7). A placement that booked nothing until a
// slot was free (fbe065e, reverted in f388524) left such a job `queued`
// with a `wait_for` and no decision, which callers that read a waiting
// job's state took worse than the booking it saved; this test is red if
// that comes back. More jobs than scan slots (workspace.ScanSlots, 2) are
// placed at once, each on a tree of its own, and every scan waits.
func TestAJobWaitingForAScanSlotIsPlacedAndSyncing(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.real, b.real = true, true
	gate := make(chan struct{})
	a.scanner.mu.Lock()
	a.scanner.scanGate = gate
	a.scanner.mu.Unlock()
	b.start()
	a.start()
	waitFor(t, 10*time.Second, "b online in a's real scheduler", func() bool {
		for _, n := range a.daemon().State().Nodes {
			if n.Info.Name == "b" && n.Status == proto.NodeOnline && n.Info.CPUs > 0 {
				return true
			}
		}
		return false
	})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	const jobs = workspace.ScanSlots + 1 // one more than the scan slots
	results := make([]*cliResult, jobs)
	for i := range results {
		ws := workspaceDir(t, map[string]string{"f": "x"})
		spec := shSpec(ws, "cat f")
		spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
		spec.Req.CPUs, spec.Req.Mem = 1, 256<<20
		results[i] = &cliResult{}
		go runCLIInto(ctx, a.sock(), spec, cliOpts{}, results[i])
	}
	// Bounded poll, not a timing assertion: the jobs' records are read
	// until all three sync, and on the bound each one's state is named.
	var last []string
	settled := func() bool {
		last = last[:0]
		ok := true
		for _, r := range results {
			r.mu.Lock()
			id, decided := r.jobID, len(r.decisions) > 0
			r.mu.Unlock()
			j, _ := a.daemon().jobs.find(id)
			last = append(last, fmt.Sprintf("%s %s wait_for=%q decision=%v", id, j.State, j.WaitFor, decided))
			if id == "" || !decided || j.State != proto.JobSyncing {
				ok = false
			}
		}
		return ok
	}
	for end := time.Now().Add(15 * time.Second); !settled(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("while their scans wait for a slot, every job should be placed and syncing with its decision and no wait_for; read: %s", strings.Join(last, "; "))
		}
	}
	for _, r := range results {
		r.mu.Lock()
		id, d := r.jobID, r.decisions[0]
		r.mu.Unlock()
		j, _ := a.daemon().jobs.find(id)
		if j.WaitFor != "" {
			t.Errorf("job %s waits for %q while its scan waits for a slot, want no wait_for", id, j.WaitFor)
		}
		if d.Node != "b" {
			t.Errorf("job %s: decision for %q, want b", id, d.Node)
		}
	}
	var booked float64 // what a's view of b gives no longer for the three
	for _, n := range a.daemon().State().Nodes {
		if n.Info.Name == "b" {
			booked = n.Capacity.CPUs - n.Free.CPUs
		}
	}
	if booked < jobs { // each asks 1 CPU
		t.Errorf("a books %g CPUs on b while the jobs' scans wait, want %d, one per job", booked, jobs)
	}
	close(gate)
	for _, r := range results {
		waitFor(t, 15*time.Second, "the job ends", func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.exit != nil
		})
		if r.exit.Code != 0 || r.exit.Node != "b" {
			t.Errorf("exit %+v, want 0 on b", r.exit)
		}
	}
}
