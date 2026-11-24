package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// restoreWaitNodes is two nodes whose origin records its log.
func restoreWaitNodes(t *testing.T) (*testNode, *testNode, *logCapture) {
	logs := &logCapture{}
	_, a, b := twoNodesWith(t, func(a, b *testNode) { a.logs = logs })
	return a, b, logs
}

func stoppedNode(t *testing.T, n *testNode) {
	t.Helper()
	waitFor(t, 10*time.Second, "origin stopped", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.cancel == nil
	})
}

func jobState(a *testNode, id string) proto.JobState {
	j, err := a.store.GetJob(context.Background(), id)
	if err != nil {
		return ""
	}
	return j.State
}

// midWait is a moment inside the window between the short wait and the long
// one, with the same margin to both (3 s each in the test timing).
func midWait(a *testNode) time.Duration {
	return a.timing.CLIReattachWait + (a.timing.CLIReconnectWait-a.timing.CLIReattachWait)/2
}

// A restored job that already runs on its target and whose kran run never
// comes is canceled only after CLIReconnectWait (the client's whole redial
// window, 110 s in production), not after CLIReattachWait (20 s), and the
// log says no run session asked for it.
func TestRestoredRunningJobWithoutCLIWaitsTheWholeReconnectWindow(t *testing.T) {
	a, b, logs := restoreWaitNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, _ := runCLI(ctx, a.sock(), shSpec(ws, "echo go; sleep 60"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() { go a.stop() })
			}
			return nil
		}})
	stoppedNode(t, a)
	a.start()
	time.Sleep(midWait(a))
	if st := jobState(a, res.jobID); st.Terminal() {
		t.Fatalf("job %s %s: canceled at the short wait although it runs on b", res.jobID, st)
	}
	waitFor(t, 25*time.Second, "job canceled", func() bool { return jobState(a, res.jobID) == proto.JobCanceled })
	if logs.count("no run session asked for this job") != 1 {
		t.Fatalf("log says nothing of the missing client:\n%s", logs.all())
	}
	waitFor(t, 5*time.Second, "b clean", func() bool { return len(b.exec.Active()) == 0 && b.exec.heldSlots() == 0 })
}

// A restored job that had not started (setup on its target) waits as long:
// a queued job holds nothing and a job in setup is covered by the target's
// lease and its hand-over hold, so a client back after the short wait still
// finds it.
func TestRestoredNotStartedJobAlsoWaitsTheWholeReconnectWindow(t *testing.T) {
	a, b, logs := restoreWaitNodes(t)
	b.exec.mu.Lock()
	b.exec.setup = 60 * time.Second
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, _ := runCLI(ctx, a.sock(), shSpec(ws, "echo ran"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			var ph proto.Phase
			if ft == proto.FramePhase && json.Unmarshal(p, &ph) == nil && ph.State == proto.JobSetup {
				once.Do(func() { go a.stop() })
			}
			return nil
		}})
	stoppedNode(t, a)
	a.start()
	time.Sleep(midWait(a))
	if st := jobState(a, res.jobID); st.Terminal() {
		t.Fatalf("job %s %s at the short wait; a client may still be redialing", res.jobID, st)
	}
	waitFor(t, 25*time.Second, "job ended", func() bool { return jobState(a, res.jobID).Terminal() })
	if logs.count("no run session asked for this job") != 1 {
		t.Fatalf("log:\n%s", logs.all())
	}
}

// A run session whose reattach is refused still counts as having asked: the
// wait-end line says so, instead of "none came".
func TestRestoredJobLogsARefusedAsk(t *testing.T) {
	a, _, logs := restoreWaitNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(40 * time.Second)
	defer cancel()
	var once sync.Once
	res, _ := runCLI(ctx, a.sock(), shSpec(ws, "echo go; sleep 60"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() { go a.stop() })
			}
			return nil
		}})
	stoppedNode(t, a)
	a.start()
	// A garbled reattach: refused.
	cl, err := client.DialSocket(ctx, a.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	rs, err := cl.Run(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rs.Send(proto.FrameReattach, []byte("{not json"))
	waitFor(t, 25*time.Second, "job canceled", func() bool { return jobState(a, res.jobID) == proto.JobCanceled })
	if !strings.Contains(logs.all(), "no run session asked for this job (1 reattach request(s)") {
		t.Fatalf("log:\n%s", logs.all())
	}
}

// The wait-end line of a job whose client asked, however it went.
func TestWaitEndLineNamesAnAskThatWasNotAttached(t *testing.T) {
	logs := &logCapture{}
	d := &Daemon{t: Timing{}, logf: func(f string, a ...any) { logs.add(fmt.Sprintf(f, a...)) }}
	d.jobs = newJobTable(d)
	e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "j1"}}, nil)
	e.restored, e.restoredAt = true, time.Now().Add(-5*time.Second)
	e.noteAsk()
	d.logCLIWaitEnd(e, time.Minute, false)
	if !strings.Contains(logs.all(), "a run session asked for this job") || !strings.Contains(logs.all(), "(attached: false)") {
		t.Fatalf("log: %s", logs.all())
	}
}
