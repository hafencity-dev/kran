package daemon

import (
	"context"
	"encoding/json"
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

// A restored job that already runs on its target and whose kran run never
// comes is canceled only after CLIReconnectWait (the client's whole redial
// window, 110 s in production), not after CLIReattachWait (20 s), and the
// log says no kran run dialled the new daemon.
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
	restored := time.Now()
	// Past CLIReattachWait (3 s) the job still runs.
	time.Sleep(a.timing.CLIReattachWait + time.Second)
	if st := jobState(a, res.jobID); st.Terminal() {
		t.Fatalf("job %s %s after the restart: canceled at the short wait although it runs on b", res.jobID, st)
	}
	waitFor(t, 15*time.Second, "job canceled", func() bool { return jobState(a, res.jobID) == proto.JobCanceled })
	if el := time.Since(restored); el < a.timing.CLIReconnectWait-time.Second {
		t.Fatalf("canceled after %s, the wait is %s", el, a.timing.CLIReconnectWait)
	}
	if logs.count("no kran run dialled the new daemon") != 1 {
		t.Fatalf("log says nothing of the missing client:\n%s", logs.all())
	}
	waitFor(t, 5*time.Second, "b clean", func() bool { return len(b.exec.Active()) == 0 && b.exec.heldSlots() == 0 })
}

// A restored job that had not started (setup on its target) keeps the short
// wait: nothing runs for a client to be late for, and the target starts the
// command only after a heartbeat.
func TestRestoredNotStartedJobKeepsTheShortWait(t *testing.T) {
	a, b, logs := restoreWaitNodes(t)
	b.exec.mu.Lock()
	b.exec.setup = 30 * time.Second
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
	restored := time.Now()
	waitFor(t, 15*time.Second, "job ended", func() bool { return jobState(a, res.jobID).Terminal() })
	if el := time.Since(restored); el > a.timing.CLIReattachWait+(a.timing.CLIReconnectWait-a.timing.CLIReattachWait)/2 {
		t.Fatalf("ended after %s: longer than the short wait %s", el, a.timing.CLIReattachWait)
	}
	if logs.count("wait for its kran run ended") != 1 || !strings.Contains(logs.all(), "no kran run dialled") {
		t.Fatalf("log:\n%s", logs.all())
	}
}
