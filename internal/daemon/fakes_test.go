package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/metrics"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// ---------------------------------------------------------------------------
// fake scheduler: a placement policy function over the pushed node states.

type placeFunc func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool)

// unplaceablePrefix: a placeFunc that answers not ok with a reason that
// starts so resolves the job's ticket as the real scheduler does for a job
// that can run nowhere (scheduler.UnplaceableError, the rest the reason).
const unplaceablePrefix = "unplaceable: "

type fakeSched struct {
	mu       sync.Mutex
	origin   string
	nodes    map[string]proto.NodeState
	queue    []*fticket
	alloc    map[string]scheduler.Placement
	place    placeFunc
	released []string
	rejects  []string
	rejErrs  []error // each Reject's error, in order
	jobs     map[string]proto.Job
	rej      map[string]map[string]bool
	foreign  map[string]scheduler.Placement
	usage    map[string]proto.Resources
	// admitBorrows: Admit places guests that may be started again on lent
	// memory (SPEC §6.3); admitBorrowsAll places every guest there (an
	// older node's admission, which does not ask). admitted keeps every
	// admitted job's requirements, in order.
	admitBorrows, admitBorrowsAll bool
	admitted                      []proto.Requirements
}

type fticket struct {
	job      proto.Job
	rejected map[string]bool
	done     chan struct{}
	p        scheduler.Placement
	err      error
	updates  chan string
	reason   string
}

func newFakeSched(origin string, place placeFunc) *fakeSched {
	return &fakeSched{origin: origin, nodes: map[string]proto.NodeState{}, alloc: map[string]scheduler.Placement{}, place: place,
		jobs: map[string]proto.Job{}, rej: map[string]map[string]bool{},
		foreign: map[string]scheduler.Placement{}, usage: map[string]proto.Resources{}}
}

func (t *fticket) JobID() string          { return t.job.Spec.ID }
func (t *fticket) Updates() <-chan string { return t.updates }
func (t *fticket) Wait(ctx context.Context) (scheduler.Placement, error) {
	select {
	case <-t.done:
		return t.p, t.err
	case <-ctx.Done():
		return scheduler.Placement{}, ctx.Err()
	}
}

func (s *fakeSched) newTicket(j proto.Job, rejected map[string]bool) *fticket {
	return &fticket{job: j, rejected: rejected, done: make(chan struct{}), updates: make(chan string, 8)}
}

func (s *fakeSched) Submit(job *proto.Job) scheduler.Ticket {
	t := s.newTicket(cloneJob(*job), map[string]bool{})
	s.mu.Lock()
	s.jobs[job.Spec.ID] = cloneJob(*job)
	s.queue = append(s.queue, t)
	s.mu.Unlock()
	s.Kick()
	return t
}

func (s *fakeSched) Cancel(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.queue {
		if t.job.Spec.ID == id {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			t.err = context.Canceled
			close(t.done)
			return
		}
	}
}

func (s *fakeSched) Release(id string, u *proto.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.alloc, id)
	delete(s.foreign, id)
	s.released = append(s.released, id)
}

func (s *fakeSched) Reject(id, node string, err error) scheduler.Ticket {
	s.mu.Lock()
	delete(s.alloc, id)
	s.rejects = append(s.rejects, node)
	s.rejErrs = append(s.rejErrs, err)
	j, ok := s.jobs[id]
	var ae *scheduler.AdmitError
	busy := errors.As(err, &ae) && (ae.Code == "busy" || ae.Code == "max_jobs")
	restricted := ok && (j.Spec.Req.Node == node || j.Spec.Req.Prefer == proto.PreferRemote || j.Spec.NoFallback)
	if !(busy && restricted) {
		if s.rej[id] == nil {
			s.rej[id] = map[string]bool{}
		}
		s.rej[id][node] = true
	}
	rej := map[string]bool{}
	for k := range s.rej[id] {
		rej[k] = true
	}
	t := s.newTicket(j, rej)
	s.queue = append(s.queue, t)
	s.mu.Unlock()
	if busy && restricted {
		go func() {
			time.Sleep(50 * time.Millisecond)
			s.Kick()
		}()
	} else {
		s.Kick()
	}
	return t
}

func (s *fakeSched) rejectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rejects)
}

func (s *fakeSched) allocCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.alloc)
}

func (s *fakeSched) UpdateNode(n proto.NodeState) {
	s.mu.Lock()
	s.nodes[n.Info.Name] = n
	s.mu.Unlock()
	s.Kick()
}

func (s *fakeSched) RemoveNode(name string) {
	s.mu.Lock()
	delete(s.nodes, name)
	s.mu.Unlock()
}

func (s *fakeSched) SetPriority(id string, p proto.Priority) {}

func (s *fakeSched) Snapshot() scheduler.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := scheduler.Snapshot{Reasons: map[string]string{}, Allocated: map[string]proto.Resources{},
		Free: map[string]proto.Resources{}, Running: map[string]int{}}
	for _, t := range s.queue {
		snap.Queue = append(snap.Queue, t.job.Spec.ID)
		snap.Reasons[t.job.Spec.ID] = t.reason
	}
	snap.Jobs = map[string][]string{}
	snap.Placements = map[string]scheduler.Placement{}
	for id, p := range s.alloc {
		// Booked at half its alloc, as if it lent the rest (SPEC §6.3).
		p.Booked = proto.Resources{CPUs: p.Alloc.CPUs / 2, Mem: p.Alloc.Mem / 2}
		snap.Placements[id] = p
	}
	for _, m := range []map[string]scheduler.Placement{s.alloc, s.foreign} {
		for _, p := range m {
			a := snap.Allocated[p.Node]
			a.CPUs += p.Alloc.CPUs
			a.Mem += p.Alloc.Mem
			snap.Allocated[p.Node] = a
			snap.Running[p.Node]++
			snap.Jobs[p.Node] = append(snap.Jobs[p.Node], p.JobID)
		}
	}
	return snap
}

