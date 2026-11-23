package execenv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func withID(id string) jobOpt { return func(r *StartRequest) { r.Spec.ID = id } }

// A job started again on the node where its earlier attempt ended (its
// setup failed there, say) starts; it collided with the earlier attempt's
// directory before ("job … already exists").
func TestStartAgainAfterAnEarlierAttemptEndedHere(t *testing.T) {
	for _, forget := range []bool{false, true} {
		name := "tracked"
		if forget {
			name = "after-a-restart"
		}
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			ref := te.slot("r-again", map[string]string{"f": "x"}, proto.RuntimeNative)
			id := newJobID()
			first := waitExit(t, te.start(ref, sh("echo first"), withID(id), withSetup("exit 3")), 30*time.Second)
			if first.State == proto.JobSucceeded {
				t.Fatalf("the first attempt's setup should have failed: %+v", first)
			}
			if forget { // a restarted daemon knows the directory only
				te.m.jobsMu.Lock()
				delete(te.m.jobs, id)
				te.m.jobsMu.Unlock()
			}
			p := te.start(ref, sh("echo again"), withID(id))
			exit := waitExit(t, p, 30*time.Second)
			out, _ := output(t, p)
			if exit.State != proto.JobSucceeded || !strings.Contains(out, "again") {
				t.Fatalf("second attempt: %+v %q", exit, out)
			}
		})
	}
}

// An attempt that still runs is never replaced.
func TestStartRefusesAJobThatStillRunsHere(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot("r-dup", map[string]string{"f": "x"}, proto.RuntimeNative)
	ref2 := te.slot("r-dup2", map[string]string{"f": "x"}, proto.RuntimeNative)
	id := newJobID()
	p := te.start(ref, sh("sleep 30"), withID(id))
	_, err := te.m.Start(context.Background(), StartRequest{
		Spec: proto.JobSpec{ID: id, Argv: sh("echo two"), Workspace: proto.Workspace{Root: "/origin/r-dup2", RepoID: "r-dup2"}},
		Slot: ref2, Runtime: proto.RuntimeNative, Origin: "originnode",
	})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second start while the first runs: %v", err)
	}
	p.Signal("KILL")
	waitExit(t, p, 15*time.Second)
}
