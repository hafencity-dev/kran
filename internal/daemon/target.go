package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/transport"
	"sync/atomic"
)

// targetSide serves jobs that other nodes send here. Two-phase admission:
// an origin first reserves resources (admit), which are held for
// ReservationTTL until job.start; all admissions are serialized under one
// lock so two origins can never overbook this node.
type targetSide struct {
	d *Daemon

	mu   sync.Mutex
	jobs map[string]*tjob
	// persistSeq numbers record snapshots (under mu); writes run outside
	// mu and skip a snapshot older than the one already written.
	persistSeq uint64
	writeMu    sync.Mutex
	written    uint64
	// manifests: recent slot.diff manifests by origin and hash, the bases
	// of later deltas (peer protocol 1.1).
	manifests *manifestCache
	// holdEnded: loans of the held room ended before they started, job →
	// why (SPEC §6.12): their origin's next step is told busy, with why.
	holdEnded map[string]heldEnd
	// squeezeLast: when this node last ended a job in a memory squeeze;
	// squeezeNoneLogged: when it last logged a squeeze with none to end
	// (squeeze.go).
	squeezeLast       time.Time
	squeezeNoneLogged time.Time
	// holdEvictions counts the loans ended for the class today.
	holdEvictions evictCount
	// beforeExecStart is a test-only synchronization hook called in
	// handleJobStart right after beginStart and right before checking
	// cancellation / calling Exec.Start. Nil in production.
	beforeExecStart func(id string)
}

type tjob struct {
	ID            string
	Origin        string
	Alloc         proto.Resources
	Runtime       proto.RuntimeKind
	Owner         proto.Owner
	Argv          []string
	Slot          *proto.SlotRef
	acquiredSlot  proto.SlotRef // originally acquired slot (for older origins after diff-time swap)
	slotCommitted bool          // true only after Commit (or Diff with plan.Committed) for current Slot
	manifest      *proto.Manifest
	blobs         map[string]int64  // manifest file hash → size: what blob.put takes
	sess          transport.Session // session that admitted it
	reservedAt    time.Time
	busy          int // in-flight prestart operations (holds the reservation)
	slotOps       int // those of them working in the slot
	// canceled: the origin gave the job up (originCanceled) or a hold eviction
	// ended it before start while an operation was in flight; the last one to
	// finish releases (or stops) it.
	canceled       bool
	originCanceled bool
	// starting is open while a job.start runs Exec.Start: whether the job
	// starts is not known until it closes.
	starting chan struct{}
	started  bool
	ended    bool
	endedAt  time.Time
	watching bool

	// heldOver: its origin said it stops on purpose; heartbeats of its old
	// streams do not renew the lease until a stream opens again.
	// heldSess is the session its origin said it stops on; a stream that
	// opens on that very session does not end the hold. leaseMu makes the
	// check of heldOver and the renewal one step against handOverFor.
	heldOver atomic.Bool
	heldSess transport.Session
	leaseMu  sync.RWMutex

	attachMu sync.Mutex // serializes attaching through execenv
	procMu   sync.Mutex // guards proc and phase
	proc     execenv.Process

	phase   proto.Phase
	phaseCh chan struct{}
	// in holds the job's input across streams (created by the first one);
	// startedHere: this daemon started the job, so it saw all its input.
	in          *stdinPump
	startedHere bool
	live        *proto.Resources // sampled every MetricsEvery
	// What decides its lending here (SPEC §6.3), kept across a restart,
	// and how its admission placed it: Borrows (on lent memory) and
	// LendsMem (it may lend memory) set its place in the kill order.
	Labels     map[string]string
	Node       string
	Firm       bool
	LearnedMem int64
	MemCurve   []int64
	NoDocker   bool
	Borrows    bool
	LendsMem   bool
	Kept       bool
	// Rerun: its origin may start it again if kran's lending ends it
	// (admitBody.Rerun): only then may it borrow here.
	Rerun bool
	// HoldLoan: its origin placed it on the room this node holds for a
	// class, lent until a job of the class needs it; HoldEvicted: how
	// often a node ended it for its class before (SPEC §6.12). holdEnd is
	// why this node ends it for its class now ("" while it does not), and
	// holdEndAt since when.
	HoldLoan    bool
	HoldEvicted int
	// HoldEvictedRan: the longest run of an attempt a node ended for its
	// class; holdFrom: when this node admitted the loan (a final loan's
	// lend_max_run counts from it, also over a restart).
	HoldEvictedRan float64
	holdFrom       time.Time
	holdEnd        string
	holdEndAt      time.Time
	// holdKilling: a KILL for it is on its way; holdKillAt: when the last
	// one was sent (the sweep sends it again while the job lives, review
	// R4); holdLate: the log said it outlived holdLateAfter.
	holdKilling bool
	holdKillAt  time.Time
	holdLate    bool
	// Priority is its queue priority (admitBody.Priority); startedAt when
	// its command was started here (zero: restored, or not started). A
	// node in a memory squeeze ends the youngest low-priority job that may
	// be started again (squeeze.go, SPEC §6.3): squeezeEnd is why ("" while
	// it does not), squeezeAt since when; squeezeKilling, squeezeKillAt as
	// holdKilling, holdKillAt.
	Priority       proto.Priority
	startedAt      time.Time
	squeezeEnd     string
	squeezeAt      time.Time
	squeezeKilling bool
	squeezeKillAt  time.Time
	// Needs: what its admission said it --needs (admitBody.Needs); its
	// start must say the same of the rootless-engine class (SPEC §6.15).
	Needs []string
	// victims are the loans this job of the class ended at its admission:
	// its command starts once they are gone (its start fails as busy after Timing.HoldVictimWait).
	victims []string
}

