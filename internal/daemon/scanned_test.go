package daemon

import (
	"slices"
	"testing"
	"time"
)

// The daemon tells the scheduler when a placed job's tree is scanned, not
// before: until then the job holds its tree's turn at the scan slots.
func TestTheSchedulerIsToldWhenAScanIsDone(t *testing.T) {
	_, a, _ := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	gate, scanning := make(chan struct{}), make(chan struct{}, 1)
	a.scanner.mu.Lock()
	a.scanner.scanGate, a.scanner.scanned = gate, scanning
	a.scanner.mu.Unlock()
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	done := make(chan *cliResult, 1)
	go func() {
		res, _ := runCLI(ctx, a.sock(), shSpec(ws, "cat f"), cliOpts{})
		done <- res
	}()
	select {
	case <-scanning:
	case <-ctx.Done():
		t.Fatal("no scan")
	}
	if got := a.sched.scannedJobs(); len(got) != 0 {
		t.Fatalf("reported before the scan ended: %v", got)
	}
	close(gate)
	res := <-done
	if res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("%+v", res)
	}
	if got := a.sched.scannedJobs(); !slices.Equal(got, []string{res.jobID}) {
		t.Fatalf("reported %v, want %s", got, res.jobID)
	}
}
