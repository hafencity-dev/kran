package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/store"
)

// jobTable holds the jobs this node originated: active ones in memory with
// their driver state, and the most recent finished ones for the state view.
type jobTable struct {
	d *Daemon

	mu     sync.Mutex
	active map[string]*jobEntry
	recent []proto.Job // newest first
}

const recentJobs = 100

func newJobTable(d *Daemon) *jobTable {
	return &jobTable{d: d, active: map[string]*jobEntry{}}
}

// jobEntry is one active job. The driver goroutine owns its lifecycle; run
// sessions attach to it as viewers and controllers.
type jobEntry struct {
	d     *Daemon
	id    string
	spool *spool

	mu     sync.Mutex
	job    proto.Job
	placed bool // the scheduler holds an allocation
	// accepted: the driver took the scheduler's placement and will start
	// the job there (set by acceptPlacement, cleared when the job is queued
	// again). A cancel that must only succeed while the job has not started
	// is decided against it under mu (cancelIfQueued).
	accepted bool
	attached int
	attaches int // sessions ever attached (attached counts the current ones)
	finished bool
	restored bool
	// restoredAt is when a restart restored the entry; firstAsk, the first
	// time a run session asked for this job afterwards, whatever came of
	// it (zero: none yet).
	restoredAt time.Time
	firstAsk   time.Time
	started    bool // local: CLI reported started; remote: target reached running
	// streaming: job.start succeeded; signals go to the target.
	streaming bool
	// exitReported: the CLI sent the exit of a local job (its disconnect
	// right after is not a cancel).
	exitReported bool
	// loopbackSaid: the nodes whose closed-port reading this job's output
	// was already told (sayLoopback).
	loopbackSaid map[string]bool

	cancelOnce   sync.Once
	cancelCh     chan struct{}
	cancelReason string
	cancelSignal string // signal name implied by the cancel (INT for Ctrl-C)
	done         chan struct{}
	attachCh     chan struct{} // closed and replaced on every attach

	localCh chan localEvent
	pid     int
	pgid    int
	scope   string
	cgroup  string // the scope's cgroup directory, found once (sampleLocalJobs)

	outbox       *outbox // remote: frames for the target
	in           inFlow  // remote: input flow control
	lastPhasePub time.Time
	tty          *proto.TTY

	// Output of a local job, sent by its CLI for the history (spooled,
	// never echoed back).
	localOut int64
	localCut bool
}

type localEvent struct {
	started *proto.Started
	exit    *proto.Exit
}

func (t *jobTable) newEntry(job proto.Job, sp *spool) *jobEntry {
	e := &jobEntry{
		d:        t.d,
		id:       job.Spec.ID,
		spool:    sp,
		job:      job,
		cancelCh: make(chan struct{}),
		done:     make(chan struct{}),
		attachCh: make(chan struct{}),
		localCh:  make(chan localEvent, 4),
		outbox:   newOutbox(),
		tty:      job.Spec.TTY,
	}
	e.in.on = job.Spec.Stdin
	return e
}

// rid is the job's ID on its target for the current attempt
// (proto.AttemptJobID): its own for the first, another for a restart after
// kran's lending ended it, so the restart never meets the files of an
// earlier attempt there.
func (e *jobEntry) rid() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return proto.AttemptJobID(e.id, e.job.Attempt)
}

// targetOffset is how much of the current attempt's output on its target
// the spool holds: its output less what the earlier attempts wrote.
func (e *jobEntry) targetOffset() int64 {
	e.mu.Lock()
	base := e.job.AttemptOutput
	e.mu.Unlock()
	return max(0, e.spool.outputBytes()-base)
}

// byRemoteID finds the active job whose current attempt has this ID on
// its target (its own ID, or proto.AttemptJobID of a restart).
func (t *jobTable) byRemoteID(id string) *jobEntry {
	if e := t.get(id); e != nil && e.rid() == id {
		return e
	}
	for _, e := range t.list() {
		if e.rid() == id {
			return e
		}
	}
	return nil
}

