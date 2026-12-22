package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/transport"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// prestartError: the remote placement failed before the command started;
// the job may be placed again or fall back to local (SPEC §6.1).
type prestartError struct {
	node string
	err  error
}

func (e *prestartError) Error() string { return fmt.Sprintf("%s: %v", e.node, e.err) }
func (e *prestartError) Unwrap() error { return e.err }

// stepDeadlineError marks a sync step (slot.acquire, slot.diff, the blobs,
// slot.commit) that ran out its own deadline while the job itself was not
// canceled: the node answered too slowly (a saturated disk), it is busy and
// not broken (SPEC §6.7). A refusal, a digest mismatch or a full disk is
// not one, and neither is the job's whole run ending.
type stepDeadlineError struct{ err error }

func (e *stepDeadlineError) Error() string { return e.err.Error() }
func (e *stepDeadlineError) Unwrap() error { return e.err }

// syncStepErr types err as a stepDeadlineError when a sync step's own
// context expired; parent is the job's context for the placement.
func syncStepErr(parent context.Context, err error) error {
	if err != nil && parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return &stepDeadlineError{err}
	}
	return err
}

// treeFailure marks a failed start that the job's own working tree caused,
// not the node it was placed on: this origin could not scan or send the
// tree, or the job's setup or command failed there before the command ran
// (Exit.BeforeStart of a job that failed, not of kran's infrastructure).
// It backs off that tree on that node (scheduler.TreeError), never the
// node for every other job and every other origin's tree.
type treeFailure struct{ err error }

func (e *treeFailure) Error() string { return e.err.Error() }
func (e *treeFailure) Unwrap() error { return e.err }

// scanFailure is a start on node that failed because this origin could not
// scan the job's tree. Every scan comes before this start's job.start, so the
// message says that, for whoever reads it as the job's end. It claims nothing
// about the job as a whole: the node's answer that the job already runs there
// comes only at admission, after the first scan; and a job kran started
// before (SPEC §6.1 step 8) says so.
func scanFailure(err error, node string, attempt int) error {
	ran := fmt.Sprintf("this start never asked %s to run the command, so it ran nothing", node)
	if attempt > 1 {
		ran += fmt.Sprintf(" (it is attempt %d: an earlier attempt of the job had been started)", attempt)
	}
	return &treeFailure{fmt.Errorf("scan workspace: %w; %s", err, ran)}
}

// evictedError: the job ran on lent memory and kran's lending ended it
// there (proto.Exit.Evicted, SPEC §6.3). The driver starts it again where
// its caller allows (rerunEvicted), else records the exit.
//
// lost: the job had started and is lost for good (its node did not come
// back within the lease or the announced hand-over, or no longer knew it);
// the target has stopped it or never had it any more. The driver handles it
// like an eviction (rerunLost): started again where the caller allows,
// else recorded as kran's.
type evictedError struct {
	exit proto.Exit
	lost bool
}

func (e *evictedError) Error() string {
	if e.lost {
		return "lost on " + e.exit.Node + ": " + e.exit.Reason
	}
	return "evicted on " + e.exit.Node + ": " + e.exit.Reason
}

