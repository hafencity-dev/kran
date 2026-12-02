package cli

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// cancelClient answers kran cancel --if-queued as a daemon would.
type cancelClient struct {
	stateClient
	res proto.CancelResult
	err error
}

func (c *cancelClient) CancelIfQueued(_ context.Context, id string) (proto.CancelResult, error) {
	c.got = append(c.got, "cancel-if-queued:"+id)
	return c.res, c.err
}

func cancelJobs() []proto.Job {
	return []proto.Job{{Spec: proto.JobSpec{ID: "01abc"}}, {Spec: proto.JobSpec{ID: "02zzz"}}}
}

func TestCancelIfQueuedCancelsAQueuedJob(t *testing.T) {
	cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, res: proto.CancelResult{Canceled: true, State: "queued"}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "02"}); code != 0 {
		t.Fatal(code, errb.String())
	}
	if out.String() != "canceled 02zzz\n" || errb.String() != "" {
		t.Fatalf("out %q err %q", out.String(), errb.String())
	}
	if len(cl.got) != 1 || cl.got[0] != "cancel-if-queued:02zzz" {
		t.Fatalf("calls %v (a plain cancel must never be sent)", cl.got)
	}
}

// A job that has started is left alone: exit 4 and a line that names its state.
func TestCancelIfQueuedLeavesAStartedJobAlone(t *testing.T) {
	for _, state := range []string{proto.CancelStatePlaced, "syncing", "setup", "running", "succeeded", "canceled"} {
		cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, res: proto.CancelResult{State: state}}
		a, out, errb := testApp(cl)
		code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "02zzz"})
		if code != 4 || out.String() != "not canceled 02zzz: "+state+"\n" || errb.String() != "" {
			t.Fatalf("%s: code %d out %q err %q", state, code, out.String(), errb.String())
		}
		if len(cl.got) != 1 || cl.got[0] != "cancel-if-queued:02zzz" {
			t.Fatalf("%s: calls %v", state, cl.got)
		}
	}
}

func TestCancelIfQueuedNoSuchJob(t *testing.T) {
	// No job matches the name: nothing is asked of the daemon.
	cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "zz9"}); code != 5 || out.String() != "not canceled zz9: no such job\n" || !strings.Contains(errb.String(), "no job matches") {
		t.Fatal(code, out.String(), errb.String())
	}
	if len(cl.got) != 0 {
		t.Fatalf("calls %v", cl.got)
	}
	// The job went away between the listing and the cancel: the daemon says 404.
	cl = &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, err: &client.APIError{Status: http.StatusNotFound, Message: "no job 02zzz"}}
	a, out, errb = testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "02zzz"}); code != 5 || out.String() != "not canceled 02zzz: no such job\n" {
		t.Fatal(code, out.String(), errb.String())
	}
}

// A daemon older than the option: the client refuses with its own code and
// says what to do; no line on stdout claims anything about the job.
func TestCancelIfQueuedRefusesAnOlderDaemon(t *testing.T) {
	cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, err: client.ErrCancelIfQueuedUnsupported}
	a, out, errb := testApp(cl)
	code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "02zzz"})
	if code != 6 || out.String() != "" || !strings.Contains(errb.String(), "kran service restart") {
		t.Fatal(code, out.String(), errb.String())
	}
	for _, c := range cl.got {
		if c == "cancel:02zzz" {
			t.Fatalf("a plain cancel was sent: %v", cl.got)
		}
	}
}

func TestCancelIfQueuedOtherFailureIsExit1(t *testing.T) {
	cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, err: &client.APIError{Status: 500, Message: "boom"}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "--if-queued", "02zzz"}); code != 1 || out.String() != "" || !strings.Contains(errb.String(), "boom") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// Without the flag nothing changes: the plain call, `canceled <id>`, exit 0.
func TestCancelWithoutTheFlagIsUnchanged(t *testing.T) {
	cl := &cancelClient{stateClient: stateClient{jobs: cancelJobs()}, res: proto.CancelResult{State: "running"}}
	a, out, _ := testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "02zzz"}); code != 0 || out.String() != "canceled 02zzz\n" {
		t.Fatal(code, out.String())
	}
	if len(cl.got) != 1 || cl.got[0] != "cancel:02zzz" {
		t.Fatalf("calls %v", cl.got)
	}
}

// The help says what a caller must read out of `not canceled`.
func TestCancelHelpSaysWhatPlacedMeans(t *testing.T) {
	a, out, _ := testApp(&stateClient{})
	if code := a.Execute(context.Background(), []string{"cancel", "--help"}); code != 0 {
		t.Fatal(code)
	}
	for _, want := range []string{"--if-queued", "leave it", "`placed` means a machine was chosen and the job is about to"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("help lacks %q:\n%s", want, out.String())
		}
	}
}