func (t *jobTable) add(e *jobEntry) {
	t.mu.Lock()
	t.active[e.id] = e
	t.mu.Unlock()
}

func (t *jobTable) get(id string) *jobEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[id]
}

func (t *jobTable) list() []*jobEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]*jobEntry, 0, len(t.active))
	for _, e := range t.active {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out
}

func (t *jobTable) retire(e *jobEntry, final proto.Job) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.active, e.id)
	t.recent = append([]proto.Job{final}, t.recent...)
	if len(t.recent) > recentJobs {
		t.recent = t.recent[:recentJobs]
	}
}

func (t *jobTable) loadRecent() {
	ctx, cancel := t.d.storeCtx()
	defer cancel()
	jobs, err := t.d.deps.Store.ListJobs(ctx, store.JobQuery{Limit: recentJobs})
	if err != nil {
		t.d.logf("store: list jobs: %v", err)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, j := range jobs {
		if j.State.Terminal() {
			t.recent = append(t.recent, j)
		}
	}
}

// snapshot returns active jobs (oldest first) followed by recent finished.
func (t *jobTable) snapshot() []proto.Job {
	entries := t.list()
	out := make([]proto.Job, 0, len(entries)+recentJobs)
	for _, e := range entries {
		out = append(out, e.snapshot())
	}
	t.mu.Lock()
	out = append(out, t.recent...)
	t.mu.Unlock()
	return out
}

func (t *jobTable) find(id string) (proto.Job, bool) {
	if e := t.get(id); e != nil {
		return e.snapshot(), true
	}
	t.mu.Lock()
	for _, j := range t.recent {
		if j.Spec.ID == id {
			t.mu.Unlock()
			return j, true
		}
	}
	t.mu.Unlock()
	ctx, cancel := t.d.storeCtx()
	defer cancel()
	j, err := t.d.deps.Store.GetJob(ctx, id)
	if err != nil || j == nil {
		return proto.Job{}, false
	}
	return *j, true
}

func (t *jobTable) persistAll() {
	for _, e := range t.list() {
		e.mu.Lock()
		e.persistLocked()
		e.mu.Unlock()
	}
}

func (t *jobTable) closeSpools() {
	for _, e := range t.list() {
		e.spool.close()
	}
}

// restore resumes jobs that were active when the daemon stopped.
func (t *jobTable) restore() {
	d := t.d
	ctx, cancel := d.storeCtx()
	jobs, err := d.deps.Store.ActiveJobs(ctx)
	cancel()
	if err != nil {
		d.logf("store: active jobs: %v", err)
		return
	}
	for _, j := range jobs {
		if !validID(j.Spec.ID) || j.Origin != "" && j.Origin != d.self {
			continue
		}
		sp, err := openSpool(filepath.Join(d.deps.Dirs.spoolDir(), j.Spec.ID))
		if err != nil {
			d.logf("job %s: reopen output spool: %v", j.Spec.ID, err)
			continue
		}
		e := t.newEntry(j, sp)
		e.restored = true
		e.restoredAt = time.Now()
		// Input offsets are known again only once the target reports.
		e.in.awaitResume, e.in.resumeAt = true, -1
		t.add(e)
		mode := driveResubmit
		switch {
		case j.Local:
			mode = driveRestoreLocal
		case j.Node != "" && j.Node != d.self && (j.State == proto.JobSetup || j.State == proto.JobRunning):
			mode = driveRestoreRemote
		}
		if mode != driveResubmit {
			// The start decision was taken (a local job's record says Local
			// from the placement on, while its state may still say queued):
			// the entry says so from now on, not once its driver runs, so a
			// cancel that only succeeds while the job is queued (--if-queued)
			// that arrives as the API starts to listen cannot cancel it. A
			// resubmitted job is queued by its record: its state moves to
			// syncing before the first thing is sent to a target, so nothing
			// has started anywhere and it may be canceled.
			e.mu.Lock()
			e.placed = true
			e.mu.Unlock()
		}
		d.logf("job %s: resuming after restart (%s, %s)", j.Spec.ID, j.State, mode)
		d.startDriver(e, mode)
	}
}

// --- entry ---

func (e *jobEntry) snapshot() proto.Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneJob(e.job)
}