// runRemote runs phases a–d of SPEC §6.1 on the placed node and then
// follows the job. It returns nil once the job is terminal (or the daemon
// stops), or a *prestartError.
func (d *Daemon) runRemote(ctx context.Context, e *jobEntry, p scheduler.Placement) error {
	node := p.Node
	job := e.snapshot()
	spec := job.Spec
	// The job's ID there: its own, or its attempt's after kran's lending
	// ended an earlier one (SPEC §6.1 step 8).
	rid := proto.AttemptJobID(e.id, job.Attempt)
	fail := func(err error) error { return &prestartError{node: node, err: err} }

	pctx, pcancel := context.WithCancel(ctx)
	defer pcancel()
	go func() {
		select {
		case <-e.cancelCh:
			pcancel()
		case <-pctx.Done():
		}
	}()
	rpc := func(timeout time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(pctx, timeout)
	}

	sess, releaseSess, err := d.peers.borrowSession(node)
	if err != nil {
		return fail(err)
	}
	release := releaseSess
	defer func() { release() }()
	e.sendFrame(proto.FrameDecision, proto.Decision{
		JobID: e.id, Mode: "remote", Node: node, Runtime: p.Runtime, Reason: p.Reason, Estimate: job.Estimate,
		StdinLimit: e.stdinLimit(),
	})

	// The workspace is scanned before the target is asked for room: a
	// scan holds nothing there, so a slow one (a loaded origin, a large
	// tree) cannot outlast the reservation (ReservationTTL), which a
	// target lets go without job.start (2026-11-27: a scan of over 30 s on
	// a loaded origin, and a job pinned to its target ended with 125).
	e.setState(proto.JobSyncing, "syncing to "+node)
	e.phase(proto.Phase{State: proto.JobSyncing, Message: "scanning workspace"})
	if d.deps.Scanner == nil {
		return fail(errors.New("this node cannot scan workspaces"))
	}
	syncStart := d.now()
	// A scan that takes long (a loaded origin, a large tree) says so in
	// the job's waiting line instead of nothing.
	scanCtx, scanDone := context.WithCancel(pctx)
	scanTick := time.NewTicker(time.Second)
	go watchScan(scanCtx, e, syncStart, scanTick.C, d.now)
	m, err := d.deps.Scanner.Scan(pctx, spec.Workspace, spec.SyncInclude, spec.SyncExclude)
	scanDone()
	scanTick.Stop()
	scanSecs := d.now().Sub(syncStart).Seconds()
	if err != nil {
		return fail(scanFailure(err, node, job.Attempt))
	}
	// If the peer closed the borrowed session during the local scan (for
	// example an inbound peer whose dialer promoted and retired the old link
	// before admission), pick up the replacement session cleanly.
	if sess.Err() != nil {
		if s2, rel2, berr := d.peers.borrowSession(node); berr == nil {
			release()
			sess, release = s2, rel2
		}
	}
	repoID := m.RepoID
	if repoID == "" {
		repoID = spec.Workspace.RepoID
	}

	admit := admitBody{Origin: d.self, Alloc: p.Alloc, Runtime: p.Runtime,
		Duration: job.Estimate.Duration, RepoID: spec.Workspace.RepoID, Owner: spec.Owner, Argv: spec.Argv,
		Facts: true, Labels: admitLabels(d, spec.Labels), Node: spec.Req.Node,
		Firm: spec.Req.Firm, LearnedMem: job.Estimate.LearnedMem, MemCurve: job.Estimate.MemCurve, NoDocker: spec.Req.NoDocker, Rerun: spec.MayBorrow(),
		HoldLoan: p.HoldLoan, HoldEvicted: spec.Req.HoldEvicted,
		HoldEvictedRan: spec.Req.HoldEvictedRan, Priority: spec.Priority, Needs: spec.Req.Needs,
		WaitedS: waitedSince(d.now(), job.QueuedAt)}
	actx, cancel := rpc(30 * time.Second)
	err = peerOneShot(actx, sess, proto.PeerAdmit, rid, admit, nil)
	cancel()
	// If the session closed right as job.admit went out (e.g. a peer retired
	// an old inbound session after fast-link promotion while we scanned) and a
	// replacement session is already active, retry admission transparently on
	// the replacement. targetSide.admit is idempotent for (origin, rid).
	if err != nil && peerCode(err) == "" && pctx.Err() == nil {
		if s2, rel2, berr := d.peers.borrowSession(node); berr == nil {
			if s2 != sess {
				release()
				sess, release = s2, rel2
				actx, cancel = rpc(30 * time.Second)
				err = peerOneShot(actx, sess, proto.PeerAdmit, rid, admit, nil)
				cancel()
			} else {
				rel2()
			}
		}
	}
	if peerCode(err) == codeJobStarted {
		// Restarted before we persisted the start: it runs; follow it.
		e.mu.Lock()
		e.started = true
		e.mu.Unlock()
		release()
		return d.followRemote(ctx, e, p, nil, nil, nil)
	}
	if err != nil {
		return fail(fmt.Errorf("admission: %w", err))
	}
	abandon := func() {
		// Free the reservation and slot right away instead of waiting for
		// the target's TTL.
		cctx, c := context.WithTimeout(d.lifetime(), 5*time.Second)
		defer c()
		peerOneShot(cctx, sess, proto.PeerJobCancel, rid, nil, nil)
	}
	abandonBG := func() {
		rel := d.peers.retainSession(node, sess)
		go func() {
			defer rel()
			abandon()
		}()
	}
	// leave abandons the placement before job.start was sent. A canceled
	// job ends now and frees the target in the background: over a stalled
	// link the call can hang until the link is declared dead. A job that
	// may be placed again waits, so a late cancel cannot reach its next
	// admission.
	leave := func() {
		if c, _, _ := e.canceled(); c {
			abandonBG()
			return
		}
		abandon()
	}

	// On macOS the first container job prepares the runtime while it
	// acquires a slot, on Linux when it starts: say why it takes a while.
	d.noteFirstUse(e, node, p.Runtime)
	var acq slotAcquireReply
	sctx, cancel := rpc(d.t.SlotWait + 10*time.Second)
	err = peerOneShot(sctx, sess, proto.PeerSlotAcquire, rid,
		slotAcquireBody{RepoID: repoID, Hint: spec.Workspace.Root, Runtime: p.Runtime}, &acq)
	slot := acq.SlotRef
	cancel()
	if err != nil {
		leave()
		return fail(fmt.Errorf("workspace slot: %w", syncStepErr(pctx, err)))
	}

	// A file written while it is sent (a log, a build output) changed
	// since the scan, or went: scan again and send the difference, a few
	// times. A file a scan no longer lists is gone only when the next scan
	// agrees (absent in two scans in a row): one caught in the middle of an
	// unlink-then-create replace (an editor's save, `go build -o`) comes
	// back, and the job must not run without it (review F-4). Until then
	// that scan counts as the tree still moving: nothing is sent from it.
	var plan proto.SyncPlan
	var sent int64
	prev := m
	var dropped []string // the last scan no longer lists them; not yet gone
	var gone []string    // absent in two scans in a row: sent without them
	for attempt := 1; ; attempt++ {
		if attempt > 1 {
			e.phase(proto.Phase{State: proto.JobSyncing, Message: "files changed or went while sending; scanning again"})
			// The target holds room for the job now: this scan waits for no slot.
			next, serr := d.deps.Scanner.Scan(workspace.Urgent(pctx), spec.Workspace, spec.SyncInclude, spec.SyncExclude)
			if serr != nil {
				leave()
				return fail(scanFailure(serr, node, job.Attempt))
			}
			listed := manifestPaths(next)
			for _, p := range dropped {
				if !listed[p] {
					gone = append(gone, p)
				}
			}
			dropped = droppedPaths(prev, listed)
			prev = next
			if len(dropped) > 0 {
				err = fmt.Errorf("%s went from one scan to the next: %w", namesWords(dropped), workspace.ErrBlobGone)
				if attempt == syncAttempts || pctx.Err() != nil {
					break
				}
				continue // the tree still moves: scan again before sending
			}
			m = next
		}
		plan, err = d.remoteDiff(pctx, sess, rid, node, acq.Sync, m)
		if err == nil {
			if plan.Slot.Path != "" || plan.Slot.Gen != 0 {
				slot = plan.Slot
			}
			var n int64
			n, err = d.uploadBlobs(pctx, sess, e, node, m, plan)
			sent += n
		}
		if err == nil || attempt == syncAttempts || !workspace.BlobMoved(err) || pctx.Err() != nil {
			break
		}
	}
	if err == nil && len(gone) > 0 {
		files := "1 file"
		if len(gone) > 1 {
			files = fmt.Sprintf("%d files", len(gone))
		}
		e.notice("warn", fmt.Sprintf("sent without %s that went while the tree was scanned: %s", files, namesWords(gone)))
	}
	if err != nil {
		leave()
		if workspace.BlobMoved(err) && pctx.Err() == nil {
			// The working tree kept moving under the sync, scan after
			// scan: the tree's, never the node's (it is fine, nothing ran).
			return fail(&treeFailure{&treeMovedError{node: node, scans: syncAttempts, err: err}})
		}
		return fail(fmt.Errorf("sync: %w", syncStepErr(pctx, err)))
	}
	if !plan.Committed { // a 1.1 target that had every blob already committed
		e.phase(proto.Phase{State: proto.JobSyncing, Message: "updating the workspace on " + node, Progress: 1})
		cctx, cancel := rpc(d.t.PrestartTimeout)
		err = peerOneShot(cctx, sess, proto.PeerSlotCommit, rid, nil, nil)
		cancel()
		if err != nil {
			leave()
			return fail(fmt.Errorf("sync: %w", syncStepErr(pctx, err)))
		}
	}
	syncSecs := d.now().Sub(syncStart).Seconds()
	tree := m.Digest()
	e.update(func(j *proto.Job) {
		j.Tree = tree
		j.Usage.ScanSeconds = scanSecs
		j.Usage.SyncBytes = sent
		j.Usage.SyncSeconds = syncSecs
	})

	spec.ID = rid
	if job.Attempt > 1 {
		// Which start of the job this is (SPEC §6.1 step 8).
		env := make(map[string]string, len(spec.Env)+1)
		for k, v := range spec.Env {
			env[k] = v
		}
		env["KRAN_ATTEMPT"] = strconv.Itoa(job.Attempt)
		spec.Env = env
	}
	// kran run must still be there when the job starts: one that lost its
	// session before it saw the decision runs the command itself, and one
	// that reconnects reattaches (SPEC §6.1). The session's end cancels
	// the job if it does not come back.
	if err := e.waitAttached(pctx); err != nil {
		abandon()
		return fail(fmt.Errorf("start: %w", err))
	}
	d.noteFirstUse(e, node, p.Runtime)
	stctx, cancel := rpc(d.t.PrestartTimeout)
	var info jobStreamInfo
	pc, err := peerCall(stctx, sess, proto.PeerJobStart, rid, jobStartBody{
		Spec: spec, Slot: slot, Runtime: p.Runtime, Alloc: p.Alloc, Origin: d.self,
	}, &info)
	if pc != nil {
		pc.stdinWindow = info.StdinWindow
	}
	cancel()
	if err == nil && len(info.EnvDropped) > 0 {
		e.notice("warn", envAllowNotice(node, info.EnvDropped))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil // the daemon stops; a restarted one settles it
		}
		if c, _, _ := e.canceled(); c {
			// Canceled while it started: stop it there, whatever it did.
			abandonBG()
			return fail(fmt.Errorf("start: %w", err))
		}
		if c := peerCode(err); c == codeRefused || c == codeBusy {
			// The target's accept rule refused the job before starting
			// anything (SPEC §6.11), or it is busy (a job of the held class
			// whose ended loans still run, SPEC §6.12): nothing started;
			// place it again.
			return fail(fmt.Errorf("start: %w", err))
		}
		// The target may have started the job although its answer was
		// lost (a timeout under load, a dropped connection): ask it before
		// the job runs anywhere else.
		d.logf("job %s: job.start on %s: %v; asking %s whether the job started", e.id, node, err, node)
		release()
		ferr := d.followRemote(ctx, e, p, nil, nil, nil)
		var pe *prestartError
		if errors.As(ferr, &pe) {
			return fail(fmt.Errorf("start: %w", err))
		}
		return ferr
	}
	if c, _, _ := e.canceled(); c {
		// Canceled while starting: stop it right away.
		e.outbox.put(proto.FrameSignal, mustJSON(proto.Signal{Name: "TERM"}))
	}
	e.setState(proto.JobSetup, "")
	return d.followRemote(ctx, e, p, pc, sess, release)
}

