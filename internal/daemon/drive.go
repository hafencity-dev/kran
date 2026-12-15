package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/workspace"
)

type driveMode int

const (
	driveFresh driveMode = iota
	driveResubmit
	driveRestoreLocal
	driveRestoreRemote
)

func (m driveMode) String() string {
	return [...]string{"fresh", "queued again", "waiting for its kran run", "reattaching to the target"}[m]
}

var errStopping = errors.New("daemon stopping")

// submit registers a new job from a run session.
func (d *Daemon) submit(spec proto.JobSpec) (*jobEntry, error) {
	if len(spec.Argv) == 0 {
		return nil, errors.New("empty command")
	}
	if spec.ID == "" || !validID(spec.ID) || d.jobs.get(spec.ID) != nil {
		spec.ID = d.ids.next(d.now())
	}
	if spec.SubmittedAt.IsZero() {
		spec.SubmittedAt = d.now().UTC()
	}
	if spec.Req.OS == "" {
		spec.Req.OS = proto.OSSame
	}
	if spec.Req.Prefer == "" {
		spec.Req.Prefer = proto.PreferAuto
	}
	if spec.OriginEnv == nil {
		spec.OriginEnv = originEnv(d.nodeInfo().Runtimes)
	}
	fp := d.deps.Est.Fingerprint(&spec)
	est := d.deps.Est.Estimate(&spec, fp, d.nodeInfo().CPUs)
	job := proto.Job{
		Spec:        spec,
		State:       proto.JobQueued,
		Estimate:    est,
		Fingerprint: fp,
		QueuedAt:    d.now().UTC(),
		Origin:      d.self,
	}
	sp, err := openSpool(filepath.Join(d.deps.Dirs.spoolDir(), spec.ID))
	if err != nil {
		return nil, fmt.Errorf("create output spool: %w", err)
	}
	e := d.jobs.newEntry(job, sp)
	d.jobs.add(e)
	e.mu.Lock()
	e.persistLocked()
	d.bus.publish(proto.EventJob, publicJob(cloneJob(e.job)))
	e.mu.Unlock()
	return e, nil
}

func (d *Daemon) startDriver(e *jobEntry, mode driveMode) {
	d.goLoop(func(ctx context.Context) { d.drive(ctx, e, mode) })
}

// testBeforeDrive: tests: runs as a job's driver starts, before it looks at
// the job (holds a restored job in the window before its driver ran).
var testBeforeDrive atomic.Pointer[func(id string)]

