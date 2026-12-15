package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// A cancel that reaches the target while job.start is still in flight (an
// image build, a slow runtime) must neither release the slot under the
// starting job nor leave the job running once Start returns.
func TestCancelDuringStartLeavesNoOrphan(t *testing.T) {
	_, a, b := twoNodes(t)
	gate := make(chan struct{})
	b.exec.mu.Lock()
	b.exec.startGate = gate
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	sent := false
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo started; sleep 30"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameDecision && !sent {
				sent = true
				go func() {
					waitFor(t, 5*time.Second, "Start entered on b", func() bool {
						n, _, _ := b.exec.counts()
						return n == 1
					})
					rs.SendJSON(proto.FrameSignal, proto.Signal{Name: "INT"})
				}()
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 130 || res.exit.State != proto.JobCanceled {
		t.Fatalf("exit %+v", res.exit)
	}
	// The slot must still be held while Start runs.
	time.Sleep(200 * time.Millisecond)
	if b.exec.heldSlots() != 1 {
		t.Fatalf("slot released while Start was still running (held %d)", b.exec.heldSlots())
	}
	close(gate)
	waitFor(t, 5*time.Second, "job gone on b", func() bool { return len(b.exec.Active()) == 0 })
	if p := b.exec.proc(res.jobID); p != nil {
		p.mu.Lock()
		lost := p.lost
		p.mu.Unlock()
		if lost {
			t.Fatal("the started job ran on until its lease expired instead of being canceled")
		}
	}
	waitFor(t, 3*time.Second, "slot and allocation released on b", func() bool {
		return b.exec.heldSlots() == 0 && len(b.daemon().target.status().Allocs) == 0
	})
	time.Sleep(300 * time.Millisecond)
	if _, acq, rel := b.exec.counts(); acq != rel {
		t.Fatalf("slot acquired %d times, released %d times", acq, rel)
	}
}

// Exit.BeforeStart (execenv: setup failed, command not found on the
// target, container did not start) means nothing of the command ran: the
// origin falls back to running it locally (SPEC §6.1), whatever the state.
func TestEndedBeforeStartFallsBack(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.endBeforeStart = &proto.Exit{Code: proto.ExitNotFound, State: proto.JobFailed, BeforeStart: true,
		Reason: "command not found on b: mytool"}
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "local data"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat f"), cliOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.exit == nil || res.exit.Code != 0 || !res.exit.Fallback || res.out() != "local data" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	if n := len(res.decisions); n != 2 || res.decisions[1].Mode != "local" {
		t.Fatalf("decisions %+v", res.decisions)
	}
	waitFor(t, 3*time.Second, "slot released on b", func() bool { return b.exec.heldSlots() == 0 })
}

// failingWrites is a stream whose writes fail while reads keep working
// (one direction of a dying connection breaks first).
type failingWrites struct{ netConn }

func (failingWrites) Write([]byte) (int, error) { return 0, errors.New("write broke") }

// pumpJob must not return while its reader can still append output: the
// caller reattaches at spool.outputBytes(), and output appended after that
// point would be delivered twice.
func TestPumpJobStopsReadingBeforeReturning(t *testing.T) {
	n := newCluster(t, "a").nodes["a"]
	d, err := New(Deps{Config: n.cfg, Dirs: n.dirs, Store: n.store, Sched: newFakeSched("a", alwaysLocal), Est: n.est,
		Prober: n.prober, Timing: n.timing, Logf: n.log.logf("a")})
	if err != nil {
		t.Fatal(err)
	}
	sp, err := openSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	defer sp.close()
	e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "0000000001"}}, sp)
	originSide, targetSide := net.Pipe()
	defer targetSide.Close()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if proto.WriteFrame(targetSide, proto.FrameStdout, []byte("0123456789")) != nil {
				return
			}
		}
	}()
	pc := newPeerConn(failingWrites{originSide})
	last := d.now()
	res := d.pumpJob(context.Background(), e, "b", nil, pc, &last)
	if res.err == nil {
		t.Fatalf("pump ended without the write error: %+v", res)
	}
	at := sp.outputBytes()
	time.Sleep(100 * time.Millisecond)
	if after := sp.outputBytes(); after != at {
		t.Fatalf("output kept arriving after pumpJob returned: %d → %d bytes", at, after)
	}
}