const (
	// maxArchivedArgBytes bounds individual argv/shell strings persisted for
	// terminal jobs in kran.db (preventing 38 KiB+ generated test wrapper
	// scripts from duplicating into ~80 KiB rows and bloating SQLite/RAM).
	maxArchivedArgBytes = 4096
	archivedArgHead     = 3584
	archivedArgTail     = 256
	archivedArgEllipsis = " … [truncated] … "
)

func boundArchivedString(s string) string {
	if len(s) <= maxArchivedArgBytes {
		return s
	}
	head := archivedArgHead
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	tailStart := len(s) - archivedArgTail
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	if head >= tailStart {
		return s
	}
	return s[:head] + archivedArgEllipsis + s[tailStart:]
}

// compactArchivedSpec strips private env and redundant/oversized wrapper script
// payloads from a cloned terminal job before writing it to history. Small
// commands stay byte-for-byte intact; live in-memory job specs are untouched.
func compactArchivedSpec(spec *proto.JobSpec) {
	spec.Env = nil
	if len(spec.Shell) > 512 && len(spec.Argv) >= 2 && spec.Argv[len(spec.Argv)-1] == spec.Shell {
		spec.Shell = ""
	} else if len(spec.Shell) > maxArchivedArgBytes {
		spec.Shell = boundArchivedString(spec.Shell)
	}
	for i, a := range spec.Argv {
		if len(a) > maxArchivedArgBytes {
			spec.Argv[i] = boundArchivedString(a)
		}
	}
}

func (e *jobEntry) persistLocked() {
	j := cloneJob(e.job)
	if j.State.Terminal() {
		compactArchivedSpec(&j.Spec)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := e.d.deps.Store.PutJob(ctx, &j); err != nil {
		e.d.logf("store: save job %s: %v", e.id, err)
	}
}

// update applies fn, persists and publishes the job.
func (e *jobEntry) update(fn func(j *proto.Job)) proto.Job {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.finished {
		return cloneJob(e.job)
	}
	fn(&e.job)
	e.persistLocked()
	snap := cloneJob(e.job)
	e.d.bus.publish(proto.EventJob, publicJob(snap))
	return snap
}

func (e *jobEntry) setState(s proto.JobState, reason string) {
	e.update(func(j *proto.Job) {
		j.State = s
		if s == proto.JobQueued {
			j.PlaceReason = "" // placed again later, maybe elsewhere
		}
		if reason != "" {
			j.Reason = reason
		} else if s == proto.JobRunning && j.PlaceReason != "" {
			// Sync and setup messages were transient.
			j.Reason = j.PlaceReason
		}
		if s == proto.JobRunning && j.StartedAt.IsZero() {
			j.StartedAt = e.d.now().UTC()
			j.RunningAt = j.StartedAt
			j.Phase = nil
		}
	})
}

func (e *jobEntry) markPlaced(p scheduler.Placement) {
	e.update(func(j *proto.Job) {
		e.placed = true
		j.Node = p.Node
		j.Runtime = p.Runtime
		j.Local = p.Local
		j.Alloc = p.Alloc
		j.Reason = p.Reason
		j.PlaceReason = p.Reason
		if p.Fallback {
			j.Fallback = true
		}
		j.QueuePos = 0
		j.PlacedAt = e.d.now().UTC()
	})
}

// runs reports whether the job's record says its command runs: also after a
// daemon restart or a reattach, when it started in an earlier look.
func (e *jobEntry) runs() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.job.State == proto.JobRunning
}

func (e *jobEntry) isPlaced() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.placed
}

// unplace forgets the scheduler allocation (after Reject, which frees it).
func (e *jobEntry) unplace() {
	e.mu.Lock()
	e.placed = false
	e.accepted = false
	e.mu.Unlock()
}