// drive owns a job from submission to its terminal state.
func (d *Daemon) drive(ctx context.Context, e *jobEntry, mode driveMode) {
	defer func() {
		if r := recover(); r != nil {
			d.logf("job %s: driver panic: %v", e.id, r)
			e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: fmt.Sprintf("kran failed: %v", r)})
		}
	}()
	if h := testBeforeDrive.Load(); h != nil {
		(*h)(e.id)
	}
	switch mode {
	case driveRestoreLocal:
		d.restoreLocal(ctx, e)
		return
	case driveRestoreRemote:
		job := e.snapshot()
		p := scheduler.Placement{JobID: e.id, Node: job.Node, Runtime: job.Runtime, Alloc: job.Alloc}
		// The new scheduler does not know it: its room there stays taken
		// until it ends (finish releases it).
		d.deps.Sched.Restore(&job, p)
		e.mu.Lock()
		e.placed = true
		e.mu.Unlock()
		if job.State != proto.JobRunning {
			// The command had not started (setup on the target). Its kran
			// run reattaches (SPEC §6.1); until it does, no heartbeat goes
			// to the target, whose supervisor starts the command only
			// after one. Without its kran run the job is canceled there.
			wait := d.reconnectWait()
			if !d.waitForCLIFor(ctx, e, wait) {
				if ctx.Err() == nil && !e.ended() {
					d.logCLIWaitEnd(e, wait, false)
					e.requestCancel("its kran run did not reconnect after the daemon restarted", "TERM")
					d.cancelOnTarget(job.Node, e.rid())
					d.finishCanceledBeforeStart(e)
				}
				return
			}
		} else {
			// Heartbeats must resume at once (the target's lease is short);
			// the CLI gets the whole of its redial window (CLIReconnectWait)
			// to come back: the job runs meanwhile, and a kran run that is
			// still redialing must find it.
			go d.cancelWithoutCLI(ctx, e)
		}
		if err := d.followRemote(ctx, e, p, nil, nil, nil); err != nil {
			var pe *prestartError
			if errors.As(err, &pe) {
				// The target says nothing of the command ran: the
				// reattached kran run may run it itself.
				d.unplaceable(e, pe.Error())
				return
			}
			var ev *evictedError
			if errors.As(err, &ev) {
				if ticket, ok := d.rerunEnded(e, ev); ok {
					d.place(ctx, e, ticket)
				}
				return
			}
			e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: err.Error()})
		}
		return
	case driveResubmit:
		prev := e.snapshot()
		// Stopped while the job was set up on its target: job.start may
		// have gone out. That is settled there before the job is placed
		// anywhere else.
		unsettled := prev.State == proto.JobSyncing && !prev.Local && prev.Node != "" && prev.Node != d.self
		if !unsettled {
			e.setState(proto.JobQueued, "queued again after a daemon restart")
		}
		// A kran run that lost us before its job was placed runs the
		// command itself: placing it again without a reattached CLI would
		// run it twice.
		wait := d.reconnectWait()
		if !d.waitForCLIFor(ctx, e, wait) {
			if ctx.Err() != nil || e.ended() {
				return
			}
			d.logCLIWaitEnd(e, wait, false)
			e.requestCancel("its kran run did not reconnect after the daemon restarted", "TERM")
			if unsettled {
				d.cancelOnTarget(prev.Node, e.rid())
			}
			d.finishCanceledBeforeStart(e)
			return
		}
		if unsettled {
			p := scheduler.Placement{JobID: e.id, Node: prev.Node, Runtime: prev.Runtime, Alloc: prev.Alloc}
			err := d.followRemote(ctx, e, p, nil, nil, nil)
			var pe *prestartError
			if err == nil || !errors.As(err, &pe) {
				var ev *evictedError
				if errors.As(err, &ev) {
					if ticket, ok := d.rerunEnded(e, ev); ok {
						d.place(ctx, e, ticket)
					}
					return
				}
				if err != nil && ctx.Err() == nil {
					e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: err.Error()})
				}
				return
			}
			// The target confirms the job never started there.
			if c, _, _ := e.canceled(); c {
				d.finishCanceledBeforeStart(e)
				return
			}
			e.setState(proto.JobQueued, "queued again after a daemon restart")
		}
	}

	if mode == driveResubmit {
		e.update(func(j *proto.Job) { j.Held = false })
	}
	if mode == driveFresh && !d.waitHold(ctx, e) {
		return
	}
	j := e.snapshot()
	ticket := d.deps.Sched.Submit(&j)
	d.publishQueue()
	d.place(ctx, e, ticket)
}