// slowFirstSet delays the first write of a key, like a busy sqlite.
type slowFirstSet struct {
	*memStore
	mu   sync.Mutex
	seen map[string]bool
}

func (s *slowFirstSet) Set(ctx context.Context, key, value string) error {
	s.mu.Lock()
	first := !s.seen[key]
	s.seen[key] = true
	s.mu.Unlock()
	if first {
		time.Sleep(100 * time.Millisecond)
	}
	return s.memStore.Set(ctx, key, value)
}

// The record of started jobs is what a restarted target uses to release
// their slots: the last state must win even when writes overlap.
func TestTargetJobRecordLastWriteWins(t *testing.T) {
	n := newCluster(t, "a").nodes["a"]
	st := &slowFirstSet{memStore: newMemStore(), seen: map[string]bool{}}
	d, err := New(Deps{Config: n.cfg, Dirs: n.dirs, Store: st, Sched: newFakeSched("a", alwaysLocal), Est: n.est,
		Prober: n.prober, Timing: n.timing, Logf: n.log.logf("a")})
	if err != nil {
		t.Fatal(err)
	}
	tg := d.target
	slot := proto.SlotRef{Node: "a", RepoID: "r", Index: 1, Path: "/x"}
	tg.mu.Lock()
	tg.jobs["0000000001"] = &tjob{ID: "0000000001", Origin: "o", started: true}
	tg.persistLocked()
	tg.jobs["0000000002"] = &tjob{ID: "0000000002", Origin: "o", started: true, Slot: &slot}
	tg.persistLocked()
	tg.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	v, _, _ := st.Get(context.Background(), targetJobsKey)
	var recs map[string]tjobRecord
	json.Unmarshal([]byte(v), &recs)
	if r, ok := recs["0000000002"]; !ok || r.Slot == nil || len(recs) != 2 {
		t.Fatalf("persisted record is stale: %s", v)
	}
}

// A job that finishes while its target daemon is down still holds its slot
// in execenv (released only with the persisted SlotRef): the restarted
// daemon must release it, not leave it to the reaper's 30 min safety net.
func TestTargetRestartReleasesSlotOfJobThatEndedMeanwhile(t *testing.T) {
	_, a, b := twoNodes(t)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	restarted := make(chan struct{})
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo x; sleep 0.3; echo y"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout {
				once.Do(func() {
					go func() {
						defer close(restarted)
						b.stop()
						waitFor(t, 5*time.Second, "job ended on b", func() bool { return len(b.exec.Active()) == 0 })
						b.start()
					}()
				})
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	<-restarted
	if res.exit == nil || res.exit.Code != 0 || res.out() != "x\ny\n" {
		t.Fatalf("exit %+v out %q", res.exit, res.out())
	}
	waitFor(t, 5*time.Second, "slot released after restart", func() bool { return b.exec.heldSlots() == 0 })
}

// A job that was still syncing when its origin daemon restarted is run
// locally by its kran run (it had not started). The restarted daemon must
// not place and start it again while nobody is attached: that would run the
// command twice.
func TestRestartedOriginDoesNotRerunPrestartJobWithoutCLI(t *testing.T) {
	_, a, b := twoNodes(t)
	gate := make(chan struct{})
	b.exec.mu.Lock()
	b.exec.acquireGate = gate
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	res, _ := runCLI(ctx, a.sock(), shSpec(ws, "echo ran"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameDecision {
				once.Do(func() { go a.stop() })
			}
			return nil
		}})
	waitFor(t, 10*time.Second, "origin stopped", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.cancel == nil
	})
	if res.jobID == "" {
		t.Fatal("no job id")
	}
	b.exec.mu.Lock()
	b.exec.acquireGate = nil
	b.exec.mu.Unlock()
	close(gate)
	a.start()
	waitFor(t, 15*time.Second, "job ended", func() bool {
		j, err := a.store.GetJob(context.Background(), res.jobID)
		return err == nil && j.State.Terminal()
	})
	if n, _, _ := b.exec.counts(); n != 0 {
		t.Fatalf("the job was started on b %d time(s) after the origin restart with no kran run attached", n)
	}
}

