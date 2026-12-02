package daemon

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
)

const testPauseWords = "kran is trimming its caches on the Docker disk (they hold 23 GiB, over their budget of 15 GiB): since 14:42 container jobs wait for 2 running container jobs to end, at most until 14:57"

// heldRule holds a little room for jobs labelled class=ci: every job outside
// the class still fits beside it.
var heldRule = proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 1, Mem: 1 << 20, For: []string{"class=ci"}}}

// A pause refusal at slot time is busy, not a failure (SPEC §6.2): a job
// already placed and syncing when the pause begins goes back to the queue,
// also when it may run only there, and runs when the pause is over; no
// failure is counted against the node. The same for an older node, whose
// refusal is a slot failure with the pause's words.
func TestAPauseRefusalRequeuesTheJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(x *fakeExec, on bool)
	}{
		{"this version", func(x *fakeExec, on bool) {
			x.cachePause = map[bool]string{true: testPauseWords}[on]
		}},
		{"an older node", func(x *fakeExec, on bool) {
			x.oldCachePause = map[bool]string{true: testPauseWords}[on]
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a, b := acceptCluster(t, heldRule, true)
			b.exec.mu.Lock()
			tc.set(b.exec, true)
			b.exec.mu.Unlock()
			ws := workspaceDir(t, map[string]string{"f": "x"})
			spec := shSpec(ws, "echo ran")
			spec.Req.Node, spec.Req.Prefer = "b", proto.PreferRemote
			ctx, cancel := testContext(60 * time.Second)
			defer cancel()
			done := make(chan *cliResult, 1)
			go func() {
				res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
				if err != nil {
					t.Error(err)
				}
				done <- res
			}()
			waitFor(t, 20*time.Second, "the job back in the queue for the pause", func() bool {
				for _, j := range a.daemon().State().Jobs {
					if j.State == proto.JobQueued && strings.Contains(j.Reason, "trimming its caches") {
						return true
					}
				}
				return false
			})
			select {
			case res := <-done:
				t.Fatalf("the job ended while the node paused: %+v", res.exit)
			default:
			}
			b.exec.mu.Lock()
			tc.set(b.exec, false)
			b.exec.mu.Unlock()
			select {
			case res := <-done:
				if res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "ran\n" {
					t.Fatalf("after the pause: %+v", res)
				}
			case <-ctx.Done():
				t.Fatal("the job did not run once the pause was over")
			}
		})
	}
}

// The node answers a pause refusal as slots_busy, which every origin since
// that code existed takes for busy (an older origin: the same requeue; one
// that never knew it saw a failure for this refusal before, as now); and an
// origin takes an older node's slot failure with the pause's words for busy.
func TestPauseRefusalAnswerAndRecognition(t *testing.T) {
	ts := &targetSide{d: &Daemon{self: "b"}}
	pause := fmt.Errorf("%w: %s", execenv.ErrCachePause, testPauseWords)
	code, msg, answer := ts.slotAcquireAnswer(pause, false)
	if !answer || code != codeSlotsBusy || !strings.Contains(msg, "trimming its caches") {
		t.Fatalf("answer %q %q %v", code, msg, answer)
	}
	if !slotsBusy(&peerError{Code: code, Msg: msg}) {
		t.Fatal("not taken for busy")
	}
	if !slotsBusy(&peerError{Code: codeNoSlot, Msg: "acquire slot on b: runtime not available: " + testPauseWords}) {
		t.Fatal("an older node's pause refusal is not taken for busy")
	}
	if code, _, _ := ts.slotAcquireAnswer(errors.New("runtime not available: docker is gone"), false); code != codeNoSlot {
		t.Fatalf("another runtime failure answered %q", code)
	}
}