// place follows a queued job from its ticket to its end: it runs it where
// it is placed, places it again after a failed start, and starts it again
// where kran's lending ended it (SPEC §6.1 step 8).
func (d *Daemon) place(ctx context.Context, e *jobEntry, ticket scheduler.Ticket) {
	var lastFail *prestartError
	var failSummary *prestartError // remembered across subsequent busy retries for --no-fallback only
	var lastBusy *prestartError
	var w startWaits
	rechecked := false
	for {
		p, err := d.awaitPlacement(ctx, e, ticket)
		if err != nil {
			if errors.Is(err, errStopping) {
				return
			}
			var ue *scheduler.UnplaceableError
			if errors.As(err, &ue) {
				// A job that --needs a refusal, refused on the last
				// readings alone: read those machines once more first.
				if len(ue.Hanging) > 0 && !rechecked {
					rechecked = true
					if d.recheckLoopback(ctx, ue.Hanging) {
						j := e.snapshot()
						ticket = d.deps.Sched.Submit(&j)
						d.publishQueue()
						continue
					}
				}
				d.unplaceable(e, ue.Reason)
				return
			}
			d.deps.Sched.Cancel(e.id)
			d.finishCanceledBeforeStart(e)
			return
		}
		e.markPlaced(p)
		placedAt := d.now()
		d.publishQueue()
		spec := e.snapshot().Spec
		if lastFail != nil {
			where := "running it here"
			if !p.Local {
				where = "trying " + p.Node
			}
			e.notice("fallback", fmt.Sprintf("%s failed before the job started (%v); %s", lastFail.node, lastFail.err, where))
			failSummary = lastFail
			lastFail = nil
		} else if lastBusy != nil {
			where := "running it here"
			if !p.Local {
				where = "trying " + p.Node
			}
			e.notice("queued", fmt.Sprintf("%s was busy (%v); %s", lastBusy.node, lastBusy.err, where))
			lastBusy = nil
		}
		if p.Local {
			if spec.Req.Prefer == proto.PreferRemote || (spec.NoFallback && (p.Fallback || failSummary != nil)) {
				reason := "no other node could take the job"
				if failSummary != nil {
					reason = fmt.Sprintf("%s failed before the job started: %v", failSummary.node, failSummary.err)
				}
				if p.Reason != "" && failSummary == nil {
					reason += " (" + p.Reason + ")"
				}
				e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: reason + "; not running it locally because of --remote/--no-fallback"})
				return
			}
			if spec.Req.Has(proto.NeedRootlessEngine) {
				// Never placed here by the scheduler (SPEC §6.15); should it
				// be, it is not run as the caller's process.
				d.deps.Sched.Release(e.id, nil)
				e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: "--needs rootless-engine runs only in kran's container on another machine that offers it, not here as the caller's process"})
				return
			}
			if x := d.runLocal(ctx, e, p); x != nil {
				t, ok := d.rerunEvicted(e, *x)
				if !ok {
					return
				}
				ticket, lastFail, failSummary, lastBusy = t, nil, nil, nil
				w.reset()
				continue
			}
			return
		}
		err = d.runRemote(ctx, e, p)
		if err == nil {
			return
		}
		var ev *evictedError
		if errors.As(err, &ev) {
			t, ok := d.rerunEnded(e, ev)
			if !ok {
				return
			}
			ticket, lastFail, failSummary, lastBusy = t, nil, nil, nil
			w.reset()
			continue
		}
		var pe *prestartError
		if !errors.As(err, &pe) {
			d.logf("job %s: %v", e.id, err)
			return
		}
		if c, _, _ := e.canceled(); c {
			d.deps.Sched.Release(e.id, nil)
			e.unplace()
			d.finishCanceledBeforeStart(e)
			return
		}
		if ctx.Err() != nil {
			return
		}
		var refused *workspace.GitError
		if errors.As(pe.err, &refused) {
			// The origin refuses the tree itself (a job marked plain inside
			// a repository, SPEC §6.7): no node would change that, and kran
			// does not run it here either, as `kran run` does not. It ends.
			d.notable("warn", p.Node, e.id, "job %s: %v", e.id, pe.err)
			e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Node: p.Node, Reason: pe.err.Error()})
			return
		}
		code := peerCode(pe.err)
		if reservationLost(pe.err) && w.reservationLosses < maxReservationLosses {
			// Nothing of it ran there: place it again, there too, like a
			// job a busy node turned away; never a failure of the node
			// (2026-11-27: a job pinned to a node ended "no other node can
			// run it" with 125 after its reservation there expired).
			w.reservationLosses++
			why := fmt.Sprintf("%s let the job's reservation go before it started (%v); placing it again", p.Node, pe.err)
			d.logf("job %s: %s", e.id, why)
			e.unplace()
			e.setState(proto.JobQueued, "waiting: "+why)
			e.notice("queued", "waiting: "+why)
			d.deps.Sched.Release(e.id, nil)
			if !d.pauseBeforeRequeue(ctx, e) {
				return
			}
			j := e.snapshot()
			ticket = d.deps.Sched.Submit(&j)
			d.publishQueue()
			continue
		}
		if slotsBusy(pe.err) {
			// Every slot of the repository stayed in use there (SPEC §6.7):
			// full for this job, like a busy node, never a failure.
			code = codeBusy
		}
		var sd *stepDeadlineError
		if errors.As(pe.err, &sd) {
			// A sync step ran out its own deadline (a saturated disk on
			// the node, SPEC §6.7): the node is busy, not broken. Never a
			// failure counted against it.
			why := fmt.Sprintf("%s was too slow in a sync step (%v)", p.Node, pe.err)
			e.unplace()
			e.setState(proto.JobQueued, "waiting: "+why)
			if spec.Req.Node == p.Node || spec.NoFallback || spec.Req.Prefer == proto.PreferRemote {
				// The bound counts what the steps themselves took and the
				// pauses between them, never the time the job sat queued
				// (behind the node's I/O gate, say).
				w.stepFails++
				w.stepSpent += d.now().Sub(placedAt)
				pause := d.backoff(w.stepFails)
				if w.stepSpent+pause < d.t.SyncRetryWait {
					w.stepSpent += pause
					d.logf("job %s: %s; trying it there again", e.id, why)
					d.deps.Sched.Release(e.id, nil)
					e.notice("queued", "waiting: "+why)
					if !d.pauseFor(ctx, e, pause) {
						return
					}
					j := e.snapshot()
					ticket = d.deps.Sched.Submit(&j)
					d.publishQueue()
					continue
				}
				pe = &prestartError{node: pe.node, err: &stepDeadlineError{fmt.Errorf("%w; gave up after %d attempts over %s", pe.err, w.stepFails, w.stepSpent.Round(time.Second))}}
				why = pe.err.Error()
				d.deps.Sched.Release(e.id, nil)
				e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: why})
				return
			}
			lastBusy = pe
			ticket = d.deps.Sched.Reject(e.id, p.Node, &scheduler.AdmitError{Code: codeBusy, Reason: why})
			continue
		}
		if code == codeBusy || code == codeMaxJobs {
			// Another origin filled the node first (our view of it lags by
			// up to one metrics interval): it is busy, not broken. Route all
			// placements (including --node, --remote, --no-fallback) through
			// Reject so per-node transient busy cooldown (500ms..2s) and
			// immediate UpdateNode wakeups apply uniformly (SPEC §6.1).
			why := strings.TrimPrefix(pe.err.Error(), "admission: ")
			if code == codeBusy {
				// A job of the node's hold class names the loans there
				// (SPEC §6.12).
				why += d.deps.Sched.ClassBehindLoans(p.Node, spec)
			}
			e.unplace()
			e.setState(proto.JobQueued, "waiting: "+why)
			if spec.Req.Node == p.Node || spec.NoFallback || spec.Req.Prefer == proto.PreferRemote {
				e.notice("queued", "waiting: "+why)
				lastBusy = nil
			} else {
				lastBusy = pe
			}
			lastFail = nil
			ticket = d.deps.Sched.Reject(e.id, p.Node, &scheduler.AdmitError{Code: code, Reason: why})
			d.publishQueue()
			continue
		}
		if peerCode(pe.err) == codeRefused {
			// The node's accept rule does not take the job (SPEC §6.11):
			// not a broken node; the job goes elsewhere or fails if it
			// may run only there.
			why := strings.TrimPrefix(pe.err.Error(), "admission: ")
			e.unplace()
			e.setState(proto.JobQueued, why)
			lastFail = pe
			ticket = d.deps.Sched.Reject(e.id, p.Node, &scheduler.AdmitError{Code: codeRefused, Reason: why})
			continue
		}
		if onlyHere := spec.Req.Node == p.Node || spec.NoFallback || spec.Req.Prefer == proto.PreferRemote; onlyHere && transportFailure(pe.err) {
			// The node's connection was cut before the command ran (it
			// restarts): the job may run nowhere else, so it waits for the
			// node, bounded, instead of ending "and no other node can run
			// it". A failure of the job's own is not this.
			if w.transportSince.IsZero() {
				w.transportSince = d.now()
			}
			if d.now().Sub(w.transportSince) < d.t.HandoverTTL {
				why := fmt.Sprintf("%s was cut off before the job started (%v); waiting for it to come back", p.Node, pe.err)
				d.logf("job %s: %s", e.id, why)
				d.deps.Sched.Release(e.id, nil)
				e.unplace()
				e.setState(proto.JobQueued, "waiting: "+why)
				e.notice("queued", "waiting: "+why)
				w.transportFails++
				if !d.awaitNode(ctx, e, p.Node, w.transportFails) {
					return
				}
				j := e.snapshot()
				ticket = d.deps.Sched.Submit(&j)
				d.publishQueue()
				continue
			}
		}
		d.notable("warn", p.Node, e.id, "job %s: %s failed before the job started: %v", e.id, p.Node, pe.err)
		var rejectErr error = pe.err
		var tf *treeFailure
		var le *workspace.ListError
		if errors.As(pe.err, &le) {
			// This machine's disk did not let it list the tree: another
			// node would scan the same disk again, for up to the whole of
			// the listing's bounds. Here, or not at all (SPEC §6.7).
			rejectErr = &scheduler.OriginError{Err: pe.err}
		} else if errors.As(pe.err, &tf) {
			// Its working tree's failure, not the node's: that tree backs
			// off there; the node stays for every other job.
			var tm *treeMovedError
			rejectErr = &scheduler.TreeError{Root: spec.Workspace.Root, Err: pe.err, Moved: errors.As(pe.err, &tm)}
		} else {
			d.peers.recordFailure(p.Node, pe.err)
		}
		e.unplace()
		e.setState(proto.JobQueued, fmt.Sprintf("%s failed before start: %v", p.Node, pe.err))
		lastFail = pe
		ticket = d.deps.Sched.Reject(e.id, p.Node, rejectErr)
	}
}