type tjobRecord struct {
	Origin  string            `json:"origin"`
	Alloc   proto.Resources   `json:"alloc"`
	Runtime proto.RuntimeKind `json:"runtime"`
	Slot    *proto.SlotRef    `json:"slot,omitempty"`
	Owner   proto.Owner       `json:"owner"`
	Argv    []string          `json:"argv,omitempty"`
	// Lending (SPEC §6.3): a restored job keeps its firm flag and hold
	// class; an older record has none (it lends CPUs only, as an older
	// origin's job).
	Labels     map[string]string `json:"labels,omitempty"`
	Node       string            `json:"node,omitempty"`
	Firm       bool              `json:"firm,omitempty"`
	LearnedMem int64             `json:"learned_mem,omitempty"`
	MemCurve   []int64           `json:"mem_curve,omitempty"`
	NoDocker   bool              `json:"no_docker,omitempty"`
	HoldLoan   bool              `json:"hold_loan,omitempty"`
	// HoldEvicted, HoldEvictedRan and HoldFrom keep what makes a loan a
	// final loan, and since when, over a restart (SPEC §6.12).
	HoldEvicted    int       `json:"hold_evicted,omitempty"`
	HoldEvictedRan float64   `json:"hold_evicted_ran,omitempty"`
	HoldFrom       time.Time `json:"hold_from,omitzero"`
	// HoldEnd: why this node ends the loan for its class ("" while it does
	// not): kept so that its exit says so after a restart too (review R7).
	HoldEnd string `json:"hold_end,omitempty"`
	// Rerun, Kept (firm or of the hold class where memory is lent),
	// Priority and StartedAt decide whether a squeeze may end it
	// (squeeze.go); SqueezeEnd, why one does: kept so that its exit says
	// so after a restart too. An older record has none: never ended so.
	Rerun      bool           `json:"rerun,omitempty"`
	Kept       bool           `json:"kept,omitempty"`
	Priority   proto.Priority `json:"priority,omitempty"`
	StartedAt  time.Time      `json:"started_at,omitempty"`
	SqueezeEnd string         `json:"squeeze_end,omitempty"`
}

const targetJobsKey = "target.jobs"

func newTargetSide(d *Daemon) *targetSide {
	return &targetSide{d: d, jobs: map[string]*tjob{}, manifests: newManifestCache(manifestCacheEntries), holdEnded: map[string]heldEnd{}}
}

func (t *targetSide) get(id string) *tjob {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.jobs[id]
}

// persistLocked saves the started, unfinished jobs so a restarted daemon
// can account for them and release their slots.
func (t *targetSide) persistLocked() {
	recs := map[string]tjobRecord{}
	for id, j := range t.jobs {
		if j.started && !j.ended {
			recs[id] = tjobRecord{Origin: j.Origin, Alloc: j.Alloc, Runtime: j.Runtime, Slot: j.Slot, Owner: j.Owner, Argv: j.Argv,
				Labels: j.Labels, Node: j.Node, Firm: j.Firm, LearnedMem: j.LearnedMem, MemCurve: j.MemCurve, NoDocker: j.NoDocker,
				HoldLoan: j.HoldLoan, HoldEnd: j.holdEnd, HoldEvicted: j.HoldEvicted, HoldEvictedRan: j.HoldEvictedRan, HoldFrom: j.holdFrom,
				Rerun: j.Rerun, Kept: j.Kept, Priority: j.Priority, StartedAt: j.startedAt, SqueezeEnd: j.squeezeEnd}
		}
	}
	b, _ := json.Marshal(recs)
	t.persistSeq++
	seq := t.persistSeq
	go func() {
		t.writeMu.Lock()
		defer t.writeMu.Unlock()
		if seq < t.written {
			return // a newer snapshot is already stored
		}
		t.d.kvSet(targetJobsKey, string(b))
		t.written = seq
	}()
}