// EndHoldLoans: the fake scheduler lends no held room.
func (s *fakeSched) EndHoldLoans() []scheduler.HoldEviction { return nil }

// Restore records the allocation without checks.
func (s *fakeSched) Restore(job *proto.Job, pl scheduler.Placement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.foreign[job.Spec.ID]; ok {
		return
	}
	pl.JobID = job.Spec.ID
	s.foreign[pl.JobID] = pl
}

// Admit: capacity of the self node minus every allocation there.
func (s *fakeSched) Admit(job *proto.Job, rt proto.RuntimeKind) (scheduler.Placement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := job.Spec.ID
	if p, ok := s.foreign[id]; ok {
		return p, nil
	}
	n, ok := s.nodes[s.origin]
	if !ok {
		return scheduler.Placement{}, &scheduler.AdmitError{Code: "unknown", Reason: s.origin + ": not ready yet"}
	}
	if n.Status == proto.NodeDraining {
		return scheduler.Placement{}, &scheduler.AdmitError{Code: "draining", Reason: s.origin + ": draining"}
	}
	capMem := n.Capacity.Mem
	if capMem == 0 {
		capMem = n.Info.MemTotal - n.Reserve.Mem
	}
	var used int64
	for _, m := range []map[string]scheduler.Placement{s.alloc, s.foreign} {
		for _, p := range m {
			if p.Node == s.origin {
				used += p.Alloc.Mem
			}
		}
	}
	res := proto.Resources{CPUs: job.Estimate.CPUs, Mem: job.Estimate.Mem}
	if res.Mem > capMem-used {
		return scheduler.Placement{}, &scheduler.AdmitError{Code: "busy",
			Reason: fmt.Sprintf("%s: needs %s, has %s free", s.origin, humanBytes(res.Mem), humanBytes(capMem-used))}
	}
	p := scheduler.Placement{JobID: id, Node: s.origin, Runtime: rt, Alloc: res, Reason: "admitted",
		Borrows: s.admitBorrowsAll || s.admitBorrows && job.Spec.MayBorrow()}
	s.admitted = append(s.admitted, job.Spec.Req)
	s.foreign[id] = p
	return p, nil
}

func (s *fakeSched) ClassBehindLoans(string, proto.JobSpec) string { return "" }

func (s *fakeSched) UpdateJobUsage(id string, live proto.Resources) {
	s.mu.Lock()
	s.usage[id] = live
	s.mu.Unlock()
}

func (s *fakeSched) Kick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	nodes := map[string]proto.NodeState{}
	for k, v := range s.nodes {
		nodes[k] = v
	}
	var keep []*fticket
	for _, t := range s.queue {
		p, reason, ok := s.place(&t.job, nodes, t.rejected)
		if why, cut := strings.CutPrefix(reason, unplaceablePrefix); !ok && cut {
			t.err = &scheduler.UnplaceableError{Reason: why}
			close(t.done)
			continue
		}
		if !ok {
			if reason != t.reason {
				t.reason = reason
				select {
				case t.updates <- reason:
				default:
				}
			}
			keep = append(keep, t)
			continue
		}
		p.JobID = t.job.Spec.ID
		if p.Node == "" {
			p.Node = s.origin
		}
		p.Local = p.Node == s.origin
		if p.Alloc.Mem == 0 {
			p.Alloc = proto.Resources{CPUs: 1, Mem: 1 << 30}
		}
		s.alloc[p.JobID] = p
		t.p = p
		close(t.done)
	}
	s.queue = keep
}

func (s *fakeSched) Tick(time.Time) { s.Kick() }

func (s *fakeSched) node(name string) (proto.NodeState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[name]
	return n, ok
}

// preferRemote places on node `target` when it is online and not rejected,
// else locally (as a fallback when it was rejected).
func preferRemote(target string) placeFunc {
	return func(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
		if job.Spec.Req.Prefer == proto.PreferLocal {
			return scheduler.Placement{Reason: "local"}, "", true
		}
		n, ok := nodes[target]
		if ok && n.Status == proto.NodeOnline && !rejected[target] {
			return scheduler.Placement{Node: target, Runtime: proto.RuntimeNative, Reason: "remote test"}, "", true
		}
		if len(rejected) > 0 {
			return scheduler.Placement{Reason: "fallback", Fallback: true}, "", true
		}
		if !ok || n.Status != proto.NodeOnline {
			return scheduler.Placement{}, "waiting: " + target + " is not online", false
		}
		return scheduler.Placement{Reason: "local"}, "", true
	}
}

func alwaysLocal(job *proto.Job, nodes map[string]proto.NodeState, rejected map[string]bool) (scheduler.Placement, string, bool) {
	return scheduler.Placement{Reason: "local"}, "", true
}

// ---------------------------------------------------------------------------
// fake estimator, prober, scanner