// scanNoticeAfter: a scan of the working tree that has run this long is
// named in the job's waiting line (watchScan).
const scanNoticeAfter = 3 * time.Second

// watchScan names a long scan of the job's working tree in its phase and
// reason, "scanning the working tree (12s so far)", at every tick from
// scanNoticeAfter on, until ctx ends (the scan is done). now is the
// daemon's clock.
func watchScan(ctx context.Context, e *jobEntry, start time.Time, ticks <-chan time.Time, now func() time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
		if ctx.Err() != nil {
			return
		}
		el := now().Sub(start)
		if el < scanNoticeAfter {
			continue
		}
		msg := fmt.Sprintf("scanning the working tree (%s so far)", el.Round(time.Second))
		e.phase(proto.Phase{State: proto.JobSyncing, Message: msg})
		e.update(func(j *proto.Job) { j.Reason = msg })
	}
}

// noteFirstUse reports the setup phase while a node builds its container
// runtime for the first time (proto.Runtime.FirstUse).
func (d *Daemon) noteFirstUse(e *jobEntry, node string, rt proto.RuntimeKind) {
	if rt != proto.RuntimeContainer {
		return
	}
	p := d.peers.get(node)
	if p == nil {
		return
	}
	if r := runtimeInfo(p.nodeState().Info, rt); r != nil && r.FirstUse {
		e.phase(proto.Phase{State: proto.JobSetup, Message: "preparing the Linux runtime on " + node + " (first use, some minutes)"})
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// followRemote streams the started job until it exits, reattaching after
// connection loss within the lease window. pc may be nil (attach first).
// sess is the session backing pc (so StreamSilence closes only that exact
// session, never a promoted replacement), and releaseSess releases its borrow
// once pc closes. It returns a *prestartError only if the connection was lost
// for good before the command started running.
func (d *Daemon) followRemote(ctx context.Context, e *jobEntry, p scheduler.Placement, pc *peerConn, sess transport.Session, releaseSess func()) error {
	defer func() {
		if releaseSess != nil {
			releaseSess()
		}
	}()
	node := p.Node
	e.mu.Lock()
	e.streaming = true
	e.mu.Unlock()
	lastContact := d.now()
	settles := 0
	var droppedAt time.Time // when the job stream was lost, until it is attached again
	for {
		if pc == nil {
			var err error
			pc, sess, releaseSess, err = d.reattachRemote(ctx, e, node, lastContact)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				e.mu.Lock()
				running := e.started
				e.mu.Unlock()
				if !running {
					// Only the target can tell whether the command started
					// (its running phase may be lost on the way): fall back
					// only when it confirms the job never will (SPEC §6.1).
					switch d.settleOnTarget(node, e.rid()) {
					case settleReleased:
						return &prestartError{node: node, err: err}
					case settleStarted:
						if settles++; settles < 3 {
							lastContact = d.now()
							continue // it started after all: follow it
						}
					}
					if c, _, _ := e.canceled(); c {
						d.finishCanceledBeforeStart(e)
						return nil
					}
					e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Node: node,
						Reason: fmt.Sprintf("%v; the job may have started on %s before contact was lost, so kran did not run it here too (check: kran logs %s)", err, node, e.id)})
					return nil
				}
				state := proto.JobInfraErr
				if peerCode(err) == codeUnknownJob {
					state = proto.JobLost
				}
				if c, _, _ := e.canceled(); c {
					e.finish(proto.Exit{Code: proto.ExitInfra, State: state, Node: node, Reason: err.Error()})
					return nil
				}
				if peerCode(err) == codeUnknownJob {
					// The target answers that it has no such job: the old
					// attempt is gone there, which is the confirmation a
					// rerun needs (never a mere timeout).
					return &evictedError{lost: true, exit: proto.Exit{Code: proto.ExitInfra, State: state, Node: node, Reason: err.Error()}}
				}
				// No answer from the target before the give-up point: it
				// may still run the job (a hand-over, a lease that was
				// renewed). kran does not run it again; it asks the node
				// to stop it, and the end is kran's (125).
				go d.cancelOnTarget(node, e.rid())
				e.finish(proto.Exit{Code: proto.ExitInfra, State: state, Node: node,
					Reason: err.Error() + "; the node did not confirm that it stopped the job, so kran did not start it again (it was asked to stop it)"})
				return nil
			}
			e.update(func(j *proto.Job) { j.Reason = j.PlaceReason }) // reconnected
			if !droppedAt.IsZero() {
				e.notice("info", linkDropLine(node, d.now().Sub(droppedAt)))
				droppedAt = time.Time{}
			}
		}
		res := d.pumpJob(ctx, e, node, sess, pc, &lastContact)
		pc.Close()
		pc = nil
		sess = nil
		if releaseSess != nil {
			releaseSess()
			releaseSess = nil
		}
		switch {
		case res.exit != nil:
			x := *res.exit
			canceled, reason, _ := e.canceled()
			if canceled {
				x.State = proto.JobCanceled
				x.Reason = reason
			}
			if !canceled && x.BeforeStart && x.State != proto.JobCanceled {
				// The target says nothing of the command ran (setup failed,
				// command not found there, runtime not ready): a local run
				// may still work (SPEC §6.1). A job that failed there (its
				// setup, its command) is its tree's; one kran's
				// infrastructure failed (runtime not ready) the node's.
				err := errors.New(firstNonEmpty(x.Reason, "the job did not start"))
				if x.State == proto.JobFailed {
					err = &treeFailure{err}
				}
				return &prestartError{node: node, err: err}
			}
			if x.State == proto.JobInfraErr || x.State == proto.JobLost {
				e.mu.Lock()
				running := e.started
				e.mu.Unlock()
				// Fall back only when the target confirms that nothing of
				// the command ran: a running phase can be missed across a
				// reconnect, and running the job twice is worse than 125.
				if !running && x.BeforeStart {
					// Setup failed on the target: the command never ran.
					return &prestartError{node: node, err: errors.New(firstNonEmpty(x.Reason, "setup failed"))}
				}
				x.Code = proto.ExitInfra
				if running && x.State == proto.JobLost && !canceled {
					// The supervisor ended the job for lack of a heartbeat
					// (or was gone after a restart): it is surely stopped.
					if x.Node == "" {
						x.Node = node
					}
					return &evictedError{lost: true, exit: x}
				}
			}
			if x.Evicted && !canceled {
				// kran's lending ended it, not the command (SPEC §6.1 step 8).
				if x.Node == "" {
					x.Node = node
				}
				return &evictedError{exit: x}
			}
			e.finish(x)
			return nil
		case ctx.Err() != nil:
			return nil
		default:
			d.logf("job %s: lost the stream to %s: %v; reattaching", e.id, node, res.err)
			e.update(func(j *proto.Job) { j.Reason = "lost connection to " + node + "; reconnecting" })
			// One line, once the job is attached again (below): a drop
			// that heals is not an error.
			// The gap counts from the last sign of life, not from the moment
			// the silence limit noticed it.
			if droppedAt.IsZero() {
				droppedAt = lastContact // the reader has ended: no race
			}
		}
	}
}