// Same for a job still in setup on the target: its kran run did not see it
// start and runs it locally, so the restarted origin must stop it before
// the command starts there too.
func TestRestartedOriginStopsJobStillInSetup(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.setup = 1500 * time.Millisecond
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	marker := filepath.Join(shortDir(t), "ran")
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	var once sync.Once
	res, _ := runCLI(ctx, a.sock(), shSpec(ws, "touch "+marker), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			var ph proto.Phase
			if ft == proto.FramePhase && json.Unmarshal(p, &ph) == nil && ph.State == proto.JobSetup {
				once.Do(func() { go a.stop() })
			}
			return nil
		}})
	waitFor(t, 10*time.Second, "origin stopped", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.cancel == nil
	})
	a.start()
	waitFor(t, 10*time.Second, "job ended", func() bool {
		j, err := a.store.GetJob(context.Background(), res.jobID)
		return err == nil && j.State.Terminal()
	})
	time.Sleep(2 * time.Second) // past the setup
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the command ran on b although its kran run had already run it locally")
	}
	waitFor(t, 5*time.Second, "b clean", func() bool { return len(b.exec.Active()) == 0 && b.exec.heldSlots() == 0 })
}

// When no in-memory reservation exists on the target and Exec.Attach fails
// with an I/O or unreadable-spec error (not ErrUnknownJob), job.cancel must
// NOT claim Released: true (which would authorize duplicate execution).
func TestCancelOnAttachIOErrorDoesNotRelease(t *testing.T) {
	_, a, b := twoNodes(t)
	b.exec.mu.Lock()
	b.exec.attachErr = errors.New("EIO reading spec.json")
	b.exec.mu.Unlock()

	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session from a to b: %v", err)
	}
	ctx, cancel := testContext(5 * time.Second)
	defer cancel()
	var res jobCancelResult
	err = peerOneShot(ctx, sess, proto.PeerJobCancel, "0jmissing99", nil, &res)
	if err == nil {
		t.Fatalf("expected error on unreadable Attach, got success %+v", res)
	}
	if res.Released {
		t.Fatalf("Released=true on unreadable Attach would authorize duplicate execution")
	}
}

// An early refusal in handleJobStart (e.g. accept.refuse checked against the
// final JobSpec) must still close and clear j.starting so a subsequent cancel
// does not block waiting for an orphaned start channel.
func TestStartRefusalClearsStartingChannel(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.cfg.Accept.Rule.Refuse = []string{"deny=yes"}
	b.start()
	a.start()
	c.waitOnline("a", "b")

	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session from a to b: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	jid := "0jrefuse01"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1", Facts: true,
	}, nil); err != nil {
		t.Fatalf("admit: %v", err)
	}
	var acq slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq); err != nil {
		t.Fatalf("slot.acquire: %v", err)
	}
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid].slotCommitted = true
	b.daemon().target.mu.Unlock()
	// Send job.start with the refused label; handleJobStart refuses it early.
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}, Labels: map[string]string{"deny": "yes"}},
		Slot: acq.SlotRef,
	}, nil)
	if peerCode(err) != codeRefused {
		t.Fatalf("start err = %v (code %q), want codeRefused", err, peerCode(err))
	}
	// Now cancel must return Released immediately (not hang waiting on j.starting!).
	cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
	defer ccancel()
	var cres jobCancelResult
	if err := peerOneShot(cctx, sess, proto.PeerJobCancel, jid, nil, &cres); err != nil {
		t.Fatalf("cancel after start refusal failed/hung: %v", err)
	}
	if !cres.Released || cres.Started {
		t.Fatalf("cancel result = %+v, want Released=true Started=false", cres)
	}
}