// slotsBusy reports a slot.acquire that found every workspace slot of the
// repository in use for SlotWait: code slots_busy, or from an older target
// code slot with its "no free workspace slot" message.
// reservationLost reports whether the target answered a step before
// job.start with "no reservation": it let the job's reservation go (it
// expired, the target restarted), so nothing of the job ran there.
func reservationLost(err error) bool {
	switch peerCode(err) {
	case codeNoReservation:
		return true
	case codeUnknownJob: // an older target
		m := err.Error()
		return strings.Contains(m, "holds no reservation for job") || strings.Contains(m, "ended while waiting for a slot")
	}
	return false
}

// maxReservationLosses bounds how often one start is placed again after
// its target let the reservation go; beyond it the loss counts as the
// node's failure, as before.
const maxReservationLosses = 3

func slotsBusy(err error) bool {
	switch peerCode(err) {
	case codeSlotsBusy:
		return true
	case codeNoSlot:
		m := err.Error()
		// An older target answers a pause for its caches (SPEC §6.2) as a
		// slot failure with the pause's words: busy as well.
		return strings.Contains(m, "no free workspace slot") || strings.Contains(m, execenv.CachePausePrefix)
	}
	return false
}

// cancelOnTarget sends job.cancel (TERM, no lease renewal) to a target;
// best effort.
func (d *Daemon) cancelOnTarget(node, id string) {
	ctx, cancel := context.WithTimeout(d.lifetime(), 5*time.Second)
	defer cancel()
	if s, release, err := d.peers.borrowWaitSession(ctx, node); err == nil {
		defer release()
		peerOneShot(ctx, s, proto.PeerJobCancel, id, nil, nil)
	}
}