func (e *jobEntry) notice(kind, msg string) {
	b, _ := json.Marshal(proto.Notice{Kind: kind, Message: msg, JobID: e.id})
	e.spool.append(proto.FrameNotice, b)
}

// phase records a sync/setup progress report: to the CLI (spool) and, at
// most twice a second unless the state changes, to Job.Phase for the UI.
func (e *jobEntry) phase(ph proto.Phase) {
	e.sendFrame(proto.FramePhase, ph)
	if ph.State == proto.JobRunning {
		return
	}
	now := e.d.now()
	e.mu.Lock()
	skip := e.job.Phase != nil && e.job.Phase.State == ph.State && now.Sub(e.lastPhasePub) < 500*time.Millisecond && ph.Progress < 1
	if !skip {
		e.lastPhasePub = now
	}
	e.mu.Unlock()
	if !skip {
		p := ph
		e.update(func(j *proto.Job) { j.Phase = &p })
	}
}

func (e *jobEntry) sendFrame(t proto.FrameType, v any) {
	if h := e.d.onFrame.Load(); h != nil {
		(*h)(e.id, t) // tests
	}
	b, _ := json.Marshal(v)
	if err := e.spool.append(t, b); err != nil {
		e.d.logf("job %s: %v", e.id, err)
	}
}

// requestCancel asks the driver to stop the job. sig names the signal the
// user meant (INT for Ctrl-C); it shapes the exit code of a job that never
// started.
func (e *jobEntry) requestCancel(reason, sig string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.requestCancelLocked(reason, sig)
}

func (e *jobEntry) requestCancelLocked(reason, sig string) {
	e.cancelOnce.Do(func() {
		e.cancelReason = reason
		e.cancelSignal = sig
		close(e.cancelCh)
	})
}

// acceptPlacement is the driver's point of no return: it takes the
// scheduler's placement unless a cancel was requested first, and from then on
// a cancel that must only succeed while the job is queued is refused. It
// shares mu with cancelIfQueued, so of a placement and such a cancel exactly
// one wins, never both. False: canceled first; the caller gives the placement
// back and the job never starts anywhere.
func (e *jobEntry) acceptPlacement() bool {
	if h := e.d.testBeforeAccept.Load(); h != nil {
		(*h)(e.id)
	}
	e.mu.Lock()
	ok := false
	select {
	case <-e.cancelCh:
	default:
		e.accepted = true
		ok = true
	}
	e.mu.Unlock()
	if h := e.d.testAfterAccept.Load(); h != nil {
		(*h)(e.id)
	}
	return ok
}

// cancelIfQueued cancels the job only if no placement has been taken for it:
// the state is still queued, nothing is placed and the driver has not
// accepted a placement (acceptPlacement). Otherwise nothing changes and the
// result names the state the job is in.
func (e *jobEntry) cancelIfQueued(reason, sig string) proto.CancelResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := string(e.job.State)
	if e.job.State == proto.JobQueued && (e.accepted || e.placed) {
		state = proto.CancelStatePlaced
	}
	if e.finished || e.job.State != proto.JobQueued || e.accepted || e.placed {
		return proto.CancelResult{State: state}
	}
	e.requestCancelLocked(reason, sig)
	return proto.CancelResult{Canceled: true, State: state}
}

func (e *jobEntry) canceled() (bool, string, string) {
	select {
	case <-e.cancelCh:
		e.mu.Lock()
		defer e.mu.Unlock()
		return true, e.cancelReason, e.cancelSignal
	default:
		return false, "", ""
	}
}

// noteAsk records that a run session asked for this job (the first time
// only), before anything about the request is checked.
func (e *jobEntry) noteAsk() {
	e.mu.Lock()
	if e.firstAsk.IsZero() {
		e.firstAsk = time.Now()
	}
	e.mu.Unlock()
}

func (e *jobEntry) attach() {
	e.mu.Lock()
	e.attached++
	e.attaches++
	close(e.attachCh)
	e.attachCh = make(chan struct{})
	e.mu.Unlock()
}