// Deterministic barrier test for the start/cancel linearization window:
// when job.cancel arrives after handleJobStart has acquired the reservation
// (beginStart) and before Exec.Start runs, cancel waits for startDone,
// handleJobStart sees j.canceled and aborts WITHOUT calling Exec.Start, and
// cancel returns Released=true (never authorizing duplicate execution).
func TestCancelBetweenBeginStartAndExecStartNeverRunsDuplicate(t *testing.T) {
	_, a, b := twoNodes(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	b.daemon().target.beforeExecStart = func(id string) {
		close(entered)
		<-release
	}
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	jid := "0jrace0001"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit: %v", err)
	}
	var acq slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq); err != nil {
		t.Fatalf("slot.acquire: %v", err)
	}
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid].slotCommitted = true
	b.daemon().target.mu.Unlock()

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
			Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
			Slot: acq.SlotRef,
		}, nil)
	}()
	<-entered

	cancelResCh := make(chan jobCancelResult, 1)
	cancelErrCh := make(chan error, 1)
	go func() {
		var r jobCancelResult
		e := peerOneShot(ctx, sess, proto.PeerJobCancel, jid, nil, &r)
		cancelResCh <- r
		cancelErrCh <- e
	}()
	// Give cancel time to reach targetSide.handleJobCancel and block on j.starting.
	waitFor(t, 3*time.Second, "j.canceled set while start paused", func() bool {
		bt := b.daemon().target
		bt.mu.Lock()
		defer bt.mu.Unlock()
		j := bt.jobs[jid]
		return j != nil && j.canceled && j.starting != nil
	})
	// Cancel must NOT have returned Released: true yet while start is in flight!
	select {
	case r := <-cancelResCh:
		t.Fatalf("cancel returned prematurely before start finished: %+v", r)
	default:
	}

	close(release)
	if err := <-cancelErrCh; err != nil {
		t.Fatalf("cancel err: %v", err)
	}
	cres := <-cancelResCh
	if !cres.Released || cres.Started {
		t.Fatalf("cancel result = %+v, want Released=true Started=false", cres)
	}
	if err := <-startErrCh; err == nil {
		t.Fatalf("expected job.start to fail after cancel, got nil")
	}
	if n, _, _ := b.exec.counts(); n != 0 {
		t.Fatalf("Exec.Start was called %d times after cancel returned Released=true!", n)
	}
	waitFor(t, 3*time.Second, "slot released", func() bool { return b.exec.heldSlots() == 0 })
}

// If a hold loan is evicted for the hold class while its handleJobStart is
// paused before Exec.Start (after beginStart), handleJobStart must abort
// without running Exec.Start and return codeBusy (so the origin cleanly
// re-places without counting a failure), and waitVictims must wait for
// starting victims until they have exited/released.
func TestHoldEvictionDuringStartReturnsBusyNotUnknownJob(t *testing.T) {
	_, a, b := twoNodes(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	b.daemon().target.beforeExecStart = func(id string) {
		close(entered)
		<-release
	}
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	jid := "0jholdstart1"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1", Rerun: true,
	}, nil); err != nil {
		t.Fatalf("admit: %v", err)
	}
	var acq slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq); err != nil {
		t.Fatalf("slot.acquire: %v", err)
	}
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid].slotCommitted = true
	b.daemon().target.mu.Unlock()
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
			Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
			Slot: acq.SlotRef,
		}, nil)
	}()
	<-entered

	// Simulate endHoldLoansLocked evicting jid while it is between beginStart and Exec.Start.
	bt := b.daemon().target
	bt.mu.Lock()
	j := bt.jobs[jid]
	j.holdEnd = "b ended it to give held room to class"
	j.holdEndAt = b.daemon().now()
	j.canceled = true
	bt.holdEnded[jid] = heldEnd{why: j.holdEnd, at: j.holdEndAt}
	bt.mu.Unlock()

	// A class job waiting on jid via waitVictims must see jid as alive while starting!
	waitDone := make(chan []string, 1)
	classJob := &tjob{ID: "0jclass01", victims: []string{jid}}
	go func() {
		alive, _, _ := bt.waitVictims(classJob)
		waitDone <- alive
	}()
	select {
	case alive := <-waitDone:
		t.Fatalf("waitVictims returned early while victim was still in start: alive=%v", alive)
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	err = <-startErrCh
	if peerCode(err) != codeBusy {
		t.Fatalf("job.start err = %v (code %q), want codeBusy", err, peerCode(err))
	}
	if alive := <-waitDone; len(alive) != 0 {
		t.Fatalf("waitVictims returned alive=%v after victim aborted", alive)
	}
	if n, _, _ := b.exec.counts(); n != 0 {
		t.Fatalf("Exec.Start ran %d times after hold eviction!", n)
	}
}