// awaitNode waits for a session to node, bounded by HandoverTTL; false when
// the job was canceled meanwhile (it is then finished) or the daemon stops.
// It backs off between tries (BackoffMin doubling to BackoffMax) so that a
// node that connects and cuts again at once is not hammered.
func (d *Daemon) awaitNode(ctx context.Context, e *jobEntry, node string, tries int) bool {
	wctx, cancel := context.WithTimeout(ctx, d.t.HandoverTTL)
	defer cancel()
	go func() {
		select {
		case <-e.cancelCh:
			cancel()
		case <-wctx.Done():
		}
	}()
	d.peers.waitSession(wctx, node) // returns when it is back, or at the bound: placement judges
	pause := d.t.BackoffMin
	for i := 1; i < tries && pause < d.t.BackoffMax; i++ {
		pause *= 2
	}
	select {
	case <-time.After(min(pause, d.t.BackoffMax)):
	case <-wctx.Done():
	}
	if c, _, _ := e.canceled(); c {
		d.finishCanceledBeforeStart(e)
		return false
	}
	return ctx.Err() == nil
}

// backoff is BackoffMin doubling to BackoffMax by the number of tries.
func (d *Daemon) backoff(tries int) time.Duration {
	pause := d.t.BackoffMin
	for i := 1; i < tries && pause < d.t.BackoffMax; i++ {
		pause *= 2
	}
	return min(pause, d.t.BackoffMax)
}

// pauseFor waits pause; false when the job was canceled meanwhile (it is
// then finished) or the daemon stops.
func (d *Daemon) pauseFor(ctx context.Context, e *jobEntry, pause time.Duration) bool {
	select {
	case <-time.After(pause):
		return true
	case <-e.cancelCh:
		d.finishCanceledBeforeStart(e)
		return false
	case <-ctx.Done():
		return false
	}
}

// startWaits is what place() has waited for one start of a job on a node it
// may only run on: cut connections (HandoverTTL) and sync steps that ran out
// their deadline (SyncRetryWait). A job started again after kran's lending
// or a lost node begins with nothing waited.
type startWaits struct {
	transportSince    time.Time // first transport failure of this start
	transportFails    int
	reservationLosses int
	stepSpent         time.Duration // time of the steps that ran out their deadline, and of the pauses between them
	stepFails         int
}

func (w *startWaits) reset() { *w = startWaits{} }

// pauseBeforeRequeue gives a full target one metrics interval to report
// its new load before the job is placed again; false when the job was
// canceled meanwhile (it is then finished) or the daemon stops.
func (d *Daemon) pauseBeforeRequeue(ctx context.Context, e *jobEntry) bool {
	select {
	case <-time.After(d.t.MetricsEvery):
		return true
	case <-e.cancelCh:
		d.finishCanceledBeforeStart(e)
		return false
	case <-ctx.Done():
		return false
	}
}