// linkDropLine is what the caller reads after a link drop that healed.
func linkDropLine(node string, gap time.Duration) string {
	return fmt.Sprintf("link to %s dropped for %d s, reattached", node, int(gap.Round(time.Second)/time.Second))
}

// syncAttempts bounds the scans of one sync when files change or go while
// they are sent: the first scan and at most two scans again.
const syncAttempts = 3

// treeMovedError: files of the job's working tree changed or went while
// they were sent, in every one of the sync's scans. Nothing ran on node and
// nothing is wrong with it; a run once the tree holds still will do.
type treeMovedError struct {
	node  string
	scans int
	err   error
}

func (e *treeMovedError) Error() string {
	return fmt.Sprintf("the job's working tree kept changing while it was sent to %s (%d scans; the last: %v); nothing ran there and %s is fine: run the job again once the tree holds still",
		e.node, e.scans, e.err, e.node)
}
func (e *treeMovedError) Unwrap() error { return e.err }

type settleResult int

const (
	settleUnknown  settleResult = iota // no answer, or one that proves nothing
	settleReleased                     // the target confirms the job never started and now cannot
	settleStarted                      // the job started there (it is being stopped)
)

// settleOnTarget cancels a job on its target and reports what the target
// says about it (job.cancel answers with a jobCancelResult).
func (d *Daemon) settleOnTarget(node, id string) settleResult {
	ctx, cancel := context.WithTimeout(d.lifetime(), min(d.t.LeaseTTL, 30*time.Second))
	defer cancel()
	s, release, err := d.peers.borrowWaitSession(ctx, node)
	if err != nil {
		return settleUnknown
	}
	defer release()
	var res jobCancelResult
	if err := peerOneShot(ctx, s, proto.PeerJobCancel, id, nil, &res); err != nil {
		return settleUnknown
	}
	switch {
	case res.Released:
		return settleReleased
	case res.Started:
		return settleStarted
	}
	return settleUnknown // a target without the answer (older kran)
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// giveUpAt is when the origin stops asking a node it lost contact with: not
// before the target has surely stopped the job, which is the target's kill
// point (its lease counted from the last time the origin may have renewed
// it, that is the last frame seen or the last attach sent, or the hand-over
// the node announced, kept until an attach succeeds) plus KillGrace, and a
// little more (LeaseGrace, at least one heartbeat). Even then the job is
// not started again unless the target says it is gone (rerunLost).
func (d *Daemon) giveUpAt(node string, last time.Time) time.Time {
	margin := d.t.KillGrace + max(d.t.LeaseGrace, d.t.Heartbeat)
	ttl := d.t.LeaseTTL
	if p := d.peers.get(node); p != nil {
		// A target with a longer lease than ours (a newer kran) is waited
		// for as long as its own supervisors wait.
		ttl = max(ttl, time.Duration(p.nodeState().Info.LeaseTTLSeconds*float64(time.Second)))
	}
	at := last.Add(ttl + margin)
	if away := d.peers.awayUntil(node); !away.IsZero() {
		if h := away.Add(margin); h.After(at) {
			at = h
		}
	}
	return at
}

// reattachRemote reopens the job stream at the current output offset,
// retrying until the give-up point (giveUpAt). The point is asked again on
// every try: a node that announces a restart moves it, and so does an attach
// sent, which may have renewed the lease although its answer was lost.
func (d *Daemon) reattachRemote(ctx context.Context, e *jobEntry, node string, lastContact time.Time) (*peerConn, transport.Session, func(), error) {
	var lastErr error
	started := d.now()
	sent := lastContact
	for {
		deadline := d.giveUpAt(node, sent)
		if !d.now().Before(deadline) {
			msg := fmt.Sprintf("lost contact with %s for %s; the job may have been stopped there (its lease expired)", node, d.now().Sub(started).Round(time.Second))
			if lastErr != nil {
				msg += fmt.Sprintf(" (last error: %v)", lastErr)
			}
			return nil, nil, nil, errors.New(msg)
		}
		actx, cancel := context.WithDeadline(ctx, deadline)
		sess, release, err := d.peers.borrowWaitSession(actx, node)
		if err != nil {
			cancel()
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		cctx, c2 := context.WithTimeout(actx, 10*time.Second)
		var info jobStreamInfo
		prevSent := sent
		sent = d.now() // the attach may reach the target and renew its lease
		pc, err := peerCall(cctx, sess, proto.PeerJobAttach, e.rid(), jobAttachBody{Offset: e.targetOffset()}, &info)
		c2()
		cancel()
		if err == nil {
			pc.stdinWindow = info.StdinWindow
			d.peers.clearAway(node)
			d.logf("job %s: reattached to %s at offset %d", e.id, node, e.targetOffset())
			return pc, sess, release, nil
		}
		release()
		if peerCode(err) != "" {
			sent = prevSent // the node answered an error: it renewed nothing
		}
		if peerCode(err) == codeUnknownJob {
			return nil, nil, nil, &peerError{Code: codeUnknownJob, Msg: fmt.Sprintf("%s no longer knows the job; it probably restarted and lost it: %v", node, err)}
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, nil, nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

type pumpResult struct {
	exit *proto.Exit
	err  error
}

// pumpJob moves frames on one job stream until it ends.
func (d *Daemon) pumpJob(ctx context.Context, e *jobEntry, node string, sess transport.Session, pc *peerConn, lastContact *time.Time) pumpResult {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan pumpResult, 2)
	silent := make(chan struct{})
	readerDone := make(chan struct{})
	// With flow control, input waits for the target's first report on this
	// stream (it says from where kran run must send).
	var inputReady atomic.Bool
	inputReady.Store(!e.targetStream(pc.stdinWindow))

	// Target → origin.
	go func() {
		defer close(readerDone)
		for {
			pc.SetReadDeadline(time.Now().Add(d.t.StreamSilence))
			t, p, err := pc.readFrame()
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					close(silent)
					err = fmt.Errorf("%s sent nothing for %s", node, d.t.StreamSilence)
				}
				results <- pumpResult{err: err}
				return
			}
			now := d.now()
			e.mu.Lock()
			*lastContact = now
			e.mu.Unlock()
			switch t {
			case proto.FrameStdout, proto.FrameStderr:
				if err := e.spool.appendData(t, p); err != nil {
					d.logf("job %s: %v", e.id, err)
				}
			case proto.FramePhase:
				var ph proto.Phase
				if json.Unmarshal(p, &ph) != nil {
					continue
				}
				starts := ph.State == proto.JobRunning && !e.runs()
				d.onRemotePhase(e, node, ph)
				e.phase(ph)
				if starts {
					// Behind the running phase and before the command's
					// first byte (SPEC §6.14).
					d.sayLoopback(e, node)
				}
			case pfStdinCredit:
				var r stdinReport
				if json.Unmarshal(p, &r) != nil {
					continue
				}
				first := !inputReady.Load()
				e.targetReport(r, first, node)
				if first {
					inputReady.Store(true)
					e.outbox.wake()
				}
			case proto.FrameExit:
				var x proto.Exit
				if err := json.Unmarshal(p, &x); err != nil {
					results <- pumpResult{err: fmt.Errorf("bad exit frame: %w", err)}
					return
				}
				if ranUnannounced(x) && !e.runs() {
					d.sayLoopback(e, node)
				}
				results <- pumpResult{exit: &x}
				return
			}
		}
	}()

	// Origin → target: heartbeats every Heartbeat, queued stdin/resize/
	// signals, and the cancel sequence (TERM, then KILL after KillGrace).
	go func() {
		tk := time.NewTicker(d.t.Heartbeat)
		defer tk.Stop()
		cancelCh := e.cancelCh
		var killAt <-chan time.Time
		send := func(t proto.FrameType, p []byte) bool {
			pc.SetWriteDeadline(time.Now().Add(d.t.StreamSilence))
			if err := pc.writeFrame(t, p); err != nil {
				results <- pumpResult{err: fmt.Errorf("write to %s: %w", node, err)}
				return false
			}
			return true
		}
		if !send(proto.FrameHeartbeat, nil) {
			return
		}
		for {
			// One frame at a time: a signal queued while input is being
			// written goes out next.
			for f, ok := e.outbox.next(inputReady.Load()); ok; f, ok = e.outbox.next(inputReady.Load()) {
				if !send(f.t, f.p) {
					e.outbox.unget(f)
					return
				}
			}
			select {
			case <-pctx.Done():
				return
			case <-tk.C:
				if !send(proto.FrameHeartbeat, nil) {
					return
				}
			case <-e.outbox.notify:
			case <-cancelCh:
				cancelCh = nil
				_, _, sig := e.canceled()
				if sig == "" || sig == "INT" {
					sig = "TERM"
				}
				if !send(proto.FrameSignal, mustJSON(proto.Signal{Name: sig})) {
					return
				}
				killAt = time.After(d.t.KillGrace)
			case <-killAt:
				killAt = nil
				if !send(proto.FrameSignal, mustJSON(proto.Signal{Name: "KILL"})) {
					return
				}
			}
		}
	}()

	var res pumpResult
	select {
	case res = <-results:
	case <-ctx.Done():
		res = pumpResult{err: ctx.Err()}
	}
	// The caller reattaches at the spool's output offset: nothing may be
	// appended from this stream once we return.
	pc.Close()
	<-readerDone
	select {
	case <-silent:
		// Silence on a stream means its session is most likely half-open;
		// drop that exact session (never a replacement session that already
		// superseded it via fast-link promotion).
		if sess != nil {
			sess.Close()
		}
	default:
	}
	return res
}

// ranUnannounced reports an exit that says the command ran: a short one that
// printed nothing may end before its running phase went out.
func ranUnannounced(x proto.Exit) bool {
	return !x.BeforeStart && (x.State == proto.JobSucceeded || x.State == proto.JobFailed)
}

func (d *Daemon) onRemotePhase(e *jobEntry, node string, ph proto.Phase) {
	switch ph.State {
	case proto.JobRunning:
		e.mu.Lock()
		first := !e.started
		e.started = true
		e.mu.Unlock()
		if first {
			e.setState(proto.JobRunning, "")
			d.peers.recordSuccess(node)
		}
	case proto.JobSetup:
		e.setState(proto.JobSetup, firstNonEmpty(ph.Message, "setup on "+node))
	}
}

// admitLabels are the labels admit sends (all of them, except in tests of
// a misbehaving origin).
func admitLabels(d *Daemon, l map[string]string) map[string]string {
	if d.admitHidesLabels {
		return nil
	}
	return l
}

// envAllowNoticeMax: names the notice of a target's accept.env_allow lists
// at most, as the client's own line of names kept home (SPEC §6.5).
const envAllowNoticeMax = 12

// envAllowNotice is the client's line for the forwarded variables node
// dropped by its accept.env_allow: names only, at most envAllowNoticeMax.
func envAllowNotice(node string, names []string) string {
	more := ""
	if len(names) > envAllowNoticeMax {
		more = fmt.Sprintf(" and %d more (%s's log names them all)", len(names)-envAllowNoticeMax, node)
		names = names[:envAllowNoticeMax]
	}
	return fmt.Sprintf("%s lets in only the forwarded variables its accept.env_allow lists; the job runs there without %s%s", node, strings.Join(names, ", "), more)
}

// manifestPaths is the set of paths a manifest lists.
func manifestPaths(m *proto.Manifest) map[string]bool {
	out := make(map[string]bool, len(m.Entries))
	for _, e := range m.Entries {
		out[e.Path] = true
	}
	return out
}

// droppedPaths is what prev lists and listed does not, sorted.
func droppedPaths(prev *proto.Manifest, listed map[string]bool) []string {
	var out []string
	for _, e := range prev.Entries {
		if !listed[e.Path] {
			out = append(out, e.Path)
		}
	}
	sort.Strings(out)
	return out
}

// namesWords names paths, the first few by name: "a, b, c and 4 more".
func namesWords(paths []string) string {
	const shown = 3
	if len(paths) <= shown {
		return strings.Join(paths, ", ")
	}
	return strings.Join(paths[:shown], ", ") + fmt.Sprintf(" and %d more", len(paths)-shown)
}