// Review BLOCK 1: a duplicate job.start arriving while the first job.start is
// already in flight must return an uncertain error (codeInternal, NOT codeBusy),
// both normally and even if holdEnded was recorded mid-start, so the origin
// never mistakes it for proof that nothing started and runs a duplicate elsewhere.
func TestDuplicateJobStartWhileInFlightReturnsUncertainNotBusy(t *testing.T) {
	_, a, b := twoNodes(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	b.daemon().target.beforeExecStart = func(id string) {
		close(entered)
		<-release
	}
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	jid := "0jdupstart01"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1", Rerun: true,
	}, nil); err != nil {
		t.Fatalf("admit: %v", err)
	}
	var acq slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq); err != nil {
		t.Fatalf("slot.acquire: %v", err)
	}
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid].slotCommitted = true
	b.daemon().target.mu.Unlock()
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
			Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
			Slot: acq.SlotRef,
		}, nil)
	}()
	<-entered

	// Second concurrent job.start while first is in flight: must be codeInternal (not codeBusy).
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
		Slot: acq.SlotRef,
	}, nil)
	if peerCode(err) != codeInternal {
		t.Fatalf("duplicate start err = %v (code %q), want codeInternal", err, peerCode(err))
	}

	// Even if a hold eviction marks holdEnded + canceled while first start is still
	// in flight (j.starting != nil), a duplicate start must STILL return codeInternal!
	bt := b.daemon().target
	bt.mu.Lock()
	j := bt.jobs[jid]
	j.holdEnd = "evicted for class"
	j.canceled = true
	bt.holdEnded[jid] = heldEnd{why: j.holdEnd, at: b.daemon().now()}
	bt.mu.Unlock()

	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
		Slot: acq.SlotRef,
	}, nil)
	if peerCode(err) != codeInternal {
		t.Fatalf("duplicate start during in-flight hold-evicted start err = %v (code %q), want codeInternal", err, peerCode(err))
	}

	close(release)
	<-firstDone
}

// Review BLOCK 2: when the target's executor failed to initialize (Exec == nil),
// surviving supervisors may still be running on disk. Neither job.cancel nor
// job.attach may claim Released: true or codeUnknownJob; both must return
// codeInternal (uncertain).
func TestNilExecCancelAndAttachReturnInternalNotReleased(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.exec = nil
	b.start()
	a.start()
	c.waitOnline("a", "b")
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(5 * time.Second)
	defer cancel()

	var cres jobCancelResult
	err = peerOneShot(ctx, sess, proto.PeerJobCancel, "0jsurvived01", nil, &cres)
	if peerCode(err) != codeInternal || cres.Released {
		t.Fatalf("cancel with nil Exec: err=%v (code %q) res=%+v, want codeInternal and Released=false", err, peerCode(err), cres)
	}
	err = peerOneShot(ctx, sess, proto.PeerJobAttach, "0jsurvived01", jobAttachBody{}, nil)
	if peerCode(err) != codeInternal {
		t.Fatalf("attach with nil Exec: err=%v (code %q), want codeInternal", err, peerCode(err))
	}
}

