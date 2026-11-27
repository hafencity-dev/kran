package daemon

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// A target's daemon restarts while a job sent to it is not running yet:
// placed (its slot being acquired), syncing (a blob in flight), starting
// (job.start in flight) or in setup. Whatever the moment, kran run gets
// either the command's own result (it ran once, there or here, with its
// output) or exit 125 with a reason, never an exit that looks like
// success with nothing run (2026-11-27 18:1xZ: a job sent to devmac while
// its daemon restarted "returned nothing").
func TestTargetRestartBeforeTheJobRunsNeverLooksLikeSuccess(t *testing.T) {
	for _, form := range []string{"auto", "remote", "pinned"} {
		for _, stage := range []string{"placed", "syncing", "starting", "setup"} {
			t.Run(form+"/"+stage, func(t *testing.T) {
				_, a, b := twoNodes(t)
				gate := make(chan struct{})
				var release sync.Once
				open := func() { release.Do(func() { close(gate) }) }
				defer open()
				b.exec.mu.Lock()
				switch stage {
				case "placed":
					b.exec.acquireGate = gate
				case "syncing":
					b.exec.putBlobGate = gate
				case "starting":
					b.exec.startGate = gate
				case "setup":
					b.exec.setup = 800 * time.Millisecond
				}
				b.exec.mu.Unlock()
				ws := workspaceDir(t, map[string]string{"big": strings.Repeat("x", 1<<20), "f": "x"})
				marker := filepath.Join(shortDir(t), "ran")
				ctx, cancel := testContext(60 * time.Second)
				defer cancel()
				var once sync.Once
				restarted := make(chan struct{})
				var fired atomic.Bool
				restart := func() {
					once.Do(func() {
						fired.Store(true)
						go func() {
							defer close(restarted)
							// The old daemon's handler is held in the gate: let it
							// go once the stop has begun, as a real one returns
							// when its connection drops.
							time.AfterFunc(300*time.Millisecond, open)
							b.stop()
							if stage == "starting" {
								// A real daemon's in-flight job.start ends
								// with its process: the supervisor it spawned
								// is there for the next daemon's restore, or
								// none is. In one test process the old
								// handler runs on, so wait for its Start to
								// return before the next daemon restores.
								waitFor(t, 5*time.Second, "the old daemon's job.start returned", func() bool {
									return b.exec.startsInFlight.Load() == 0
								})
							}
							b.start()
						}()
					})
				}
				trigger := func(ft proto.FrameType, p []byte) bool {
					switch stage {
					case "placed", "starting":
						return ft == proto.FrameDecision
					case "syncing":
						return ft == proto.FramePhase && strings.Contains(string(p), "sending")
					default:
						return isPhase(ft, p, proto.JobSetup)
					}
				}
				spec := shSpec(ws, "echo out; "+onceScript(marker, 3))
				switch form {
				case "remote":
					spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
				case "pinned":
					spec.Req.Node = "b"
				}
				res, err := runCLI(ctx, a.sock(), spec, cliOpts{
					hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
						if trigger(ft, p) {
							restart()
						}
						return nil
					}})
				if fired.Load() {
					// The restart belongs to this test: wait for it, also
					// where the job was done before it (a fallback here).
					select {
					case <-restarted:
					case <-time.After(30 * time.Second):
						t.Fatal("the restart of b did not end")
					}
				}
				got := describe(res, err)
				n := runs(t, marker)
				switch {
				case err != nil && res.exit == nil:
					// The session ended without an exit: kran run then reattaches
					// or ends with 125 itself (session.go); still never a 0.
					t.Logf("session ended without an exit (%v); kran run reattaches or exits 125", err)
				case res.exit == nil:
					t.Fatalf("no exit and no error: %s", got)
				case res.exit.Code == 3:
					if n != 1 || !strings.Contains(res.out(), "out") {
						t.Fatalf("exit 3 but the command ran %d times with output %q: %s", n, res.out(), got)
					}
				case res.exit.Code == proto.ExitInfra || ((res.exit.State == proto.JobInfraErr || res.exit.State == proto.JobLost) && res.exit.Code == 0):
					if strings.TrimSpace(res.exit.Reason) == "" {
						t.Fatalf("exit 125 without a reason: %s", got)
					}
					if n > 1 {
						t.Fatalf("the command ran %d times: %s", n, got)
					}
				default:
					t.Fatalf("kran run would end with %d and %d run(s) of the command: %s", res.exit.Code, n, got)
				}
				t.Logf("%s/%s: %s, runs %d", form, stage, got, n)
			})
		}
	}
}