// restore rebuilds the job table after a restart: supervisors kept running
// while the daemon was down.
func (t *targetSide) restore() {
	ex := t.d.deps.Exec
	if ex == nil {
		return
	}
	recs := map[string]tjobRecord{}
	if v, ok := t.d.kvGet(targetJobsKey); ok && v != "" {
		json.Unmarshal([]byte(v), &recs)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	active := ex.Active()
	live := map[string]bool{}
	for _, id := range active {
		live[id] = true
	}
	for id, r := range recs {
		// Ended while the daemon was down: execenv keeps its slot busy
		// until it is released with the recorded SlotRef.
		if !live[id] && r.Slot != nil {
			ex.ReleaseSlot(*r.Slot)
			t.d.logf("target: job %s from %s ended while the daemon was down; released its slot", id, r.Origin)
		}
	}
	for _, id := range active {
		r := recs[id]
		j := &tjob{ID: id, Origin: r.Origin, Alloc: r.Alloc, Runtime: r.Runtime, Slot: r.Slot, Owner: r.Owner, Argv: r.Argv,
			Labels: r.Labels, Node: r.Node, Firm: r.Firm, LearnedMem: r.LearnedMem, MemCurve: r.MemCurve, NoDocker: r.NoDocker,
			HoldLoan: r.HoldLoan, holdEnd: r.HoldEnd, HoldEvicted: r.HoldEvicted, HoldEvictedRan: r.HoldEvictedRan, holdFrom: r.HoldFrom, started: true, phaseCh: make(chan struct{}), reservedAt: t.d.now(),
			Rerun: r.Rerun, Kept: r.Kept, Priority: r.Priority, startedAt: r.StartedAt, squeezeEnd: r.SqueezeEnd}
		if j.holdEnd != "" {
			j.holdEndAt = t.d.now() // the sweep sends its KILL again
		}
		if j.squeezeEnd != "" {
			j.squeezeAt = t.d.now() // the sweep sends its KILL again
		}
		t.jobs[id] = j
		// Account for it again; it runs whether or not it still fits.
		t.d.deps.Sched.Restore(j.asJob(), scheduler.Placement{JobID: id, Node: t.d.self, Runtime: j.Runtime, Alloc: j.Alloc, HoldLoan: j.HoldLoan,
			HoldFrom: j.holdFrom})
		t.d.logf("target: job %s from %s still running; waiting for its origin to reattach", id, r.Origin)
		t.startWatchLocked(j)
	}
	t.persistLocked()
}

// --- admission ---

func (t *targetSide) selfCapacity() proto.Resources {
	info := t.d.nodeInfo()
	c := proto.Resources{
		CPUs: float64(info.CPUs) - t.d.reserve().CPUs,
		Mem:  info.MemTotal - t.d.reserve().Mem,
	}
	if c.CPUs < 0 {
		c.CPUs = 0
	}
	if c.Mem < 0 {
		c.Mem = 0
	}
	return c
}

// slotState is this node's workspace slots (SPEC §6.7), nil when its
// executor does not report them.
func (d *Daemon) slotState() *proto.SlotState {
	if s, ok := d.deps.Exec.(interface{ Slots() proto.SlotState }); ok && s != nil {
		st := s.Slots()
		return &st
	}
	return nil
}

func (t *targetSide) diskFloorReason() string {
	info := t.d.nodeInfo()
	m := t.d.deps.Prober.Sample()
	if m.DiskFree <= 0 || info.DiskTotal <= 0 {
		return ""
	}
	floor := proto.DiskFloor(info.DiskTotal)
	if m.DiskFree < floor {
		return fmt.Sprintf("disk: %s free on %s, below the %s floor", humanBytes(m.DiskFree), t.d.self, humanBytes(floor))
	}
	return ""
}

type admitError struct {
	code string
	msg  string
}

func (e *admitError) Error() string { return e.msg }

func (j *tjob) asJob() *proto.Job {
	return &proto.Job{
		Spec: proto.JobSpec{ID: j.ID, Argv: j.Argv, Owner: j.Owner, Labels: j.Labels,
			Req: proto.Requirements{Node: j.Node, Firm: j.Firm, NoDocker: j.NoDocker, RerunEvicted: j.Rerun,
				HoldLoan: j.HoldLoan, HoldEvicted: j.HoldEvicted, HoldEvictedRan: j.HoldEvictedRan}},
		Estimate: proto.Estimate{CPUs: j.Alloc.CPUs, Mem: j.Alloc.Mem, Source: "origin", LearnedMem: j.LearnedMem,
			MemCurve: j.MemCurve},
		Origin: j.Origin,
	}
}

// maxWaitedS bounds an origin's waited_s (seconds): a day is far beyond any
// wait that matters, and a huge or hostile figure cannot overflow the
// duration (the loan's grace counts from its placement in any case,
// scheduler.yielded).
const maxWaitedS = 24 * 3600

// waitedSince is the waited_s an origin sends for a job queued at queuedAt
// (0: none known).
func waitedSince(now, queuedAt time.Time) float64 {
	if queuedAt.IsZero() {
		return 0
	}
	return max(0, now.Sub(queuedAt).Seconds())
}

// queuedAtFromWaited is the queue time an origin's waited_s says (zero when
// it says none: absent, negative, NaN).
func queuedAtFromWaited(now time.Time, waitedS float64) time.Time {
	if !(waitedS > 0) {
		return time.Time{}
	}
	return now.Add(-time.Duration(min(waitedS, maxWaitedS) * float64(time.Second)))
}

// admit reserves resources for a job another origin wants to run here.
// The scheduler decides (Admit is serialized there, so two origins cannot
// overbook this node); this table adds the reservation TTL, slots and the
// job's lifecycle on this side.
func (t *targetSide) admit(id, origin string, b admitBody, sess transport.Session) error {
	d := t.d
	if d.deps.Exec == nil {
		return &admitError{codeNotAccepting, fmt.Sprintf("%s cannot run jobs for other nodes (its executor failed to start; see kran doctor %s)", d.self, d.self)}
	}
	if d.cfg.NativeOff && (b.Runtime == proto.RuntimeNative || b.Runtime == "") {
		// Its owner runs other machines' jobs only in its Linux container
		// (runtime.native.enabled = false), whatever an origin placed.
		return &admitError{codeRefused, nativeOffReason(d.self)}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if j := t.jobs[id]; j != nil && !j.ended {
		if j.Origin != origin { // IDs are not secret; never follow another origin's job
			return &admitError{codeBusy, fmt.Sprintf("job id %s is already in use on %s by another node; run the job again", id, d.self)}
		}
		if j.started {
			return &admitError{codeJobStarted, fmt.Sprintf("job %s already started on %s", id, d.self)}
		}
		if j.canceled {
			// The origin gave this placement up while a step of it (a slot
			// commit on a slow disk) was still running; it is released when
			// that ends. The origin asks again then, not into a placement
			// it has abandoned.
			return &admitError{codeBusy, fmt.Sprintf("%s: the previous placement of job %s is still finishing its sync", d.self, id)}
		}
		j.reservedAt = d.now()
		j.sess = sess
		return nil
	}
	if why := d.refusesGuest(origin, b.Facts, proto.AcceptJob{Node: b.Node, Labels: b.Labels, Owner: b.Owner}); why != "" {
		d.logf("accept: refused job %s of %s at admission: %s", id, origin, why)
		return &admitError{codeRefused, why}
	}
	if why := d.rootlessRefusal(b.Needs, b.Runtime); why != "" {
		d.logf("accept: refused job %s of %s at admission: %s", id, origin, why)
		return &admitError{codeRefused, why}
	}
	delete(t.holdEnded, id) // placed here again: a new reservation
	// What a hold judges (SPEC §6.12) and what decides lending (§6.3); an
	// older origin sends none of them.
	j := &tjob{ID: id, Origin: origin, Alloc: b.Alloc, Runtime: b.Runtime, Owner: b.Owner, Argv: b.Argv,
		Labels: b.Labels, Node: b.Node, Firm: b.Firm, LearnedMem: b.LearnedMem, MemCurve: b.MemCurve, NoDocker: b.NoDocker,
		Rerun: b.Rerun, HoldLoan: b.HoldLoan, HoldEvicted: b.HoldEvicted, HoldEvictedRan: b.HoldEvictedRan, Priority: b.Priority, Needs: b.Needs,
		sess: sess, reservedAt: d.now(), holdFrom: d.now(), phaseCh: make(chan struct{})}
	job := j.asJob()
	job.Estimate.Duration = b.Duration
	job.Spec.Workspace.RepoID = b.RepoID
	job.QueuedAt = queuedAtFromWaited(d.now(), b.WaitedS)
	pl, err := d.deps.Sched.Admit(job, b.Runtime)
	if err != nil {
		var ae *scheduler.AdmitError
		if errors.As(err, &ae) {
			return &admitError{ae.Code, ae.Reason}
		}
		return &admitError{codeInternal, err.Error()}
	}
	j.Alloc, j.Borrows, j.LendsMem, j.Kept, j.HoldLoan = pl.Alloc, pl.Borrows, pl.LendsMem, pl.Kept, pl.HoldLoan
	t.jobs[id] = j
	// A job of the class may have taken the room of loans: they end now
	// (SPEC §6.12), and its command waits for them.
	j.victims = t.endHoldLoansLocked()
	if r := d.cfg.Accept.Rule; r.Hold != nil && r.HeldFrom(proto.AcceptJob{Node: b.Node, Labels: b.Labels, Owner: b.Owner}) == (proto.Resources{}) {
		// A job of the class: also every loan an earlier one ended that is
		// not gone yet; its admission counted their room as given back,
		// its command waits until they are gone (review R4).
		for _, o := range t.jobs {
			if o.holdEnd != "" && (o.started || o.starting != nil) && !o.ended && !slices.Contains(j.victims, o.ID) {
				j.victims = append(j.victims, o.ID)
			}
		}
	}
	return nil
}

// endHoldLoansLocked ends the loans of the held room the scheduler gives
// up (SPEC §6.12): a job of the class needs their room, or a connected
// linked machine does not know loans. A started one gets KILL at once (no
// grace: the class needs the room now; it is first in the kernel's kill
// order meanwhile), and its exit says that kran ended it for the class; its
// origin starts it again. One that has not started loses its reservation,
// and its origin's next step is told busy, with why. Callers hold t.mu.
func (t *targetSide) endHoldLoansLocked() []string {
	var ended []string
	for _, ev := range t.d.deps.Sched.EndHoldLoans() {
		j := t.jobs[ev.Job]
		if j == nil || j.ended || j.holdEnd != "" {
			continue
		}
		ended = append(ended, j.ID)
		j.holdEnd, j.holdEndAt = ev.Why, t.d.now()
		t.d.logf("target: ending job %s from %s on the held room: %s", j.ID, j.Origin, ev.Why)
		if !j.started {
			t.holdEnded[j.ID] = heldEnd{why: ev.Why, at: t.d.now()}
			if j.slotOps > 0 {
				j.canceled = true
			} else {
				t.releaseLocked(j, "its held room was given to the class")
			}
			continue
		}
		t.killLoanLocked(j)
	}
	if len(ended) > 0 {
		t.persistLocked() // its exit says why after a restart too (review R7)
	}
	return ended
}

// holdLateAfter: a loan still running this long after it was told to end
// is named in the log. How long a job of the class waits for the loans it
// ended is Timing.HoldVictimWait.
const holdLateAfter = 30 * time.Second

// killLoanLocked sends a loan the node ends for its class KILL, one at a
// time; the sweep sends it again while the job lives (a failed or hung
// docker kill, review R4). Callers hold t.mu.
func (t *targetSide) killLoanLocked(j *tjob) {
	if j.holdKilling || j.ended || !j.started {
		return
	}
	j.holdKilling = true
	t.d.goLoop(func(ctx context.Context) {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		proc, err := t.ensureProc(pctx, j)
		cancel()
		if err == nil {
			err = proc.Signal("KILL")
		}
		t.mu.Lock()
		j.holdKilling, j.holdKillAt = false, t.d.now()
		t.mu.Unlock()
		if err != nil {
			t.d.logf("target: ending job %s for the held class: %v (sent again at the next sweep)", j.ID, err)
		}
	})
}

// retryHoldKillsLocked sends KILL again to every loan being ended for the
// class that still lives, and names in the log one that outlived
// holdLateAfter (review R4). Callers hold t.mu.
func (t *targetSide) retryHoldKillsLocked(now time.Time) {
	for _, j := range t.jobs {
		if j.holdEnd == "" || !j.started || j.ended {
			continue
		}
		if !j.holdLate && now.Sub(j.holdEndAt) > holdLateAfter {
			j.holdLate = true
			t.d.logf("target: job %s from %s still runs %s after it was told to end for the held class; KILL is sent again at every sweep", j.ID, j.Origin, holdLateAfter)
		}
		if now.Sub(j.holdKillAt) >= time.Second {
			t.killLoanLocked(j)
		}
	}
}

// waitVictims holds a job of the class until the loans it ended are gone,
// at most Timing.HoldVictimWait: its admission counted the memory they use
// as given back, so its command never starts while one of them still runs
// (SPEC §6.12; review of 2026-12-01: before, it started after 15 s beside a
// loan whose KILL hung). It returns the loans still alive at the end (the
// caller then fails the start as busy), and the memory of those that are
// gone and when the last of them went (by their asks).
func (t *targetSide) waitVictims(j *tjob) (alive []string, freed int64, gone time.Time) {
	t.mu.Lock()
	victims := j.victims
	t.mu.Unlock()
	if len(victims) == 0 {
		return nil, 0, time.Time{}
	}
	deadline := t.d.now().Add(t.d.t.HoldVictimWait)
	for {
		alive = alive[:0]
		t.mu.Lock()
		for _, id := range victims {
			if v := t.jobs[id]; v != nil && (v.started || v.starting != nil) && !v.ended {
				alive = append(alive, id)
			}
		}
		t.mu.Unlock()
		if len(alive) == 0 || !t.d.now().Before(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.mu.Lock()
	for _, id := range victims {
		if v := t.jobs[id]; v != nil && v.ended {
			freed += v.Alloc.Mem
			if v.endedAt.After(gone) {
				gone = v.endedAt
			}
		}
	}
	t.mu.Unlock()
	if len(alive) == 0 {
		alive = nil
	}
	return alive, freed, gone
}

// capMemAfterVictims is the memory available for the memory cap of a job of
// the class in a runtime with memory of its own once the loans it ended are
// gone (review R5b): the runtime's own figures are read every few seconds
// and count as fresh for longer, so a reading may predate their exit. A
// reading from inside the runtime taken after they went is the witness;
// otherwise what they held (freed, by their asks) is added back. Never more
// than the runtime's size. avail is runtimeMemAvailable's figure (0: the
// runtime shares the host's memory, left as it is).
func capMemAfterVictims(info proto.NodeInfo, kind proto.RuntimeKind, m proto.NodeMetrics, avail, freed int64, gone time.Time) int64 {
	rt := runtimeInfo(info, kind)
	if avail <= 0 || freed <= 0 || rt == nil {
		return avail
	}
	if in := m.Runtimes[kind].Inside; in != nil && in.Time.After(gone) {
		return max(0, min(rt.Mem, in.MemAvailable))
	}
	return min(rt.Mem, avail+freed)
}

// holdLoans is this node's loans of its held room as it reports them
// (SPEC §6.12), with today's count of loans it ended for its class.
func (t *targetSide) holdLoans(snap scheduler.Snapshot) *proto.HoldLoans {
	h := snap.HoldLoans
	if h == nil {
		return nil
	}
	out := *h
	out.EvictedToday = t.holdEvictions.today(t.d.now())
	return &out
}

type heldEnd struct {
	why string
	at  time.Time
}

// holdExit is the exit of a loan this node ended for its class (SPEC
// §6.12): kran's doing, not the command's, and its origin starts it again.
// Its wall time says how long the attempt ran (a final loan is not offered
// to a job whose ended attempt ran lend_max_run or longer): the runtime's
// figure, else since its command started here.
func (j *tjob) holdExit(ex proto.Exit, now time.Time) proto.Exit {
	if ex.State == proto.JobSucceeded {
		// It finished by itself before the KILL reached it: its own exit.
		return ex
	}
	if ex.Usage.WallSeconds <= 0 && !j.startedAt.IsZero() {
		ex.Usage.WallSeconds = max(0, now.Sub(j.startedAt).Seconds())
	}
	ex.State, ex.Code, ex.Signal = proto.JobInfraErr, proto.ExitInfra, "KILL"
	ex.Evicted, ex.HoldEvicted, ex.Reason = true, true, j.holdEnd
	return ex
}

// runtimeMemAvailable is the memory available in a runtime that has
// memory of its own (SPEC §6.3): what bounds the memory cap of a job
// started there (proto.MemCap). The smallest of the runtime's size, its
// live figure and a good reading from inside it. 0 for a runtime that
// shares the host's memory: the host's available memory applies.
func runtimeMemAvailable(info proto.NodeInfo, kind proto.RuntimeKind, m proto.NodeMetrics) int64 {
	rt := runtimeInfo(info, kind)
	if rt == nil || !rt.OwnMemory(info) {
		return 0
	}
	avail := rt.Mem
	if rm, ok := m.Runtimes[kind]; ok {
		if rm.MemAvailable > 0 {
			avail = min(avail, rm.MemAvailable)
		}
		if rm.Inside.Good(m.Time) {
			avail = min(avail, rm.Inside.MemAvailable)
		}
	}
	return max(avail, 0)
}

func runtimeInfo(info proto.NodeInfo, rt proto.RuntimeKind) *proto.Runtime {
	for i := range info.Runtimes {
		if info.Runtimes[i].Kind == rt {
			return &info.Runtimes[i]
		}
	}
	return nil
}

// cancelLocked drops a reservation the origin gave up. With an operation
// in flight (slot.acquire, commit, job.start …) the slot is still in use:
// the operation releases it when it ends (end), or stops the job it
// started (handleJobStart).
func (t *targetSide) cancelLocked(j *tjob, why string) {
	if j.started {
		return
	}
	if j.slotOps > 0 {
		j.canceled = true
		j.originCanceled = true
		return
	}
	t.releaseLocked(j, why)
}

// releaseLocked drops a reservation that never started.
func (t *targetSide) releaseLocked(j *tjob, why string) {
	if j.started {
		return
	}
	if j.Slot != nil && t.d.deps.Exec != nil {
		t.d.deps.Exec.ReleaseSlot(*j.Slot)
	}
	j.Slot = nil
	delete(t.jobs, j.ID)
	t.d.deps.Sched.Release(j.ID, nil)
	t.d.logf("target: released reservation of job %s from %s (%s)", j.ID, j.Origin, why)
}

// sessionClosed releases reservations made over a session that ended
// before their job started: the origin's pipeline died with it.
func (t *targetSide) sessionClosed(s transport.Session) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, j := range t.jobs {
		if j.sess == s && !j.started && j.busy == 0 {
			t.releaseLocked(j, "origin connection closed")
		}
	}
}

func (t *targetSide) sweepLoop(ctx context.Context) {
	every := t.d.t.ReservationTTL / 6
	if every < 50*time.Millisecond {
		every = 50 * time.Millisecond
	}
	tk := time.NewTicker(every)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
		t.sweep()
	}
}

func (t *targetSide) sweep() {
	now := t.d.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, j := range t.jobs {
		switch {
		case !j.started && j.busy == 0 && now.Sub(j.reservedAt) > t.d.t.ReservationTTL:
			t.releaseLocked(j, "no job.start within "+t.d.t.ReservationTTL.String())
		case j.ended && now.Sub(j.endedAt) > 10*time.Minute:
			delete(t.jobs, id)
		}
	}
	for id, h := range t.holdEnded {
		if now.Sub(h.at) > 10*time.Minute {
			delete(t.holdEnded, id)
		}
	}
	// Loans of the held room to end now (SPEC §6.12): a connected linked
	// machine does not know them, or the hold no longer lends; and KILL
	// again to those that still live (review R4).
	t.endHoldLoansLocked()
	t.retryHoldKillsLocked(now)
	// A memory squeeze ends the youngest low-priority job that may be
	// started again (squeeze.go, SPEC §6.3), and KILL again to those that
	// still live.
	t.squeezeLocked(now)
	t.retrySqueezeKillsLocked(now)
}

// offeredInfo is this node's info as other machines see it: without its
// native runtime where its owner keeps other machines' jobs out of it
// (runtime.native.enabled = false), so every scheduler places them
// elsewhere or in its container, and says why.
func (t *targetSide) offeredInfo() proto.NodeInfo {
	info := t.d.nodeInfo()
	if !t.d.cfg.NativeOff {
		return info
	}
	rts := make([]proto.Runtime, len(info.Runtimes))
	copy(rts, info.Runtimes)
	for i := range rts {
		if rts[i].Kind == proto.RuntimeNative {
			rts[i].Available, rts[i].Reason = false, nativeOffReason(t.d.self)
		}
	}
	info.Runtimes = rts
	return info
}

// nativeOffReason says why a machine takes no native jobs of others.
func nativeOffReason(node string) string {
	return "native runs are off on " + node + " (its runtime.native.enabled = false: jobs of other machines run there only in its Linux container)"
}

// status is what this node tells subscribed peers.
func (t *targetSide) status() peerStatus {
	d := t.d
	snap := d.deps.Sched.Snapshot()
	st := peerStatus{
		Info:            t.offeredInfo(),
		Metrics:         d.deps.Prober.Sample(),
		Capacity:        t.selfCapacity(),
		Reserve:         d.reserve(),
		Accepts:         d.cfg.Accept.Enabled && d.deps.Exec != nil,
		Draining:        d.draining.Load(),
		Degraded:        t.diskFloorReason(),
		MaxJobs:         d.cfg.Accept.MaxJobs,
		Allocated:       snap.Allocated[d.self],
		AllocatedJobs:   append([]string{}, snap.Jobs[d.self]...),
		Running:         snap.Running[d.self],
		Free:            snap.Free[d.self],
		FreeByRuntime:   snap.FreeByRuntime[d.self],
		Guests:          t.guests(),
		Slots:           d.slotState(),
		InUse:           resourcesPtr(snap.InUse[d.self]),
		HoldInUse:       holdInUse(snap, d.self),
		MeasuredBooking: d.cfg.Accept.measuredBooking(),
		Lends:           d.cfg.Accept.lends(),
		MemByUse:        true,
		EvictedToday:    d.evictions.today(d.now()),
		RuntimeOOMToday: d.runtimeOOMs.today(d.now()),
		OwnCapToday:     d.ownCaps.today(d.now()),
		HoldLoans:       t.holdLoans(snap),
		KnowsHoldLoans:  true,
		Booked:          resourcesPtr(snap.Booked[d.self]),
		BookedByAsk:     bookedByAsk(snap, d.self),
		LoopbackRefusal: d.loopback.Load(),
		RootlessEngine:  d.rootless.Load(),
	}
	if on, by, at := d.peers.selfDrain(); on {
		st.DrainedBy, st.DrainedAt = by, at
	}
	st.ReserveBy, st.ReserveAt = d.reserveSetBy()
	st.Unread = d.unread(st.Metrics, st.Info)
	st.AskLimit = d.cfg.Accept.askLimit(st.Capacity, st.HoldInUse)
	st.CPULend = d.cfg.Accept.cpuLend()
	st.IOGate = d.ioGate.state(d.now())
	st.AcceptRule = d.acceptRule()
	t.mu.Lock()
	for _, j := range t.jobs {
		if !j.ended {
			st.Allocs = append(st.Allocs, allocInfo{JobID: j.ID, Origin: j.Origin, Res: j.Alloc, Running: j.started, Live: j.live})
		}
	}
	t.mu.Unlock()
	sort.Slice(st.Allocs, func(i, j int) bool { return st.Allocs[i].JobID < st.Allocs[j].JobID })
	return st
}

// guests lists the jobs other origins run (or reserved) here.
func (t *targetSide) guests() []proto.JobRef {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []proto.JobRef
	for _, j := range t.jobs {
		if j.ended {
			continue
		}
		out = append(out, proto.JobRef{ID: j.ID, Origin: j.Origin, Owner: j.Owner,
			Argv: append([]string(nil), j.Argv...), Alloc: j.Alloc, Live: j.live})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// sampleLive measures running guest jobs and tells the scheduler (called
// every MetricsEvery; Live() runs outside the lock).
func (t *targetSide) sampleLive() {
	type item struct {
		j *tjob
		p execenv.Process
	}
	var items []item
	t.mu.Lock()
	for _, j := range t.jobs {
		if j.started && !j.ended {
			if p := j.process(); p != nil {
				items = append(items, item{j, p})
			}
		}
	}
	t.mu.Unlock()
	for _, it := range items {
		l := it.p.Live()
		t.mu.Lock()
		it.j.live = &l
		t.mu.Unlock()
		t.d.deps.Sched.UpdateJobUsage(it.j.ID, l)
	}
}

func (t *targetSide) runningRemote() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, j := range t.jobs {
		if j.started && !j.ended {
			n++
		}
	}
	return n
}

// --- job processes ---

func (j *tjob) setPhase(p proto.Phase) {
	// called by execenv from its own goroutines
	j.procMu.Lock()
	j.phase = p
	close(j.phaseCh)
	j.phaseCh = make(chan struct{})
	j.procMu.Unlock()
}

func (j *tjob) currentPhase() (proto.Phase, <-chan struct{}) {
	j.procMu.Lock()
	defer j.procMu.Unlock()
	return j.phase, j.phaseCh
}

func (j *tjob) process() execenv.Process {
	j.procMu.Lock()
	defer j.procMu.Unlock()
	return j.proc
}

// ensureProc returns the job's process, attaching through execenv when this
// daemon did not start it (restart).
func (t *targetSide) ensureProc(ctx context.Context, j *tjob) (execenv.Process, error) {
	j.attachMu.Lock()
	defer j.attachMu.Unlock()
	if p := j.process(); p != nil {
		return p, nil
	}
	p, err := t.d.deps.Exec.Attach(ctx, j.ID)
	if err != nil {
		return nil, err
	}
	j.procMu.Lock()
	j.proc = p
	j.procMu.Unlock()
	return p, nil
}

func (j *tjob) setProc(p execenv.Process) {
	j.procMu.Lock()
	j.proc = p
	j.procMu.Unlock()
}

func (t *targetSide) startWatchLocked(j *tjob) {
	if j.watching {
		return
	}
	j.watching = true
	t.d.goLoop(func(ctx context.Context) { t.watch(ctx, j) })
}

// watch waits for the job to end, then frees its slot and allocation.
func (t *targetSide) watch(ctx context.Context, j *tjob) {
	p, err := t.ensureProc(ctx, j)
	var ex proto.Exit
	if err == nil {
		ex, err = p.Wait(ctx)
	}
	if ctx.Err() != nil {
		return // daemon stopping: the supervisor lives on; the next daemon resumes
	}
	if err != nil {
		t.d.logf("target: job %s: %v", j.ID, err)
	}
	t.mu.Lock()
	j.ended = true
	j.endedAt = t.d.now()
	if j.in != nil {
		j.in.close()
	}
	slot := j.Slot
	t.persistLocked()
	t.mu.Unlock()
	if slot != nil && t.d.deps.Exec != nil {
		t.d.deps.Exec.ReleaseSlot(*slot)
	}
	u := ex.Usage
	t.d.deps.Sched.Release(j.ID, &u)
	t.mu.Lock()
	held := j.holdEnd != "" && ex.State != proto.JobSucceeded
	squeezed := j.squeezeEnd != "" && ex.State != proto.JobSucceeded
	t.mu.Unlock()
	switch {
	case held:
		t.holdEvictions.record(t.d.now())
	case squeezed:
		t.d.evictions.record(t.d.now()) // a squeeze end (SPEC §6.3)
	case ex.RuntimeOOM:
		t.d.runtimeOOMs.record(t.d.now())
	case ex.OwnCap:
		t.d.ownCaps.record(t.d.now())
	case ex.Evicted:
		t.d.evictions.record(t.d.now())
	}
	t.d.publishSelf()
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	f := float64(n)
	for _, u := range []string{"KiB", "MiB", "GiB", "TiB"} {
		f /= unit
		if f < unit {
			if f >= 10 {
				return fmt.Sprintf("%.0f %s", f, u)
			}
			return fmt.Sprintf("%.1f %s", f, u)
		}
	}
	return fmt.Sprintf("%.0f PiB", f/unit)
}

// inputPump returns the job's input queue, starting its writer on first use.
func (t *targetSide) inputPump(j *tjob, proc execenv.Process) *stdinPump {
	t.mu.Lock()
	defer t.mu.Unlock()
	if j.in != nil {
		return j.in
	}
	q := newStdinPump(t.d.t.StdinQueue, j.startedHere)
	j.in = q
	if j.ended {
		q.close()
		return q
	}
	t.d.goLoop(func(ctx context.Context) {
		w := proc.Stdin()
		if w == nil {
			q.close()
			return
		}
		q.run(ctx, w)
	})
	return q
}

// handOverFor marks the running jobs run for origin as handed over (their
// supervisors wait HandoverTTL for the next heartbeat) and returns how many.
func (t *targetSide) handOverFor(origin string, s transport.Session) int {
	if t.d.deps.Exec == nil {
		return 0
	}
	var ids []string
	t.mu.Lock()
	for id, j := range t.jobs {
		if j.Origin == origin && j.started && !j.ended {
			j.leaseMu.Lock() // no heartbeat is between its check and its renewal
			j.heldOver.Store(true)
			j.heldSess = s
			j.leaseMu.Unlock()
			ids = append(ids, id)
		}
	}
	t.mu.Unlock()
	return t.d.deps.Exec.HandOver(ids)
}

// reservations counts admitted jobs that have not started yet (they would
// not survive a daemon restart).
func (t *targetSide) reservations() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, j := range t.jobs {
		if !j.started && !j.ended {
			n++
		}
	}
	return n
}

// inHeldClass reports whether a job of these facts is of this node's hold
// class (accept.hold, SPEC §6.12); false where the node holds nothing.
func (d *Daemon) inHeldClass(j proto.AcceptJob) bool {
	r := d.cfg.Accept.Rule
	return r.Hold != nil && r.HeldFrom(j) == (proto.Resources{})
}

// heldClassBusy reports whether a job of the node's held class runs here or
// waits here (reserved, not ended): no pause for the caches starts then
// (SPEC §6.2).
func (t *targetSide) heldClassBusy() bool {
	if t.d.cfg.Accept.Rule.Hold == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, j := range t.jobs {
		if !j.ended && !j.canceled && t.d.inHeldClass(proto.AcceptJob{Node: j.Node, Labels: j.Labels, Owner: j.Owner}) {
			return true
		}
	}
	return false
}