// Review BLOCK 3: when class job A evicts a loan that is already inside
// handleJobStart (j.starting != nil, !j.started), and a second class job B is
// admitted before that start finishes, B must also inherit the starting loan
// in B.victims and wait for it in waitVictims.
func TestSecondHeldClassJobWaitsForStartingEvictedLoan(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.cfg.Accept.Rule.Hold = &proto.AcceptHold{
		CPUs: 4, Mem: 4 << 30, For: []string{"class=ci"},
		Lend: &proto.HoldLend{MaxRun: 600},
	}
	b.start()
	a.start()
	c.waitOnline("a", "b")

	bt := b.daemon().target
	loanID := "0jloanstart1"
	bt.mu.Lock()
	startingCh := make(chan struct{})
	loan := &tjob{
		ID: loanID, Origin: "a", HoldLoan: true, Rerun: true,
		starting: startingCh, started: false, ended: false,
		holdEnd: "b ended it for class job A", holdEndAt: b.daemon().now(),
		Alloc: proto.Resources{CPUs: 2, Mem: 2 << 30},
	}
	bt.jobs[loanID] = loan
	bt.mu.Unlock()

	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(5 * time.Second)
	defer cancel()
	classB := "0jclassB001"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, classB, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 2, Mem: 2 << 30},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
		Labels: map[string]string{"class": "ci"}, Facts: true,
	}, nil); err != nil {
		t.Fatalf("admit classB: %v", err)
	}

	bt.mu.Lock()
	jb := bt.jobs[classB]
	victims := append([]string(nil), jb.victims...)
	bt.mu.Unlock()
	found := false
	for _, v := range victims {
		if v == loanID {
			found = true
		}
	}
	if !found {
		t.Fatalf("classB.victims = %v, want to include starting evicted loan %s", victims, loanID)
	}

	// Clean up mock loan so shutdown is clean.
	bt.mu.Lock()
	loan.starting = nil
	loan.ended = true
	delete(bt.jobs, loanID)
	bt.mu.Unlock()
	close(startingCh)
}

// Review re-check BLOCK: a delayed job.start from an earlier released
// reservation must NOT consume a replacement reservation of the same job ID
// (rejected by slot generation mismatch and uncommitted-slot guard), and a
// job.start before slot.commit must be rejected cleanly.
func TestLateJobStartAgainstReplacementReservationRejected(t *testing.T) {
	_, a, b := twoNodes(t)
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	jid := "0jlatestart1"

	// Reservation 1: admit + acquire slot (gen 1), then release it.
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit 1: %v", err)
	}
	var acq1 slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq1); err != nil {
		t.Fatalf("slot.acquire 1: %v", err)
	}
	if acq1.SlotRef.Gen == 0 {
		t.Fatalf("expected non-zero Gen on acquire 1: %+v", acq1.SlotRef)
	}
	if err := peerOneShot(ctx, sess, proto.PeerSlotRelease, jid, nil, nil); err != nil {
		t.Fatalf("slot.release 1: %v", err)
	}

	// Reservation 2: readmit same ID + acquire new slot (gen 2), NOT committed yet.
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit 2: %v", err)
	}
	var acq2 slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq2); err != nil {
		t.Fatalf("slot.acquire 2: %v", err)
	}
	if acq2.SlotRef.Gen == acq1.SlotRef.Gen {
		t.Fatalf("expected distinct Gen on acquire 2, both got %d", acq2.SlotRef.Gen)
	}

	// Replay delayed job.start from Reservation 1 (stale Gen 1): must fail codeNoReservation!
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
		Slot: acq1.SlotRef,
	}, nil)
	if peerCode(err) != codeNoReservation {
		t.Fatalf("stale-gen start err = %v (code %q), want codeNoReservation", err, peerCode(err))
	}

	// Even with Gen 2, starting BEFORE slot.commit must fail codeBadRequest!
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
		Slot: acq2.SlotRef,
	}, nil)
	if peerCode(err) != codeBadRequest {
		t.Fatalf("uncommitted start err = %v (code %q), want codeBadRequest", err, peerCode(err))
	}

	// Even after Reservation 2 IS committed, delayed Gen 1 start must STILL fail!
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid].slotCommitted = true
	b.daemon().target.mu.Unlock()
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid, jobStartBody{
		Spec: proto.JobSpec{ID: jid, Argv: []string{"true"}},
		Slot: acq1.SlotRef,
	}, nil)
	if peerCode(err) != codeNoReservation {
		t.Fatalf("stale-gen start after commit 2 err = %v (code %q), want codeNoReservation", err, peerCode(err))
	}
	if n, _, _ := b.exec.counts(); n != 0 {
		t.Fatalf("Exec.Start ran %d times on stale/uncommitted starts!", n)
	}
}

