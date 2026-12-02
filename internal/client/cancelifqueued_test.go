package client

import (
	"context"
	"errors"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A daemon that does not list the capability would ignore the field and
// cancel a running job: the client refuses and sends no cancel at all, and
// never a plain one instead.
func TestCancelIfQueuedRefusesAnOlderDaemonAndSendsNothing(t *testing.T) {
	f := startFake(t)
	f.ver.Capabilities = nil // a daemon older than the capability
	c, err := DialSocket(context.Background(), f.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err := c.CancelIfQueued(context.Background(), "j1")
	if !errors.Is(err, ErrCancelIfQueuedUnsupported) || res.Canceled {
		t.Fatalf("res %+v err %v", res, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cancels) != 0 {
		t.Fatalf("a cancel reached the old daemon: %q", f.cancels)
	}
}

// A daemon that lists the capability gets the field, and its answer comes back.
func TestCancelIfQueuedSendsTheFieldToACapableDaemon(t *testing.T) {
	f := startFake(t)
	f.cancelAnswer = &proto.CancelResult{Canceled: false, State: "running"}
	c, err := DialSocket(context.Background(), f.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	res, err := c.CancelIfQueued(context.Background(), "j1")
	if err != nil || res.Canceled || res.State != "running" {
		t.Fatalf("res %+v err %v", res, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cancels) != 1 || f.cancels[0] != `{"if_queued":true}` {
		t.Fatalf("bodies %q", f.cancels)
	}
}

// A plain cancel sends no body and no field: unchanged.
func TestPlainCancelSendsNoCondition(t *testing.T) {
	f := startFake(t)
	c, err := DialSocket(context.Background(), f.sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Cancel(context.Background(), "j1"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.cancels) != 1 || f.cancels[0] != "" {
		t.Fatalf("bodies %q", f.cancels)
	}
}
