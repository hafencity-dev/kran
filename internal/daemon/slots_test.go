package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A placed job that finds every workspace slot of its repository in use on
// its target (it lost the race for the last one) goes back to the queue and
// runs once a slot frees, also when it may run only there (--remote and
// -n): it never fails for that alone (SPEC §6.7).
func TestLostSlotRaceWaitsInsteadOfFailing(t *testing.T) {
	_, a, b := twoNodes(t)
	gate := make(chan struct{})
	b.exec.mu.Lock()
	b.exec.acquireGate = gate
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
	// SlotWait is 3 s in tests: wait for two lost races.
	waitFor(t, 20*time.Second, "the job back in the queue for a slot", func() bool {
		for _, j := range a.daemon().State().Jobs {
			if j.State == proto.JobQueued && strings.Contains(j.Reason, "workspace slots of this repository on b are in use") {
				return true
			}
		}
		return false
	})
	// Two more lost races (each a full SlotWait): still not failed.
	b.exec.mu.Lock()
	tries := b.exec.acquireTries
	b.exec.mu.Unlock()
	waitFor(t, 30*time.Second, "two more lost races", func() bool {
		b.exec.mu.Lock()
		defer b.exec.mu.Unlock()
		return b.exec.acquireTries >= tries+2
	})
	select {
	case res := <-done:
		t.Fatalf("the job ended while every slot was in use: %+v", res.exit)
	default:
	}
	b.exec.mu.Lock()
	b.exec.acquireGate = nil
	b.exec.mu.Unlock()
	close(gate)
	res := <-done
	if res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "ran\n" {
		t.Fatalf("after a slot freed: %+v", res)
	}
}

// An older target answers code "slot" with "no free workspace slot": the
// same.
func TestSlotsBusyFromAnOlderTarget(t *testing.T) {
	old := &peerError{Method: proto.PeerSlotAcquire, Code: codeNoSlot, Msg: "no free workspace slot on b for 1m0s"}
	if !slotsBusy(old) || !slotsBusy(&peerError{Code: codeSlotsBusy}) {
		t.Fatal("not recognised as a full node")
	}
	if slotsBusy(&peerError{Code: codeNoSlot, Msg: "acquire slot on b: disk almost full"}) {
		t.Fatal("another slot failure taken for a full node")
	}
}
