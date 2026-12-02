package daemon

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

func startedOn(n *testNode) []string {
	n.exec.mu.Lock()
	defer n.exec.mu.Unlock()
	return append([]string(nil), n.exec.started...)
}

// The scheduler has chosen the peer for the job and the driver has not taken
// the placement: --if-queued cancels it, and the peer never receives a start
// (nor holds a reservation or a slot for it).
func TestCancelIfQueuedOfAJobChosenForAPeerNeverStartsItThere(t *testing.T) {
	_, a, b := twoNodes(t)
	reached, release := make(chan string, 1), make(chan struct{})
	hold := func(id string) {
		reached <- id
		<-release
	}
	a.daemon().testBeforeAccept.Store(&hold)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	done := runInBackground(a.sock(), shSpec(ws, "true"))
	var id string
	select {
	case id = <-reached:
	case <-time.After(waitCeiling):
		t.Fatal("the placement was never reached")
	}
	if p, ok := a.scheduler().Snapshot().Placements[id]; !ok || p.Node != "b" {
		t.Fatalf("the scheduler did not choose b: %+v", a.scheduler().Snapshot().Placements)
	}
	res, err := cancelIfQueuedVia(t, a.sock(), id)
	if err != nil || !res.Canceled {
		t.Fatalf("answer %+v err %v", res, err)
	}
	close(release)
	out := awaitOutcome(t, done)
	if out.exit == nil || out.exit.State != proto.JobCanceled || len(out.decisions) != 0 {
		t.Fatalf("exit %+v decisions %+v", out.exit, out.decisions)
	}
	waitFor(t, 2*time.Second, "the placement given back", func() bool { return a.scheduler().allocCount() == 0 })
	if s := startedOn(b); len(s) != 0 {
		t.Fatalf("the peer received a start: %v", s)
	}
	if b.exec.heldSlots() != 0 || len(b.daemon().target.status().Allocs) != 0 {
		t.Fatal("the peer holds something for the job")
	}
}

// A job whose start on the peer failed is queued again (the placement it had
// is gone): --if-queued cancels it then, and nothing starts anywhere else.
func TestCancelIfQueuedOfAJobQueuedAgainAfterAFailedStartOnAPeer(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.startErr = errors.New("docker is gone")
	b.exec.mu.Unlock()
	var calls atomic.Int32
	reached, release := make(chan string, 1), make(chan struct{})
	hold := func(id string) {
		if calls.Add(1) == 2 { // the second placement, after the start failed
			reached <- id
			<-release
		}
	}
	a.daemon().testBeforeAccept.Store(&hold)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	done := runInBackground(a.sock(), shSpec(ws, "true"))
	var id string
	select {
	case id = <-reached:
	case <-time.After(waitCeiling):
		t.Fatal("the job was not placed again")
	}
	if j := a.daemon().jobs.get(id).snapshot(); j.State != proto.JobQueued {
		t.Fatalf("state %s", j.State)
	}
	if n := len(startedOn(b)); n != 1 {
		t.Fatalf("b was asked to start %d times, want the one that failed", n)
	}
	res, err := cancelIfQueuedVia(t, a.sock(), id)
	if err != nil || !res.Canceled {
		t.Fatalf("answer %+v err %v", res, err)
	}
	close(release)
	out := awaitOutcome(t, done)
	if out.exit == nil || out.exit.State != proto.JobCanceled {
		t.Fatalf("exit %+v", out.exit)
	}
	if len(out.decisions) != 1 || out.decisions[0].Mode != "remote" {
		t.Fatalf("decisions %+v: the job ran after it was canceled", out.decisions)
	}
	if n := len(startedOn(b)); n != 1 {
		t.Fatalf("b started %d times", n)
	}
}

// A job already running on the peer is left alone and runs to its end there.
func TestCancelIfQueuedOfAJobRunningOnAPeerLeavesItAlone(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	var got proto.CancelResult
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ready; sleep 0.3"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && got.State == "" {
				waitFor(t, 3*time.Second, "the job runs", func() bool { return a.daemon().jobs.get(r.jobID).snapshot().State == proto.JobRunning })
				var err error
				got, err = cancelIfQueuedVia(t, a.sock(), r.jobID)
				return err
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Canceled || got.State != string(proto.JobRunning) {
		t.Fatalf("answer %+v", got)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.State != proto.JobSucceeded || res.exit.Node != "b" {
		t.Fatalf("exit %+v", res.exit)
	}
	if s := startedOn(b); len(s) != 1 || s[0] != res.jobID {
		t.Fatalf("b started %v", s)
	}
}