type fakeEst struct {
	mu       sync.Mutex
	observed []proto.Job
	curve    []int64  // Estimate.MemCurve of every job (SPEC §6.3)
	evicted  []string // the jobs MemoryEvicted was told of
}

func (e *fakeEst) Fingerprint(s *proto.JobSpec) string { return strings.Join(s.Argv, " ") }
func (e *fakeEst) Estimate(s *proto.JobSpec, fp string, cpus int) proto.Estimate {
	e.mu.Lock()
	defer e.mu.Unlock()
	return proto.Estimate{CPUs: 1, Mem: 1 << 30, Duration: 1, Source: "family:other", MemCurve: e.curve}
}
func (e *fakeEst) Speed(fp, node string) float64 { return 1 }
func (e *fakeEst) Observe(j *proto.Job) {
	e.mu.Lock()
	e.observed = append(e.observed, cloneJob(*j))
	e.mu.Unlock()
}
func (e *fakeEst) Family(argv []string) string { return "other" }
func (e *fakeEst) MemoryEvicted(j *proto.Job) {
	e.mu.Lock()
	e.evicted = append(e.evicted, j.Spec.ID)
	e.mu.Unlock()
}
func (e *fakeEst) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.observed)
}

type fakeProber struct {
	mu   sync.Mutex
	info proto.NodeInfo
	m    proto.NodeMetrics
	// unsampled: no sample taken yet, as before the prober's first one
	// (Sample's Time is zero).
	unsampled bool
}

func newFakeProber(name string) *fakeProber {
	return &fakeProber{
		info: proto.NodeInfo{Name: name, Hostname: name, OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: 16, MemTotal: 64 << 30, DiskTotal: 1 << 40},
		m:    proto.NodeMetrics{MemAvailable: 48 << 30, DiskFree: 500 << 30},
	}
}

func (p *fakeProber) Info(ctx context.Context) (proto.NodeInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.info, nil
}
func (p *fakeProber) Refresh(ctx context.Context) error { return nil }
func (p *fakeProber) Sample() proto.NodeMetrics {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.m
	if p.unsampled {
		return proto.NodeMetrics{}
	}
	m.Time = time.Now()
	// A reading taken inside a runtime is as fresh as the sample.
	if m.Runtimes != nil {
		rts := make(map[proto.RuntimeKind]proto.RuntimeMetrics, len(m.Runtimes))
		for k, rm := range m.Runtimes {
			if rm.Inside != nil {
				in := *rm.Inside
				in.Time = m.Time
				rm.Inside = &in
			}
			rts[k] = rm
		}
		m.Runtimes = rts
	}
	return m
}
func (p *fakeProber) JobUsage(ref metrics.UsageRef) (proto.Resources, error) {
	return proto.Resources{CPUs: 0.5, Mem: 1 << 20}, nil
}
func (p *fakeProber) Run(ctx context.Context) error { <-ctx.Done(); return nil }

type fakeScanner struct {
	mu    sync.Mutex
	paths map[string]string
	scans int
	// urgent: of each scan, whether it was marked to wait for no slot.
	urgent []bool
	// changeOpens: the next Opens report the file changed since the scan;
	// goneOpens: the next Opens report the file gone since the scan.
	changeOpens int
	goneOpens   int
	// onChange runs when an Open reports a change (the test rewrites the
	// file, as the caller would have); badReadOpens: the next Opens hand
	// out bytes that do not hash to the blob (a file rewritten while it
	// is read); hide: by scan number (1 is the first), paths that scan
	// leaves out (a file in the middle of a replace, or gone).
	onChange     func()
	badReadOpens int
	hide         map[int][]string
	// failRoot: a scan of this workspace root fails (a broken tree).
	failRoot string
	// failErr is that scan's error (nil: a git that exits 128).
	failErr error
	// failFrom: only the failFrom-th scan and later ones fail (0: all).
	failFrom int
	// scanGate: a scan waits until it is closed (nil: no wait); scanned
	// is told (non-blocking) when a scan reached the gate.
	scanGate chan struct{}
	scanned  chan struct{}
}

func newFakeScanner() *fakeScanner { return &fakeScanner{paths: map[string]string{}} }