func describe(res *cliResult, err error) string {
	var ph []string
	for _, p := range res.phases {
		ph = append(ph, string(p.State))
	}
	var dec []string
	for _, d := range res.decisions {
		dec = append(dec, d.Mode+":"+d.Node)
	}
	if res.exit == nil {
		return fmt.Sprintf("err %v, decisions %v, phases %v, stdout %q", err, dec, ph, res.out())
	}
	return fmt.Sprintf("exit code %d state %s node %s reason %q, decisions %v, phases %v, stdout %q",
		res.exit.Code, res.exit.State, res.exit.Node, res.exit.Reason, dec, ph, res.out())
}

// The incident (2026-11-27 18:21-18:22Z, a job pinned to devmac): the
// origin scanned the workspace for over a minute on a loaded machine,
// and the target let the job's reservation go after its ReservationTTL
// without job.start; the slot request then found none, and the job ended
// "and no other node can run it" with 125. The scan now runs before the
// target is asked for room, so however long it takes, the job runs.
func TestSlowScanDoesNotOutlastTheReservation(t *testing.T) {
	for _, form := range []string{"pinned", "remote"} {
		t.Run(form, func(t *testing.T) {
			c := newCluster(t, "a", "b")
			a, b := c.nodes["a"], c.nodes["b"]
			a.place = preferRemote("b")
			b.timing.ReservationTTL = 300 * time.Millisecond
			b.start()
			a.start()
			c.waitOnline("a", "b")
			gate, scanned := make(chan struct{}), make(chan struct{}, 1)
			a.scanner.mu.Lock()
			a.scanner.scanGate, a.scanner.scanned = gate, scanned
			a.scanner.mu.Unlock()
			go func() {
				<-scanned
				time.Sleep(4 * b.timing.ReservationTTL) // well past the reservation's life
				close(gate)
			}()
			ws := workspaceDir(t, map[string]string{"f": "x"})
			marker := filepath.Join(shortDir(t), "ran")
			spec := shSpec(ws, "echo out; "+onceScript(marker, 3))
			if form == "pinned" {
				spec.Req.Node = "b"
			} else {
				spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
			}
			ctx, cancel := testContext(60 * time.Second)
			defer cancel()
			res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
			got := describe(res, err)
			if err != nil || res.exit == nil || res.exit.Code != 3 || res.exit.Node != "b" || runs(t, marker) != 1 || !strings.Contains(res.out(), "out") {
				t.Fatalf("want exit 3 from b, run once with its output: %s, runs %d", got, runs(t, marker))
			}
		})
	}
}

// A target that lets a job's reservation go before job.start (here while
// the slot is being acquired) answers no_reservation: nothing ran, so the
// origin places the job again, there too, instead of ending a job that
// may run only there with 125; it is never counted as the node's failure.
func TestReservationLostBeforeStartIsPlacedAgain(t *testing.T) {
	for _, form := range []string{"pinned", "remote", "auto"} {
		t.Run(form, func(t *testing.T) {
			_, a, b := twoNodes(t)
			gate := make(chan struct{})
			b.exec.mu.Lock()
			b.exec.acquireGate = gate
			b.exec.mu.Unlock()
			ws := workspaceDir(t, map[string]string{"f": "x"})
			marker := filepath.Join(shortDir(t), "ran")
			spec := shSpec(ws, "echo out; "+onceScript(marker, 3))
			switch form {
			case "pinned":
				spec.Req.Node = "b"
			case "remote":
				spec.Req.Prefer, spec.NoFallback = proto.PreferRemote, true
			}
			go func() {
				// Once the slot is asked for, b lets the reservation go
				// (as its sweep does after ReservationTTL), then the slot
				// comes; the next attempt finds no gate.
				waitFor(t, 10*time.Second, "slot requested on b", func() bool {
					b.exec.mu.Lock()
					defer b.exec.mu.Unlock()
					return b.exec.acquireTries > 0
				})
				tg := b.daemon().target
				tg.mu.Lock()
				for _, j := range tg.jobs {
					tg.releaseLocked(j, "test: reservation let go")
				}
				tg.mu.Unlock()
				b.exec.mu.Lock()
				b.exec.acquireGate = nil
				b.exec.mu.Unlock()
				close(gate)
			}()
			ctx, cancel := testContext(60 * time.Second)
			defer cancel()
			res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
			got := describe(res, err)
			if err != nil || res.exit == nil || res.exit.Code != 3 || runs(t, marker) != 1 || !strings.Contains(res.out(), "out") {
				t.Fatalf("want the command's own exit 3, run once with its output: %s, runs %d", got, runs(t, marker))
			}
			if form != "auto" && res.exit.Node != "b" {
				t.Fatalf("a job that may run only on b ran on %s: %s", res.exit.Node, got)
			}
			if pb := a.daemon().peers.get("b"); pb != nil {
				pb.mu.Lock()
				lf := pb.lastFailure
				pb.mu.Unlock()
				if strings.Contains(lf, "reservation") {
					t.Errorf("the lost reservation counted as a failure of b: %q", lf)
				}
			}
			t.Logf("%s: %s", form, got)
		})
	}
}