// waitForCLI waits up to CLIReattachWait for a run session to reattach to
// a restored job. It returns true at once for fresh jobs, and for a CLI
// that reattached and left again already (a local job's CLI may report the
// exit and quit before this looks).
func (d *Daemon) waitForCLI(ctx context.Context, e *jobEntry) bool {
	return d.waitForCLIFor(ctx, e, d.t.CLIReattachWait)
}

// waitForCLIFor is waitForCLI with its own bound.
func (d *Daemon) waitForCLIFor(ctx context.Context, e *jobEntry, wait time.Duration) bool {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		n, ch := e.attachedCount()
		if n > 0 || !e.restored || e.everAttached() {
			return true
		}
		select {
		case <-ch:
		case <-deadline.C:
			return false
		case <-ctx.Done():
			return false
		case <-e.done:
			return false
		}
	}
}

// cancelWithoutCLI cancels a restored job, already running on its target,
// whose CLI does not come back within CLIReconnectWait: nobody would see its
// result. It says how the wait ended either way.
func (d *Daemon) cancelWithoutCLI(ctx context.Context, e *jobEntry) {
	wait := d.reconnectWait()
	ok := d.waitForCLIFor(ctx, e, wait)
	if ctx.Err() != nil || e.ended() {
		return // stopping, or the job ended on its own meanwhile
	}
	d.logCLIWaitEnd(e, wait, ok)
	if !ok {
		e.requestCancel("its kran run did not reconnect after the daemon restarted", "TERM")
	}
}

// reconnectWait is how long a restored job waits for its kran run: the
// client's whole redial window (never less than CLIReattachWait). The
// daemon's window counts from the restore and the client's from the drop,
// so the daemon outwaits the client.
func (d *Daemon) reconnectWait() time.Duration {
	if d.t.CLIReconnectWait > d.t.CLIReattachWait {
		return d.t.CLIReconnectWait
	}
	return d.t.CLIReattachWait
}

// ended reports whether the job has a final state.
func (e *jobEntry) ended() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// logCLIWaitEnd records how a restored job's wait for its kran run ended:
// whether any run session asked for this job after the restore (even one
// whose request was refused) and after how long, or that none did.
func (d *Daemon) logCLIWaitEnd(e *jobEntry, wait time.Duration, attached bool) {
	e.mu.Lock()
	restoredAt, first := e.restoredAt, e.firstAsk
	e.mu.Unlock()
	if !first.IsZero() && !restoredAt.IsZero() {
		d.logf("job %s: wait for its kran run ended (%s allowed): a run session asked for this job %s after the restore (attached: %t)",
			e.id, wait, first.Sub(restoredAt).Round(time.Millisecond), attached)
		return
	}
	d.logf("job %s: wait for its kran run ended (%s allowed): no run session asked for this job (%d reattach request(s) since start were unreadable or for other jobs)",
		e.id, wait, d.strayAsks.Load())
}

func (d *Daemon) awaitPlacement(ctx context.Context, e *jobEntry, t scheduler.Ticket) (scheduler.Placement, error) {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type res struct {
		p   scheduler.Placement
		err error
	}
	ch := make(chan res, 1)
	go func() {
		p, err := t.Wait(wctx)
		ch <- res{p, err}
	}()
	lastReason := ""
	for {
		select {
		case r := <-ch:
			if r.err != nil {
				if ctx.Err() != nil {
					return r.p, errStopping
				}
				if c, _, _ := e.canceled(); c {
					return r.p, context.Canceled
				}
				return r.p, r.err
			}
			// A cancel that raced the placement wins; taking the placement
			// is also what ends the window of a cancel that only succeeds
			// while the job is queued.
			if !e.acceptPlacement() {
				d.deps.Sched.Release(e.id, nil)
				return r.p, context.Canceled
			}
			return r.p, nil
		case reason, ok := <-t.Updates():
			if !ok {
				continue
			}
			if reason != "" && reason != lastReason {
				lastReason = reason
				e.update(func(j *proto.Job) { j.Reason = reason })
				e.notice("queued", reason)
				d.publishQueue()
			}
		case <-e.cancelCh:
			cancel()
			r := <-ch
			if r.err == nil {
				// Placed just before the cancel landed.
				d.deps.Sched.Release(e.id, nil)
			}
			return r.p, context.Canceled
		case <-ctx.Done():
			cancel()
			<-ch
			return scheduler.Placement{}, errStopping
		}
	}
}