func (s *fakeScanner) Scan(ctx context.Context, ws proto.Workspace, include, exclude []string) (*proto.Manifest, error) {
	m := &proto.Manifest{RepoID: ws.RepoID, Root: ws.Root}
	s.mu.Lock()
	s.scans++
	s.urgent = append(s.urgent, workspace.IsUrgent(ctx))
	broken, failErr := s.failRoot != "" && s.failRoot == ws.Root && s.scans >= s.failFrom, s.failErr
	hidden := map[string]bool{}
	for _, p := range s.hide[s.scans] {
		hidden[p] = true
	}
	gate, scanned := s.scanGate, s.scanned
	s.mu.Unlock()
	if gate != nil {
		if scanned != nil {
			select {
			case scanned <- struct{}{}:
			default:
			}
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if broken {
		if failErr != nil {
			return nil, failErr
		}
		return nil, fmt.Errorf("list files in %s: git ls-files -z --cached --others --exclude-standard: exit status 128", ws.Root)
	}
	err := filepath.WalkDir(ws.Root, func(p string, de fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if de.IsDir() || !de.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		h := sha256.Sum256(b)
		hash := hex.EncodeToString(h[:])
		info, _ := de.Info()
		rel, _ := filepath.Rel(ws.Root, p)
		if hidden[filepath.ToSlash(rel)] {
			return nil
		}
		m.Entries = append(m.Entries, proto.ManifestEntry{Path: filepath.ToSlash(rel), Mode: uint32(info.Mode().Perm()),
			Size: int64(len(b)), MTime: info.ModTime().UnixNano(), Hash: hash})
		s.mu.Lock()
		s.paths[hash] = p
		s.mu.Unlock()
		return nil
	})
	return m, err
}

func (s *fakeScanner) Open(hash string) (workspace.ReadSeekCloser, int64, error) {
	s.mu.Lock()
	p, ok := s.paths[hash]
	changed := s.changeOpens > 0
	if changed {
		s.changeOpens--
	}
	gone := !changed && s.goneOpens > 0
	if gone {
		s.goneOpens--
	}
	bad := !changed && !gone && s.badReadOpens > 0
	if bad {
		s.badReadOpens--
	}
	onChange := s.onChange
	s.mu.Unlock()
	if changed && onChange != nil {
		onChange()
	}
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	if gone {
		return nil, 0, fmt.Errorf("blob %s: %w", hash, workspace.ErrBlobGone)
	}
	if changed {
		return nil, 0, fmt.Errorf("blob %s: %s: %w", hash, p, workspace.ErrBlobChanged)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, err
	}
	st, _ := f.Stat()
	if bad {
		f.Close()
		return nopSeekCloser{strings.NewReader(strings.Repeat("x", int(st.Size())))}, st.Size(), nil
	}
	return f, st.Size(), nil
}

type nopSeekCloser struct{ *strings.Reader }

func (nopSeekCloser) Close() error { return nil }

func (s *fakeScanner) Close() error { return nil }

// ---------------------------------------------------------------------------
// fake execenv: real `sh -c` processes in their own process group, an
// in-memory framed output log with offsets, a lease watchdog. One instance
// per node survives daemon restarts (like detached supervisors).

type fakeExec struct {
	node     string
	dir      string
	leaseTTL time.Duration
	// handoverTTL: how long a job marked handed over waits for a heartbeat
	// (0: execenv.HandoverTTL). handedOver: HandOverAll ran and no renewal
	// counts until the next Start or Attach, which is a new daemon.
	handoverTTL time.Duration
	handedOver  atomic.Bool
	handovers   atomic.Int64 // how many jobs HandOver and HandOverAll marked
	// startLease, startNoHandover: StartRequest.LeaseTTL and NoHandover of
	// the last Start.
	startLease      time.Duration
	startNoHandover bool

	mu          sync.Mutex
	trims       []bool   // the dry flag of each Trim (trim_test.go)
	trimLefts   []string // "dry:olderThan" of each TrimLeft (trimleft_test.go)
	blobs       map[string][]byte
	slots       map[string]bool
	procs       map[string]*fakeProc
	startErr    error
	attachErr   error
	acquireGate chan struct{} // AcquireSlot blocks until closed (nil = no wait)
	// cachePause: AcquireSlot refuses a request not marked as of the held
	// class with the node's pause for its caches (execenv.ErrCachePause);
	// oldCachePause does the same as an older node, which only says it in
	// words. acquireHeld lists, per call, whether the request was marked.
	cachePause, oldCachePause string
	acquireHeld               []bool
	putBlobGate               chan struct{}
	commitStalls              int // the next this many Commits wait for their context to end (a saturated disk)
	commitCalls               int
	// diffFails: the next Diffs fail with these errors, one each (a slot
	// kran took out of use: execenv.ErrSlotUnusable). diffSwap: Diff gives
	// the job another slot than it asked for and says so in the plan.
	// startSlot: the slot of the last Start.
	diffFails  []error
	diffSwap   *proto.SlotRef
	startSlot  proto.SlotRef
	putBlobErr error         // PutBlob fails with it (disk full)
	commitHold time.Duration // a stalled Commit ignores its context this long (the host path commitLocal does)
	startGate  chan struct{} // Start blocks until closed (nil = no wait); starting counts entries
	// startsInFlight: Start calls that have not returned yet.
	startsInFlight atomic.Int64
	// endBeforeStart: Start succeeds but the job ends with this exit
	// without running the command (setup failed, command not found …).
	endBeforeStart *proto.Exit
	// setup: the job reports a setup phase this long before the command
	// starts (a TERM meanwhile cancels it).
	setup    time.Duration
	starting int
	putBlobs int
	acquires int
	// acquireTries counts AcquireSlot calls, those that waited and gave
	// up included.
	acquireTries int
	releases     int
	runtimes     []proto.Runtime // nil: one native runtime
	// memByAge: what a finished command reports as its memory by age
	// (proto.Usage.MemByAge; nil: nothing, as an older target).
	memByAge []int64
	// startMemAvail: StartRequest.MemAvailable of the last Start.
	startMemAvail int64
	// startBorrower, startNodeLendsMem: StartRequest.Borrower and
	// NodeLendsMem of the last Start.
	startBorrower, startNodeLendsMem bool
	// startCPUCap, startReserveCPUs: StartRequest.CPUCap and ReserveCPUs
	// of the last start.
	startCPUCap      string
	startReserveCPUs float64
	// evictBorrowers: the next this many starts of a borrower print a line
	// and end as the supervisor reports a borrower the kernel ended
	// (Exit.Evicted, SPEC §6.3); started lists every started job's ID.
	evictBorrowers int
	// runtimeOOM: the next this many starts of any job print a line and end
	// as the machine's out-of-memory killer ends a job below its own cap
	// (Exit.RuntimeOOM).
	runtimeOOM int
	// ownCap: the next this many starts end at the job's own memory cap
	// (Exit.OwnCap).
	ownCap  int
	started []string
	// failKill: the next this many KILLs fail (a docker kill that errs)
	// and leave the job running; aliveAtStart: per started job, the jobs
	// still running here when it started.
	failKill     atomic.Int64 // not under mu: killAll signals with mu held
	aliveAtStart map[string][]string
	diffed       []*proto.Manifest // manifests Diff was called with
}

func newFakeExec(node, dir string, lease time.Duration) *fakeExec {
	return &fakeExec{node: node, dir: dir, leaseTTL: lease, blobs: map[string][]byte{}, slots: map[string]bool{}, procs: map[string]*fakeProc{}}
}

func (x *fakeExec) Runtimes(ctx context.Context) []proto.Runtime {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.runtimes != nil {
		return append([]proto.Runtime(nil), x.runtimes...)
	}
	return []proto.Runtime{{Kind: proto.RuntimeNative, OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: 16, Mem: 0, Available: true}}
}
func (x *fakeExec) Refresh(ctx context.Context) error { return nil }

func (x *fakeExec) AcquireSlot(ctx context.Context, repoID, hint string, rt proto.RuntimeKind) (proto.SlotRef, error) {
	x.mu.Lock()
	x.acquireTries++
	gate := x.acquireGate
	held := execenv.HeldClass(ctx)
	x.acquireHeld = append(x.acquireHeld, held)
	pause, oldPause := x.cachePause, x.oldCachePause
	x.mu.Unlock()
	if pause != "" && !held {
		return proto.SlotRef{}, fmt.Errorf("%w: %s", execenv.ErrCachePause, pause)
	}
	if oldPause != "" && !held {
		return proto.SlotRef{}, errors.New("runtime not available: " + oldPause)
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return proto.SlotRef{}, ctx.Err()
		}
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for i := 0; i < 4; i++ {
		key := fmt.Sprintf("%s/%d", repoID, i)
		if !x.slots[key] {
			x.slots[key] = true
			x.acquires++
			p := filepath.Join(x.dir, "slots", repoID, fmt.Sprint(i))
			os.MkdirAll(p, 0o755)
			return proto.SlotRef{Node: x.node, RepoID: repoID, Index: i, Path: p, Gen: uint64(x.acquires)}, nil
		}
	}
	return proto.SlotRef{}, errors.New("all slots busy")
}

func (x *fakeExec) counts() (starting, acquires, releases int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.starting, x.acquires, x.releases
}

func (x *fakeExec) proc(id string) *fakeProc {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.procs[id]
}

func (x *fakeExec) heldSlots() int {
	x.mu.Lock()
	defer x.mu.Unlock()
	return len(x.slots)
}

func (x *fakeExec) Diff(ctx context.Context, slot proto.SlotRef, m *proto.Manifest) (proto.SyncPlan, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.diffed = append(x.diffed, m)
	if len(x.diffFails) > 0 {
		err := x.diffFails[0]
		x.diffFails = x.diffFails[1:]
		return proto.SyncPlan{Slot: slot}, err
	}
	plan := proto.SyncPlan{Slot: slot}
	if x.diffSwap != nil {
		plan.Slot = *x.diffSwap
	}
	seen := map[string]bool{}
	for _, e := range m.Entries {
		if e.Hash == "" || seen[e.Hash] {
			continue
		}
		seen[e.Hash] = true
		if _, ok := x.blobs[e.Hash]; !ok {
			plan.Missing = append(plan.Missing, e.Hash)
			plan.Bytes += e.Size
		}
		plan.Changed++
	}
	return plan, nil
}

func (x *fakeExec) PutBlob(ctx context.Context, hash string, size int64, r io.Reader) error {
	x.mu.Lock()
	gate, perr := x.putBlobGate, x.putBlobErr
	x.mu.Unlock()
	if perr != nil {
		return perr
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if int64(len(b)) != size {
		return fmt.Errorf("size %d, want %d", len(b), size)
	}
	h := sha256.Sum256(b)
	if hex.EncodeToString(h[:]) != hash {
		return errors.New("hash mismatch")
	}
	x.mu.Lock()
	x.blobs[hash] = b
	x.putBlobs++
	x.mu.Unlock()
	return nil
}

func (x *fakeExec) Commit(ctx context.Context, slot proto.SlotRef, m *proto.Manifest) error {
	x.mu.Lock()
	x.commitCalls++
	stall := x.commitStalls > 0
	if stall {
		x.commitStalls--
	}
	x.mu.Unlock()
	if stall {
		x.mu.Lock()
		hold := x.commitHold
		x.mu.Unlock()
		if hold > 0 {
			time.Sleep(hold)
			return errors.New("late")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, e := range m.Entries {
		b, ok := x.blobs[e.Hash]
		if !ok {
			return fmt.Errorf("missing blob for %s", e.Path)
		}
		p := filepath.Join(slot.Path, filepath.FromSlash(e.Path))
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, b, fs.FileMode(e.Mode)); err != nil {
			return err
		}
		os.Chtimes(p, time.Unix(0, e.MTime), time.Unix(0, e.MTime))
	}
	return nil
}

func (x *fakeExec) ReleaseSlot(slot proto.SlotRef) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.slots, fmt.Sprintf("%s/%d", slot.RepoID, slot.Index))
	x.releases++
}

func (x *fakeExec) Start(ctx context.Context, req execenv.StartRequest) (execenv.Process, error) {
	x.startsInFlight.Add(1)
	defer x.startsInFlight.Add(-1)
	x.mu.Lock()
	x.starting++
	x.startMemAvail = req.MemAvailable
	x.startBorrower = req.Borrower
	x.startNodeLendsMem = req.NodeLendsMem
	x.startCPUCap, x.startReserveCPUs = req.CPUCap, req.ReserveCPUs
	x.started = append(x.started, req.Spec.ID)
	x.startSlot = req.Slot
	if x.aliveAtStart == nil {
		x.aliveAtStart = map[string][]string{}
	}
	for id, p := range x.procs {
		if !p.isDone() {
			x.aliveAtStart[req.Spec.ID] = append(x.aliveAtStart[req.Spec.ID], id)
		}
	}
	gate := x.startGate
	evict := req.Borrower && x.evictBorrowers > 0
	if evict {
		x.evictBorrowers--
	}
	oom := !evict && x.runtimeOOM > 0
	if oom {
		x.runtimeOOM--
	}
	capped := !evict && !oom && x.ownCap > 0
	if capped {
		x.ownCap--
	}
	x.mu.Unlock()
	if capped {
		p := &fakeProc{id: req.Spec.ID, notify: make(chan struct{}), doneCh: make(chan struct{}), done: true,
			exit: proto.Exit{JobID: req.Spec.ID, Node: x.node, Code: 137, Signal: "KILL", State: proto.JobFailed, OwnCap: true,
				Reason: "job hit its 4 GiB memory cap on " + x.node + " (from --mem) — rerun with --mem 8G"}}
		close(p.doneCh)
		x.mu.Lock()
		x.procs[req.Spec.ID] = p
		x.mu.Unlock()
		return p, nil
	}
	if evict || oom {
		p := &fakeProc{id: req.Spec.ID, notify: make(chan struct{}), doneCh: make(chan struct{}), done: true,
			frames: []frameRec{{proto.FrameStdout, []byte("partial " + req.Spec.ID + "\n")}},
			exit: proto.Exit{JobID: req.Spec.ID, Node: x.node, Code: 137, Signal: "KILL", State: proto.JobFailed, Evicted: true,
				Reason: "job ended because " + x.node + " ran short of memory it had borrowed (jobs there grew back into what they had lent); rerun it, or run the jobs that must not be squeezed with --firm"}}
		if oom {
			p.exit.RuntimeOOM = true
			p.exit.Reason = "the kernel's out-of-memory killer ended the job on " + x.node + ": " + x.node + " ran out of memory as a whole and took this job, not the job's own cap"
		}
		close(p.doneCh)
		x.mu.Lock()
		x.procs[req.Spec.ID] = p
		x.mu.Unlock()
		return p, nil
	}
	if gate != nil {
		// Like a container image build on first use: Start outlives the
		// origin's interest; it does not watch ctx for the origin.
		<-gate
	}
	x.mu.Lock()
	err, ended, setup := x.startErr, x.endBeforeStart, x.setup
	x.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if ended != nil {
		p := &fakeProc{id: req.Spec.ID, notify: make(chan struct{}), doneCh: make(chan struct{}), done: true, exit: *ended}
		p.exit.JobID = req.Spec.ID
		close(p.doneCh)
		x.mu.Lock()
		x.procs[req.Spec.ID] = p
		x.mu.Unlock()
		return p, nil
	}
	dir := filepath.Join(req.Slot.Path, filepath.FromSlash(req.Spec.Workspace.Rel))
	x.mu.Lock()
	byAge := append([]int64(nil), x.memByAge...)
	x.mu.Unlock()
	p, err := startFakeProc(req.Spec, dir, x.leaseTTL, req.OnPhase, setup, byAge)
	if err != nil {
		return nil, err
	}
	p.exec = x
	p.mu.Lock()
	p.handoverTTL = x.handoverTTL
	p.noHandover = req.NoHandover
	if req.LeaseTTL > 0 {
		p.leaseTTL = req.LeaseTTL
	}
	p.mu.Unlock()
	x.mu.Lock()
	x.startLease, x.startNoHandover = req.LeaseTTL, req.NoHandover
	x.mu.Unlock()
	x.handedOver.Store(false)
	x.mu.Lock()
	x.procs[req.Spec.ID] = p
	x.mu.Unlock()
	return p, nil
}

// HandOver and HandOverAll mark jobs as the supervisors' hand-over mark
// does: the lease then lasts handoverTTL from now, until a renewal.
func (x *fakeExec) HandOver(ids []string) int {
	n := 0
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, id := range ids {
		if p := x.procs[id]; p != nil && !p.isDone() {
			p.handover()
			n++
		}
	}
	x.handovers.Add(int64(n))
	return n
}

func (x *fakeExec) HandOverAll() int {
	x.handedOver.Store(true)
	x.mu.Lock()
	var ids []string
	for id, p := range x.procs {
		if !p.isDone() {
			ids = append(ids, id)
		}
	}
	x.mu.Unlock()
	return x.HandOver(ids)
}

func (x *fakeExec) Attach(ctx context.Context, id string) (execenv.Process, error) {
	x.handedOver.Store(false)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.attachErr != nil {
		return nil, x.attachErr
	}
	p, ok := x.procs[id]
	if !ok {
		return nil, fmt.Errorf("%w %s", execenv.ErrUnknownJob, id)
	}
	return p, nil
}

func (x *fakeExec) MeasuringCreated() []string { return nil }

func (x *fakeExec) Active() []string {
	x.mu.Lock()
	defer x.mu.Unlock()
	var out []string
	for id, p := range x.procs {
		if !p.isDone() {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (x *fakeExec) Reap(ctx context.Context) error { return nil }
func (x *fakeExec) Run(ctx context.Context) error  { <-ctx.Done(); return nil }

func (x *fakeExec) killAll() {
	x.mu.Lock()
	defer x.mu.Unlock()
	for _, p := range x.procs {
		p.Signal("KILL")
	}
}

type frameRec struct {
	t    proto.FrameType
	data []byte
}

type fakeProc struct {
	exec     *fakeExec // the executor that started it (failKill)
	memByAge []int64   // its exit's Usage.MemByAge (fakeExec.memByAge at its start)
	sigs     []string  // every signal sent, in order
	id       string
	leaseTTL time.Duration
	cmd      *exec.Cmd
	stdin    io.WriteCloser

	mu        sync.Mutex
	frames    []frameRec
	notify    chan struct{}
	done      bool
	exit      proto.Exit
	lastRenew time.Time
	// handoverAt: a hand-over mark newer than lastRenew extends the lease
	// to handoverTTL from then.
	handoverAt  time.Time
	handoverTTL time.Duration
	noHandover  bool
	lost        bool
	doneCh      chan struct{}

	setupCancel chan struct{}
	cancelOnce  sync.Once
}

type procWriter struct {
	p *fakeProc
	t proto.FrameType
}

func (w procWriter) Write(b []byte) (int, error) {
	w.p.mu.Lock()
	w.p.frames = append(w.p.frames, frameRec{w.t, append([]byte(nil), b...)})
	close(w.p.notify)
	w.p.notify = make(chan struct{})
	w.p.mu.Unlock()
	return len(b), nil
}

func startFakeProc(spec proto.JobSpec, dir string, lease time.Duration, onPhase func(proto.Phase), setup time.Duration, byAge []int64) (*fakeProc, error) {
	p := &fakeProc{id: spec.ID, leaseTTL: lease, notify: make(chan struct{}), doneCh: make(chan struct{}), lastRenew: time.Now(),
		setupCancel: make(chan struct{}), memByAge: byAge}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	cmd.Dir = dir
	cmd.Stdout = procWriter{p, proto.FrameStdout}
	cmd.Stderr = procWriter{p, proto.FrameStderr}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = append(os.Environ(), "KRAN_JOB_ID="+spec.ID)
	if spec.Stdin {
		w, err := cmd.StdinPipe()
		if err != nil {
			return nil, err
		}
		p.stdin = w
	}
	if onPhase == nil {
		onPhase = func(proto.Phase) {}
	}
	if setup > 0 {
		onPhase(proto.Phase{State: proto.JobSetup, Message: "running setup: fake"})
		go func() {
			endBeforeStart := func(x proto.Exit) {
				p.mu.Lock()
				x.JobID, x.BeforeStart = p.id, true
				p.exit = x
				p.done = true
				close(p.notify)
				p.notify = make(chan struct{})
				close(p.doneCh)
				p.mu.Unlock()
			}
			canceled := proto.Exit{Code: 143, Signal: "TERM", State: proto.JobCanceled, Reason: "canceled during setup"}
			lost := proto.Exit{Code: proto.ExitInfra, State: proto.JobLost, Reason: "lease expired during setup"}
			setupEnd := time.Now().Add(setup)
			// Like the supervisor: the lease runs during the setup, and the
			// command starts only after a renewal newer than the setup.
			for {
				p.mu.Lock()
				renewed, expired := p.lastRenew.After(setupEnd), time.Since(p.lastRenew) > p.leaseTTL
				p.mu.Unlock()
				if renewed {
					break
				}
				if expired {
					endBeforeStart(lost)
					return
				}
				select {
				case <-time.After(10 * time.Millisecond):
				case <-p.setupCancel:
					endBeforeStart(canceled)
					return
				}
			}
			onPhase(proto.Phase{State: proto.JobRunning})
			p.mu.Lock()
			err := cmd.Start()
			if err == nil {
				p.cmd = cmd
			}
			p.mu.Unlock()
			if err != nil {
				return
			}
			go p.wait()
			go p.watchLease()
		}()
		return p, nil
	}
	onPhase(proto.Phase{State: proto.JobRunning})
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p.cmd = cmd
	go p.wait()
	go p.watchLease()
	return p, nil
}

func (p *fakeProc) wait() {
	err := p.cmd.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	x := proto.Exit{JobID: p.id, State: proto.JobSucceeded}
	x.Usage.MemByAge = p.memByAge
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			x.Code = 128 + int(ws.Signal())
			x.Signal = strings.TrimPrefix(strings.ToUpper(ws.Signal().String()), "SIG")
			x.Signal = sigName(ws.Signal())
		} else {
			x.Code = ee.ExitCode()
		}
		x.State = proto.JobFailed
	}
	if p.lost {
		x.State = proto.JobLost
		x.Code = proto.ExitInfra
		x.Reason = "lease expired"
	}
	p.exit = x
	p.done = true
	close(p.notify)
	p.notify = make(chan struct{})
	close(p.doneCh)
}

func sigName(s syscall.Signal) string {
	switch s {
	case syscall.SIGINT:
		return "INT"
	case syscall.SIGTERM:
		return "TERM"
	case syscall.SIGKILL:
		return "KILL"
	}
	return s.String()
}

func (p *fakeProc) watchLease() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-p.doneCh:
			return
		case <-t.C:
		}
		p.mu.Lock()
		expired := p.leaseExpiredLocked()
		if expired {
			p.lost = true
		}
		p.mu.Unlock()
		if expired {
			syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
			return
		}
	}
}