// detach is called when a run session ends. The last CLI going away
// without an exit cancels the job (SPEC §6.1: closing the CLI connection is
// a cancel), except while the daemon itself shuts down. A CLI whose process
// still lives dropped a session it took for broken and is reconnecting: it
// gets CLIDropGrace to reattach (and is canceled at once if it dies).
func (e *jobEntry) detach(clientPID int) {
	e.mu.Lock()
	e.attached--
	left := e.attached
	fin := e.finished || e.exitReported
	placed := e.started || e.placed || e.job.Node != "" // Node: also a restored placement
	e.mu.Unlock()
	if left > 0 || fin || e.d.stopping.Load() {
		return
	}
	// A kran run that saw the decision reattaches; one that lost us before
	// it runs the command itself, and a remote job then never gets to
	// job.start without a kran run attached (waitAttached). Before the
	// placement there is nothing to wait for.
	if placed && clientPID > 0 && e.d.clientAlive(clientPID) {
		go e.awaitCLI(clientPID)
		return
	}
	e.requestCancel("the kran run that started it went away", "TERM")
}

// awaitCLI waits for a live CLI to reattach after dropping its session.
func (e *jobEntry) awaitCLI(pid int) {
	deadline := time.NewTimer(e.d.t.CLIDropGrace)
	defer deadline.Stop()
	tk := time.NewTicker(100 * time.Millisecond)
	defer tk.Stop()
	for {
		n, ch := e.attachedCount()
		if n > 0 {
			return
		}
		select {
		case <-ch:
		case <-e.done:
			return
		case <-deadline.C:
			if e.d.stopping.Load() {
				return
			}
			e.requestCancel("its kran run lost the connection and did not reconnect", "TERM")
			return
		case <-tk.C:
			if !e.d.clientAlive(pid) {
				e.requestCancel("the kran run that started it went away", "TERM")
				return
			}
		}
	}
}

// waitAttached returns once a kran run is attached to the job, or with
// ctx's error (a detached one that does not come back cancels the job).
func (e *jobEntry) waitAttached(ctx context.Context) error {
	for {
		n, ch := e.attachedCount()
		if n > 0 {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return fmt.Errorf("kran run went away: %w", ctx.Err())
		}
	}
}

func (e *jobEntry) attachedCount() (int, <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attached, e.attachCh
}

// everAttached reports whether any run session attached to this entry, even
// one that has left again.
func (e *jobEntry) everAttached() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attaches > 0
}

// finish records the terminal state exactly once: spool, store, events,
// scheduler release, estimates and stats.
func (e *jobEntry) finish(x proto.Exit) { e.finishThen(x, nil) }

// finishThen is finish with a frame to send once the job's end is stored
// and before its exit frame: a CLI that acts on that frame (FrameError: it
// runs the command itself and returns) must find the end stored when it
// asks (`kran jobs` right after; review F-1).
func (e *jobEntry) finishThen(x proto.Exit, before func()) {
	d := e.d
	e.mu.Lock()
	if e.finished {
		e.mu.Unlock()
		return
	}
	j := &e.job
	if x.State == "" {
		x.State = stateForExit(x)
	}
	x.JobID = e.id
	if x.Node == "" {
		x.Node = j.Node
	}
	if x.Node == "" {
		x.Node = d.self
	}
	x.Fallback = x.Fallback || j.Fallback
	j.Fallback = x.Fallback
	j.Phase = nil
	j.State = x.State
	code := x.Code
	j.ExitCode = &code
	j.Signal = x.Signal
	j.DiskShort = x.DiskShort
	if x.OwnCap && j.EndedBy == "" {
		j.EndedBy = proto.EndOwnCap
	}
	// The target measures the command; the origin measured the sync.
	if x.Usage.SyncBytes == 0 && x.Usage.SyncSeconds == 0 {
		x.Usage.SyncBytes, x.Usage.SyncSeconds, x.Usage.ScanSeconds = j.Usage.SyncBytes, j.Usage.SyncSeconds, j.Usage.ScanSeconds
	}
	j.Usage = x.Usage
	j.EndedAt = d.now().UTC()
	j.Node = x.Node
	j.Live = nil
	j.QueuePos = 0
	switch {
	case x.Reason != "":
		j.Reason = x.Reason // why it failed: that is what matters now
	case j.PlaceReason != "":
		// Not the last phase message ("syncing to devmac"): why it ran
		// where it ran.
		j.Reason = j.PlaceReason
	}
	e.persistLocked()
	final := cloneJob(*j)
	placed := e.placed
	e.placed = false
	e.finished = true
	d.bus.publish(proto.EventJob, publicJob(final))
	e.mu.Unlock()

	// Free the allocation before the CLI learns the exit: `kran run a &&
	// kran run b` must not see a's resources still taken.
	if placed {
		u := x.Usage
		d.deps.Sched.Release(e.id, &u)
	}
	d.stats.record(final) // `kran status` right after kran run sees this job
	if before != nil {
		before()
	}
	e.sendFrame(proto.FrameExit, x)
	e.spool.finish()
	e.spool.close() // readers keep their own handles
	if final.State == proto.JobSucceeded || final.State == proto.JobFailed {
		d.deps.Est.Observe(&final)
	}
	d.bus.publish(proto.EventStats, d.stats.snapshot())
	d.jobs.retire(e, final)
	close(e.done)
	d.publishQueue()
	d.publishSelf()
}