// unplaceable ends a job the scheduler can never place with its flags.
// With --remote/--no-fallback that is exit 125; otherwise the CLI gets a
// FrameError before start and runs the command locally on its own.
func (d *Daemon) unplaceable(e *jobEntry, reason string) {
	spec := e.snapshot().Spec
	if spec.NoFallback || spec.Req.Prefer == proto.PreferRemote {
		e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: reason})
		return
	}
	if spec.Req.Has(proto.NeedRootlessEngine) {
		// kran run would run it here as the caller's process, never in the
		// class's container (SPEC §6.15): it ends, nothing ran.
		e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: reason + "; not running it here either: --needs rootless-engine runs only in kran's container on a machine that offers it"})
		return
	}
	if spec.Req.NeedsLoopbackRefusal() && !d.loopback.Load().RefusesClosedPorts() {
		// kran run would run it on this machine, which the need excludes
		// (SPEC §6.14). The scheduler's reason may already say so.
		if !strings.Contains(reason, "--needs "+proto.NeedLoopbackRefusal) {
			reason += "; not running it here either: closed 127.0.0.1 ports do not refuse on this machine (--needs " + proto.NeedLoopbackRefusal + ")"
		}
		e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobInfraErr, Reason: reason})
		return
	}
	// Only called when nothing of the job ran anywhere: kran run may run
	// it, also after a remote decision (SPEC §6.1 step 8).
	// The end is stored before the CLI learns it (review F-1).
	e.update(func(j *proto.Job) { j.Local = true })
	e.finishThen(proto.Exit{Code: proto.ExitInfra, State: proto.JobCanceled, Fallback: true, Node: d.self,
		Reason: reason + "; kran run ran it locally without the daemon"}, func() {
		e.sendFrame(proto.FrameError, proto.APIError{Error: reason, Hint: "kran run runs it locally", RunLocally: true})
	})
}

func (d *Daemon) finishCanceledBeforeStart(e *jobEntry) {
	_, reason, sig := e.canceled()
	if reason == "" {
		reason = "canceled before it started"
	}
	code, name := 128+15, "TERM"
	if sig == "INT" {
		code, name = 128+2, "INT"
	}
	e.finish(proto.Exit{Code: code, Signal: name, State: proto.JobCanceled, Reason: reason})
}

// --- local placement ---

func (d *Daemon) localEnvelope(e *jobEntry, p scheduler.Placement) *proto.LocalEnvelope {
	env := &proto.LocalEnvelope{
		CPUs: e.snapshot().Spec.Req.LimitsFor(p.Alloc).CPUs,
		Env: map[string]string{
			"KRAN_JOB_ID": e.id,
			"KRAN_NODE":   d.self,
		},
		Borrower: p.Borrows,
		LendsMem: p.LendsMem,
		Kept:     p.Kept,
		// Where memory is lent every native kran job gets a score, so a
		// lender comes after the others (SPEC §6.3).
		NodeLendsMem: proto.LendsWhat(d.cfg.Accept.lends(), proto.LendMem),
	}
	if a := e.snapshot().Attempt; a > 1 {
		// Which start of the job this is, after kran's lending ended an
		// earlier one (SPEC §6.1 step 8).
		env.Env["KRAN_ATTEMPT"] = strconv.Itoa(a)
	}
	// SPEC §6.8: --mem caps a job; without it only a job that kran.slice
	// does not bound (no systemd user session here) keeps the node's
	// default cap from its estimate (proto.DefaultMemCap).
	e.mu.Lock()
	explicit := e.job.Spec.Req.Mem > 0
	// The cap's base: the booking, or the caller's --mem where that is more
	// (SPEC §6.6, §6.8).
	base := e.job.Spec.Req.LimitsFor(p.Alloc).Mem
	e.mu.Unlock()
	avail := d.deps.Prober.Sample().MemAvailable
	env.MemMax = proto.MemCap(base, avail, explicit)
	if p.UnderReserve {
		// A small origin-only job under the owner's reserve (SPEC §6.3):
		// kran.slice keeps the whole reserve, so the job runs beside it,
		// capped at what keeps the machine above half the reserve now (the
		// line its admission held) and at proto.SmallHereCap, never below
		// what it was admitted with. It went past the line the others
		// keep, so it is the first the kernel ends when memory runs out.
		env.UnderReserve = true
		env.Borrower, env.LendsMem, env.Kept = true, false, false
		c := max(base, min(proto.SmallHereCap, avail-d.reserve().Mem/2))
		if explicit {
			c = min(c, env.MemMax)
		}
		env.MemMax = c
		return env
	}
	if s := d.deps.Slice; s != nil && s.Available() {
		env.Slice = s.Name()
		s.Refresh()
	} else if !explicit {
		env.MemMax = proto.DefaultMemCap(base, avail)
	}
	return env
}