func (p *fakeProc) leaseExpiredLocked() bool {
	if !p.handoverAt.IsZero() && !p.handoverAt.Before(p.lastRenew) {
		ttl := p.handoverTTL
		if ttl <= 0 {
			ttl = execenv.HandoverTTL
		}
		return time.Since(p.handoverAt) > ttl
	}
	return time.Since(p.lastRenew) > p.leaseTTL
}

func (p *fakeProc) handover() {
	p.mu.Lock()
	if p.noHandover {
		p.mu.Unlock()
		return
	}
	p.handoverAt = time.Now()
	p.mu.Unlock()
}

func (p *fakeProc) isDone() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

func (p *fakeProc) JobID() string { return p.id }

func (p *fakeProc) Output(offset int64) io.ReadCloser {
	return &fakeOutReader{p: p, offset: offset, closed: make(chan struct{})}
}

type fakeOutReader struct {
	p      *fakeProc
	idx    int
	pos    int64
	offset int64
	buf    bytes.Buffer
	closed chan struct{}
	once   sync.Once
}

func (r *fakeOutReader) Read(b []byte) (int, error) {
	for r.buf.Len() == 0 {
		r.p.mu.Lock()
		if r.idx < len(r.p.frames) {
			f := r.p.frames[r.idx]
			r.idx++
			r.p.mu.Unlock()
			start := r.pos
			r.pos += int64(len(f.data))
			if r.pos <= r.offset {
				continue
			}
			data := f.data
			if start < r.offset {
				data = data[r.offset-start:]
			}
			proto.WriteFrame(&r.buf, f.t, data)
			continue
		}
		if r.p.done {
			r.p.mu.Unlock()
			return 0, io.EOF
		}
		ch := r.p.notify
		r.p.mu.Unlock()
		select {
		case <-ch:
		case <-r.closed:
			return 0, io.ErrClosedPipe
		}
	}
	return r.buf.Read(b)
}