// Review re-check BUG: when handleJobAttach's waitStart times out while
// j.starting is still open (start still in flight), it must return codeInternal
// (uncertain), never codeUnknownJob.
func TestAttachReturnsInternalWhenWaitStartTimesOutInFlight(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	// Short PrestartTimeout so waitStart returns quickly while start stays paused.
	b.timing.PrestartTimeout = 50 * time.Millisecond
	b.start()
	a.start()
	c.waitOnline("a", "b")

	bt := b.daemon().target
	jid := "0jattachwait"
	starting := make(chan struct{})
	bt.mu.Lock()
	bt.jobs[jid] = &tjob{
		ID: jid, Origin: "a", starting: starting, started: false,
		phaseCh: make(chan struct{}), reservedAt: b.daemon().now(),
	}
	bt.mu.Unlock()
	defer func() {
		bt.mu.Lock()
		delete(bt.jobs, jid)
		bt.mu.Unlock()
		close(starting)
	}()

	// waitStart bounds at PrestartTimeout + 5s, so keep a 7s ctx on the RPC.
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(8 * time.Second)
	defer cancel()
	err = peerOneShot(ctx, sess, proto.PeerJobAttach, jid, jobAttachBody{}, nil)
	if peerCode(err) != codeInternal {
		t.Fatalf("attach after timed-out waitStart err = %v (code %q), want codeInternal", err, peerCode(err))
	}
}