// runLocal has the CLI run the job here and follows it (waitLocal): nil
// once it is recorded, its exit when kran's lending ended it.
func (d *Daemon) runLocal(ctx context.Context, e *jobEntry, p scheduler.Placement) *proto.Exit {
	job := e.snapshot()
	env := d.localEnvelope(e, p)
	e.sendFrame(proto.FrameDecision, proto.Decision{
		JobID: e.id, Mode: "local", Node: d.self, Runtime: proto.RuntimeNative,
		Reason: p.Reason, Envelope: env, Estimate: job.Estimate,
	})
	d.publishSelf()
	return d.waitLocal(ctx, e)
}

// waitLocal follows a job the CLI runs itself: started → exit. A CLI that
// disappears without an exit gets its process tree killed. It returns the
// exit of a job kran's lending ended (Exit.Evicted, which only a CLI that
// can run it again reports) without recording it; nil otherwise.
func (d *Daemon) waitLocal(ctx context.Context, e *jobEntry) *proto.Exit {
	killed := false
	var killDeadline <-chan time.Time
	kill := func() {
		if killed {
			return
		}
		e.mu.Lock()
		pid, pgid, scope := e.pid, e.pgid, e.scope
		e.mu.Unlock()
		if pid > 0 || pgid > 0 || scope != "" {
			killed = true
			go d.deps.KillLocal(pid, pgid, scope)
		}
		// Nothing reported yet: the started frame (if it comes) kills it.
		if killDeadline == nil {
			killDeadline = time.After(d.t.KillGrace + 5*time.Second)
		}
	}
	cancelCh := e.cancelCh
	for {
		select {
		case ev := <-e.localCh:
			if ev.started != nil {
				e.mu.Lock()
				e.pid, e.pgid, e.scope = ev.started.PID, ev.started.PGID, ev.started.Scope
				e.started = true
				e.mu.Unlock()
				starts := !e.runs()
				e.setState(proto.JobRunning, "")
				if starts {
					d.sayLoopback(e, d.self)
				}
				if c, _, _ := e.canceled(); c {
					kill()
				}
			}
			if ev.exit != nil {
				x := *ev.exit
				x.Node = d.self
				c, reason, _ := e.canceled()
				if c {
					x.State = proto.JobCanceled
					x.Reason = reason
				}
				switch {
				case x.RuntimeOOM:
					d.runtimeOOMs.record(d.now())
				case x.OwnCap:
					d.ownCaps.record(d.now())
				case x.Evicted:
					d.evictions.record(d.now())
				}
				if x.Evicted && !c {
					return &x
				}
				e.finish(x)
				return nil
			}
		case <-cancelCh:
			cancelCh = nil
			kill()
			if n, _ := e.attachedCount(); n == 0 {
				// Nobody will report an exit.
				d.finishCanceledLocal(e)
				return nil
			}
		case <-killDeadline:
			d.finishCanceledLocal(e)
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

func (d *Daemon) finishCanceledLocal(e *jobEntry) {
	_, reason, _ := e.canceled()
	e.finish(proto.Exit{Code: 128 + 15, Signal: "TERM", State: proto.JobCanceled, Reason: reason})
}

// restoreLocal waits for the CLI of a local job to reattach after a daemon
// restart; without it the result is unknown.
func (d *Daemon) restoreLocal(ctx context.Context, e *jobEntry) {
	job := e.snapshot()
	// The new scheduler does not know this job: account for it on this
	// node until it ends, whether or not it still fits.
	d.deps.Sched.Restore(&job, scheduler.Placement{JobID: e.id, Node: d.self, Runtime: proto.RuntimeNative, Alloc: job.Alloc})
	e.mu.Lock()
	e.placed = true
	e.mu.Unlock()
	if !d.waitForCLI(ctx, e) {
		if ctx.Err() != nil {
			return
		}
		e.finish(proto.Exit{Code: proto.ExitInfra, State: proto.JobLost,
			Reason: "the daemon restarted while the job ran locally and its kran run did not reconnect; the result is unknown"})
		return
	}
	if x := d.waitLocal(ctx, e); x != nil {
		if ticket, ok := d.rerunEvicted(e, *x); ok {
			d.place(ctx, e, ticket)
		}
	}
}