func (r *fakeOutReader) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func (p *fakeProc) Stdin() io.WriteCloser  { return p.stdin }
func (p *fakeProc) Resize(proto.TTY) error { return nil }
func (p *fakeProc) Signal(name string) error {
	sig := map[string]syscall.Signal{"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL, "HUP": syscall.SIGHUP, "QUIT": syscall.SIGQUIT}[name]
	if sig == 0 {
		return fmt.Errorf("unknown signal %s", name)
	}
	p.mu.Lock()
	cmd := p.cmd
	p.sigs = append(p.sigs, name)
	p.mu.Unlock()
	if x := p.exec; x != nil && sig == syscall.SIGKILL && x.failKill.Add(-1) >= 0 {
		return fmt.Errorf("docker kill: the VM did not answer")
	}
	if cmd == nil {
		if p.setupCancel != nil && (sig == syscall.SIGTERM || sig == syscall.SIGKILL || sig == syscall.SIGINT) {
			p.cancelOnce.Do(func() { close(p.setupCancel) })
		}
		return nil
	}
	return syscall.Kill(-cmd.Process.Pid, sig)
}
func (p *fakeProc) Renew() error {
	if p.exec != nil && p.exec.handedOver.Load() {
		return nil
	}
	p.mu.Lock()
	p.lastRenew = time.Now()
	p.mu.Unlock()
	return nil
}
func (p *fakeProc) Live() proto.Resources { return proto.Resources{CPUs: 0.25, Mem: 64 << 20} }
func (p *fakeProc) Wait(ctx context.Context) (proto.Exit, error) {
	select {
	case <-p.doneCh:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.exit, nil
	case <-ctx.Done():
		return proto.Exit{}, ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// static peer source

type staticPeers struct {
	mu    sync.Mutex
	peers []PeerConfig
	ver   int
}

func (s *staticPeers) Stamp() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprint(s.ver)
}

func (s *staticPeers) Load() ([]PeerConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]PeerConfig(nil), s.peers...), nil
}

func (s *staticPeers) set(p []PeerConfig) {
	s.mu.Lock()
	s.peers = p
	s.ver++
	s.mu.Unlock()
}

// signalsTo lists the signals sent to a job's process here, in order.
func (e *fakeExec) signalsTo(id string) []string {
	e.mu.Lock()
	p := e.procs[id]
	e.mu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.sigs...)
}

func (e *fakeExec) startedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.started)
}

func (e *fakeExec) aliveWhenStarted(id string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.aliveAtStart[id]...)
}