// publicJob is a job as the API shows it: without the forwarded
// environment (secret-filtered already, but personal and never shown).
func publicJob(j proto.Job) proto.Job {
	j.Spec.Env = nil
	return j
}

func stateForExit(x proto.Exit) proto.JobState {
	if x.Code == 0 && x.Signal == "" {
		return proto.JobSucceeded
	}
	return proto.JobFailed
}

// --- outbox: frames from the origin to the target, kept across reattach ---

// outbox queues frames for the target. Control frames (signals, resizes)
// overtake queued input so Ctrl-C never waits behind stdin; input (data
// and EOF) keeps its order.
type outbox struct {
	mu     sync.Mutex
	ctl    []outFrame
	data   []outFrame
	bytes  int
	notify chan struct{}
}

type outFrame struct {
	t proto.FrameType
	p []byte
}

const outboxMax = 16 << 20

func newOutbox() *outbox { return &outbox{notify: make(chan struct{}, 1)} }

func (o *outbox) wake() {
	select {
	case o.notify <- struct{}{}:
	default:
	}
}

func isInput(t proto.FrameType) bool { return t == proto.FrameStdin || t == proto.FrameStdinEOF }

// put queues a frame; data beyond outboxMax is refused (control frames are
// always accepted).
func (o *outbox) put(t proto.FrameType, p []byte) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if t == proto.FrameStdin && o.bytes+len(p) > outboxMax {
		return false
	}
	f := outFrame{t, append([]byte(nil), p...)}
	if isInput(t) {
		o.data = append(o.data, f)
		o.bytes += len(p)
	} else {
		o.ctl = append(o.ctl, f)
	}
	o.wake()
	return true
}

// next pops the next frame to send, control frames first; input only when
// allowInput (a stream waits for the target's first report).
func (o *outbox) next(allowInput bool) (outFrame, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.ctl) > 0 {
		f := o.ctl[0]
		o.ctl = o.ctl[1:]
		return f, true
	}
	if allowInput && len(o.data) > 0 {
		f := o.data[0]
		o.data = o.data[1:]
		o.bytes -= len(f.p)
		return f, true
	}
	return outFrame{}, false
}

// unget puts back a control frame a broken stream did not take.
func (o *outbox) unget(f outFrame) {
	if isInput(f.t) {
		return // input is sent again from the target's report
	}
	o.mu.Lock()
	o.ctl = append([]outFrame{f}, o.ctl...)
	o.mu.Unlock()
}

// dropInput forgets queued input: kran run sends it again from the offset
// the target reports.
func (o *outbox) dropInput() {
	o.mu.Lock()
	o.data, o.bytes = nil, 0
	o.mu.Unlock()
}