// Review round-3 BLOCK & NIT: older protocol-1.1 origins (pre-07ce761)
// deserialize SlotRef without Gen and send Gen == 0 in job.start. Verify:
//  1. An older origin sending Gen == 0 on the same session can start a
//     committed slot (both directly AND after a diff-time slot swap where it
//     echoes its originally acquired slot ref).
//  2. Starting with Gen == 0 BEFORE slot.commit is still rejected.
func TestOlderOriginWithoutSlotGenCanStartAndAfterDiffSwap(t *testing.T) {
	_, a, b := twoNodes(t)
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()

	// Case 1: Normal start from an older origin sending Gen == 0.
	jid1 := "0joldgen001"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid1, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit 1: %v", err)
	}
	var acq1 slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid1, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq1); err != nil {
		t.Fatalf("slot.acquire 1: %v", err)
	}
	oldRef1 := acq1.SlotRef
	oldRef1.Gen = 0 // older origin stripped unknown Gen field

	// Uncommitted Gen==0 start is still rejected.
	err = peerOneShot(ctx, sess, proto.PeerJobStart, jid1, jobStartBody{
		Spec: proto.JobSpec{ID: jid1, Argv: []string{"true"}},
		Slot: oldRef1,
	}, nil)
	if peerCode(err) != codeBadRequest {
		t.Fatalf("uncommitted Gen==0 start err = %v (code %q), want codeBadRequest", err, peerCode(err))
	}

	// After commit, a Gen==0 start with a non-matching slot index is rejected.
	b.daemon().target.mu.Lock()
	b.daemon().target.jobs[jid1].slotCommitted = true
	b.daemon().target.mu.Unlock()
	wrongSlot := oldRef1
	wrongSlot.Index += 7
	if err := peerOneShot(ctx, sess, proto.PeerJobStart, jid1, jobStartBody{
		Spec: proto.JobSpec{ID: jid1, Argv: []string{"true"}},
		Slot: wrongSlot,
	}, nil); peerCode(err) != codeNoReservation {
		t.Fatalf("wrong-slot Gen==0 start err = %v (code %q), want codeNoReservation", err, peerCode(err))
	}

	// After commit, Gen==0 on the same session starts cleanly!
	var info1 jobStreamInfo
	pc1, err := peerCall(ctx, sess, proto.PeerJobStart, jid1, jobStartBody{
		Spec: proto.JobSpec{ID: jid1, Argv: []string{"true"}},
		Slot: oldRef1,
	}, &info1)
	if err != nil {
		t.Fatalf("older origin Gen==0 committed start failed: %v", err)
	}
	pc1.Close()

	// Case 2: Diff-time slot swap where an older origin echoes its originally
	// acquired slot ref (with Gen == 0) while target adopted a replacement slot.
	jid2 := "0joldgen002"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid2, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit 2: %v", err)
	}
	var acq2 slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid2, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq2); err != nil {
		t.Fatalf("slot.acquire 2: %v", err)
	}
	swapped := proto.SlotRef{Node: "b", RepoID: "repo1", Index: 3, Path: shortDir(t), Gen: 99}
	b.daemon().target.mu.Lock()
	j2 := b.daemon().target.jobs[jid2]
	j2.Slot = &swapped
	j2.slotCommitted = true
	b.daemon().target.mu.Unlock()

	oldRef2 := acq2.SlotRef
	oldRef2.Gen = 0
	var info2 jobStreamInfo
	pc2, err := peerCall(ctx, sess, proto.PeerJobStart, jid2, jobStartBody{
		Spec: proto.JobSpec{ID: jid2, Argv: []string{"true"}},
		Slot: oldRef2,
	}, &info2)
	if err != nil {
		t.Fatalf("older origin Gen==0 start after diff swap failed: %v", err)
	}
	pc2.Close()

	// Case 3: Committed, matching Gen==0 job.start arriving on a different
	// peer session than the reservation's j.sess must be rejected with
	// codeNoReservation and execute nothing.
	startsBefore, _, _ := b.exec.counts()
	jid3 := "0joldgen003"
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, jid3, admitBody{
		Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 128 << 20},
		Runtime: proto.RuntimeNative, RepoID: "repo1",
	}, nil); err != nil {
		t.Fatalf("admit 3: %v", err)
	}
	var acq3 slotAcquireReply
	if err := peerOneShot(ctx, sess, proto.PeerSlotAcquire, jid3, slotAcquireBody{
		RepoID: "repo1", Runtime: proto.RuntimeNative,
	}, &acq3); err != nil {
		t.Fatalf("slot.acquire 3: %v", err)
	}
	b.daemon().target.mu.Lock()
	j3 := b.daemon().target.jobs[jid3]
	if j3.sess == sess {
		b.daemon().target.mu.Unlock()
		t.Fatalf("expected target j3.sess to differ from client-side sess")
	}
	j3.slotCommitted = true
	// Bind reservation to a different session so the RPC arriving on b's
	// server-side session simulates a stale-session Gen==0 replay.
	j3.sess = sess
	b.daemon().target.mu.Unlock()

	oldRef3 := acq3.SlotRef
	oldRef3.Gen = 0
	if err := peerOneShot(ctx, sess, proto.PeerJobStart, jid3, jobStartBody{
		Spec: proto.JobSpec{ID: jid3, Argv: []string{"true"}},
		Slot: oldRef3,
	}, nil); peerCode(err) != codeNoReservation {
		t.Fatalf("stale-session Gen==0 start err = %v (code %q), want codeNoReservation", err, peerCode(err))
	}
	startsAfter, _, _ := b.exec.counts()
	if startsAfter != startsBefore {
		t.Fatalf("stale-session Gen==0 start ran Exec.Start %d extra times, want 0", startsAfter-startsBefore)
	}
}
