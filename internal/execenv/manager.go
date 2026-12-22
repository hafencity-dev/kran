package execenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/selfexe"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// tunables are the manager's timing and policy knobs; tests shrink them.
type tunables struct {
	leaseTTL       time.Duration
	handoverTTL    time.Duration
	killGrace      time.Duration
	sampleEvery    time.Duration
	watchEvery     time.Duration // job watcher poll
	livenessEvery  time.Duration // supervisor liveness check
	readyTimeout   time.Duration
	reapEvery      time.Duration
	trimEvery      time.Duration
	cacheTrimEvery time.Duration // container cache trim (ctrtrim.go)
	jobMaxAge      time.Duration // finished job dirs are deleted after this
	slotMaxIdle    time.Duration // free slots unused this long are deleted
	slotHoldIdle   time.Duration // acquired but unused slots are released after this
	// beforeRemoveSlot runs before the reaper deletes a slot's files
	// (tests: interleave an acquisition with the deletion).
	beforeRemoveSlot func(*slot)
	// removeSlotErr, when it returns an error, makes the deletion of that
	// slot fail before anything is touched (tests: a slot that cannot be
	// deleted).
	removeSlotErr func(*slot) error
	// repairOwner replaces giving a slot's entries of other users back as
	// root (tests; slotowner.go).
	repairOwner func(ctx context.Context, s *slot) (ownerRepair, error)
	// wipeFault, when it returns an error, makes the deletion of a torn
	// slot's files fail with it (tests).
	wipeFault func(s *slot) error
	// afterReplaceSlot runs in Diff once a slot has been given in place of an
	// unusable one (tests).
	afterReplaceSlot func(next *slot)
	// nativeSockDir puts a native job's own Docker socket there instead of
	// its job dir (tests: a place it cannot be served).
	nativeSockDir string
	// dockerDisk replaces the measurement of the Docker disk before an
	// image build (tests).
	dockerDisk func() (free, total int64, err error)
	// vmDiscard replaces the container that gives the VM's disk back
	// (tests).
	vmDiscard        func(ctx context.Context) error
	scope            *bool  // nil: probe systemd-run; tests force a mode
	probe            bool   // probe the login shell and toolchains
	probeDocker      bool   // look for a Docker daemon
	forceVolume      bool   // tests: keep container slots in the volume on Linux too
	runnerDockerfile string // tests: a lighter image
	memMax           int64  // tests: force this memory cap
	// bootID replaces the kernel's boot ID for the slots at a location
	// (tests: a reboot).
	bootID func(slotLoc) string
	// nofsyncTrace: the supervisor of a job with fsync off records each
	// decision in this file in the container (tests).
	nofsyncTrace string
	// prepare builds the runner image when the daemon starts on a node
	// that ran container jobs before (image.go); tests build on demand.
	prepare bool
	// accessAtRefresh runs the access check (access.go) in Refresh once
	// the runner image is built; the job path runs it anyway.
	accessAtRefresh bool
	// hostFree replaces the statfs of the host volume under the VM's disk
	// in the trim for it (tests).
	hostFree func(file string) (int64, error)
	// poolParentWrite replaces the helper that writes the pool parent's
	// CPUs (tests; poolparent.go).
	poolParentWrite func(ctx context.Context, parent, cpus, mode string) (string, error)
	// cpuUpdate replaces `docker update --cpus` of a job's container (tests).
	cpuUpdate func(ctx context.Context, jobID string, cpus float64) error
	// shareEvery: how often failed CPU-share updates are tried again;
	// shareTick how often lending reads the jobs' use (cpulend.go);
	// lendWindow how long a job's use must stay low before it lends.
	shareEvery time.Duration
	shareTick  time.Duration
	lendWindow time.Duration
}

func defaultTunables() tunables {
	return tunables{
		leaseTTL:       LeaseTTL,
		handoverTTL:    HandoverTTL,
		killGrace:      5 * time.Second,
		sampleEvery:    time.Second,
		watchEvery:     50 * time.Millisecond,
		livenessEvery:  time.Second,
		readyTimeout:   20 * time.Second,
		reapEvery:      30 * time.Second,
		shareEvery:     5 * time.Second,
		trimEvery:      10 * time.Minute,
		cacheTrimEvery: cacheTrimEvery,
		prepare:        true,
		jobMaxAge:      7 * 24 * time.Hour,
		slotMaxIdle:    3 * 24 * time.Hour,
		slotHoldIdle:   30 * time.Minute,
		probe:          true,
		probeDocker:    true,

		accessAtRefresh: true,
	}
}

type manager struct {
	opts Options
	tun  tunables
	l    layout
	ns   string
	logf func(string, ...any)
	// cpuNote: the last note on container jobs' CPUs (cpupool.go), logged
	// once per change.
	cpuNoteMu sync.Mutex
	cpuNote   string
	cpuRead   string          // the last CPU reading logged (access.go)
	share     cpuShare        // the CPU share's ceilings (cpushare.go)
	pp        poolParentState // the pool's parent cgroup (poolparent.go)
	now       func() time.Time
	blobs     *blobStore
	pool      *slotPool
	// stuck: slots whose deletion failed, skipped by the reclaim until
	// their back-off ends (slotreclaim.go).
	stuckMu sync.Mutex
	// trashSwept: .trash of the slots volume was swept since this start.
	trashSwept atomic.Bool
	// parked: slots whose removal was cut in the rename step (stuckMu).
	parked []*slot
	stuck  map[*slot]stuckSlot

	jobsMu sync.Mutex
	jobs   map[string]*jobState
	// handedOver: HandOverAll ran (the daemon is stopping); no renewals.
	handedOver atomic.Bool
	// leaseMu: a renewal holds it shared from checking handedOver to
	// touching the lease; HandOverAll takes it to set the flag, so no
	// renewal that began before the flag touches the lease after it.
	leaseMu sync.RWMutex

	env        *hostEnv // guarded by rtMu after construction (Refresh replaces it)
	refreshed  bool
	systemdRun string // path when transient user scopes work, else ""

	rtMu     sync.Mutex
	lrKey    string // last logged state of the Linux runtime binary (reportLinuxRuntime); guarded by rtMu
	runtimes []proto.Runtime
	dk       *dockerEnv // nil when Docker is not usable
	dkReason string     // why not
	// rootless: the last Docker daemon seen on this Linux node runs
	// rootless, so container slots live in the volume (useVolume). It
	// keeps its value while Docker is away, so slots do not move back and
	// forth with an outage.
	rootless atomic.Bool

	img runnerImage
	ct  cacheTrim
	ht  hostTrimState // the host under the VM's disk (hostbound.go)
	dt  diskTrimState // what jobs left in Docker, when its disk nears the floor (dockerdisk.go)
	lc  leftState     // containers jobs created whose creators ended (leftctr.go)

	binMu  sync.Mutex // guards binKey, binSum
	binKey struct {
		path  string
		size  int64
		mtime time.Time
	}
	binSum string
}

func newManager(opts Options) (Manager, error) { return newManagerWith(opts, defaultTunables()) }

func newManagerWith(opts Options, tun tunables) (*manager, error) {
	if opts.StateDir == "" {
		return nil, errors.New("execenv: StateDir is required")
	}
	if opts.Self == "" {
		self, err := selfexe.Path()
		if err != nil {
			return nil, fmt.Errorf("execenv: locate kran binary: %w", err)
		}
		opts.Self = self
	}
	if opts.NodeName == "" {
		h, _ := os.Hostname()
		opts.NodeName = strings.ToLower(strings.Split(h, ".")[0])
	}
	if opts.Namespace == "" {
		opts.Namespace = "kran"
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	l := layout{state: opts.StateDir}
	for _, d := range []string{l.state, l.jobsDir(), l.slotsDir(), l.blobsDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("execenv: %w", err)
		}
	}
	m := &manager{
		opts: opts, tun: tun, l: l, ns: opts.Namespace, logf: opts.Logf, now: time.Now,
		jobs: map[string]*jobState{},
	}
	m.share.kick = make(chan struct{}, 1)
	m.ct.born = m.now()
	var err error
	if m.blobs, err = newBlobStore(l, opts.Logf); err != nil {
		return nil, err
	}
	perRepo := opts.SlotsPerRepo
	if perRepo <= 0 {
		perRepo = SlotsPerRepo(runtime.NumCPU())
	}
	m.pool = newSlotPool(l, opts.NodeName, m.now, perRepo)
	m.pool.room = m.slotRoom

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if tun.probe {
		m.env = captureHostEnv(ctx)
	} else {
		home, _ := os.UserHomeDir()
		m.env = &hostEnv{path: os.Getenv("PATH"), home: home, user: os.Getenv("USER"), shell: "/bin/sh", vars: map[string]string{}, tools: map[string]string{}}
	}
	m.systemdRun = m.probeScope(ctx)
	m.reindex()
	m.Refresh(ctx)
	return m, nil
}

// slice is the systemd slice of job scopes ("kran.slice"). Dashes would
// nest slices, so other namespaces use underscores.
func (m *manager) slice() string { return strings.ReplaceAll(m.ns, "-", "_") + ".slice" }

func (m *manager) scopeName(id string) string { return m.ns + "-job-" + id + ".scope" }

// probeScope checks that transient systemd user scopes with delegation
// work here (Linux with a user manager); "" means use process groups.
func (m *manager) probeScope(ctx context.Context) string {
	if m.tun.scope != nil && !*m.tun.scope {
		return ""
	}
	if runtime.GOOS != "linux" {
		return ""
	}
	bin, err := exec.LookPath("systemd-run")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	unit := m.ns + "-probe-" + randHex(4)
	cmd := exec.CommandContext(ctx, bin, "--user", "--scope", "--quiet", "--collect", "--unit="+unit, "--slice="+m.slice(), "-p", "Delegate=yes", "--", "/bin/true")
	if out, err := cmd.CombinedOutput(); err != nil {
		m.logf("systemd user scopes unavailable, jobs use process groups: %v %s", err, strings.TrimSpace(string(out)))
		return ""
	}
	return bin
}

// reindex picks up jobs whose supervisors survived a daemon restart.
func (m *manager) reindex() {
	ents, err := os.ReadDir(m.l.jobsDir())
	if err != nil {
		return
	}
	restoredShare := false
	for _, e := range ents {
		if !e.IsDir() || validJobID(e.Name()) != nil {
			continue
		}
		dir := m.l.job(e.Name())
		if _, err := os.Stat(filepath.Join(dir, fileStatus)); err == nil {
			continue
		}
		var spec superSpec
		if readJSON(filepath.Join(dir, fileSpec), &spec) != nil {
			continue
		}
		if !supervisorAlive(dir) {
			exit := proto.Exit{JobID: spec.JobID, Node: m.opts.NodeName, State: proto.JobLost, Code: proto.ExitInfra,
				Reason: fmt.Sprintf("the job's supervisor on %s was gone after a restart", m.opts.NodeName)}
			writeJSONAtomic(filepath.Join(dir, fileStatus), exit)
			continue
		}
		// The slot stays busy across the restart; the daemon releases it
		// with its persisted SlotRef once the job ended (and the reaper
		// frees it if nobody does within slotHoldIdle).
		m.track(spec.JobID, dir, spec, nil, m.pool.markBusy(spec.Slot, spec.JobID))
		m.logf("re-attached running job %s", spec.JobID)
		restoredShare = restoredShare || spec.CPUShare
	}
	if restoredShare || effectiveCPUCap(m.opts.CPUCap) == "share" {
		// Ceilings are set again from this start's cap mode, never left
		// at what the previous daemon gave them (cpushare.go); the pass
		// runs once Run's loop is up.
		m.shareKick()
	}
}

// track registers a job and starts its watcher.
// The slot is set before the watcher starts: a job that ends at once must
// still find it to free it.
func (m *manager) track(id, dir string, spec superSpec, onPhase func(proto.Phase), sl *slot) *jobState {
	js := &jobState{m: m, id: id, dir: dir, spec: spec, done: make(chan struct{}), onPhase: onPhase, slot: sl, started: m.now()}
	if fi, err := os.Stat(filepath.Join(dir, fileSpec)); err == nil && fi.ModTime().Before(js.started) {
		js.started = fi.ModTime()
	}
	m.jobsMu.Lock()
	m.jobs[id] = js
	m.jobsMu.Unlock()
	go js.watch()
	return js
}

func (m *manager) Runtimes(ctx context.Context) []proto.Runtime {
	m.rtMu.Lock()
	rts := append([]proto.Runtime(nil), m.runtimes...)
	m.rtMu.Unlock()
	paused, hold := m.cachePause()
	host := hostPipePages()
	m.ct.mu.Lock()
	vmPipes := m.ct.vmPipePages
	m.ct.mu.Unlock()
	for i := range rts {
		rts[i].SlotLoc = string(m.slotLocFor(rts[i].Kind))
		if rts[i].OS == "linux" {
			rts[i].PipeUserPagesSoft = host // the host's kernel (Linux)
			if m.vmLayout() && rts[i].Kind == proto.RuntimeContainer {
				rts[i].PipeUserPagesSoft = vmPipes // the Docker VM's kernel
			}
		}
		if rts[i].Kind == proto.RuntimeContainer {
			rts[i].Caches = m.cacheStatus()
			rts[i].HostTrim = m.hostTrimStatus()
			rts[i].BuildCacheTrim = m.buildCacheTrimStatus()
			rts[i].DiskHolders = m.diskHoldersStatus()
			rts[i].LeftContainers = m.leftStatus()
			rts[i].RecentContainers = m.recentStatus()
			if paused != "" && rts[i].Available {
				rts[i].Available, rts[i].Reason, rts[i].Hold = false, paused, hold
			}
		}
	}
	return rts
}

func (m *manager) Refresh(ctx context.Context) error {
	m.rtMu.Lock()
	again := m.refreshed
	m.refreshed = true
	m.rtMu.Unlock()
	if m.tun.probe && again {
		// Toolchains change when the node owner installs or upgrades them.
		env := captureHostEnv(ctx)
		m.rtMu.Lock()
		m.env = env
		m.rtMu.Unlock()
	}
	env := m.hostEnv()
	native := proto.Runtime{
		Kind: proto.RuntimeNative, OS: runtime.GOOS, Arch: runtime.GOARCH,
		CPUs: runtime.NumCPU(), Mem: memTotal(), Available: true,
		Toolchains: copyMap(env.tools),
	}
	dk, reason := m.probeDocker(ctx)
	if dk != nil {
		old, _ := m.docker()
		dk.inherit(old)
		m.rootless.Store(runtime.GOOS == "linux" && dk.info.rootless())
	}
	native.Docker = dk != nil
	rts := []proto.Runtime{native}
	if crt, ok := m.containerRuntime(ctx, dk, reason); ok {
		if crt.Available {
			crt.FirstUse = !m.imageBuilt(ctx, dk)
			if why := m.prepare(ctx, dk); why != "" {
				crt.Available, crt.Reason = false, why
			}
		}
		if crt.Available && !crt.FirstUse && m.tun.accessAtRefresh {
			if why := m.refreshAccess(ctx, dk); why != "" {
				crt.Available, crt.Reason = false, why
			}
		}
		if crt.Available && !crt.FirstUse {
			m.refreshPoolParent(ctx, dk) // after a Docker or VM restart too
		}
		rts = append(rts, crt)
	}
	m.rtMu.Lock()
	m.runtimes, m.dk, m.dkReason = rts, dk, reason
	m.rtMu.Unlock()
	return nil
}

func (m *manager) hostEnv() *hostEnv {
	m.rtMu.Lock()
	defer m.rtMu.Unlock()
	return m.env
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (m *manager) docker() (*dockerEnv, string) {
	m.rtMu.Lock()
	defer m.rtMu.Unlock()
	return m.dk, m.dkReason
}

// slotLocFor maps a runtime to where its slots live: container slots live
// in kran's slots volume where Docker runs in a VM (macOS) or rootless
// (Linux; useVolume); everywhere else on the host.
// startLimits is what a started job's limits (its container's --cpus, its
// memory cap) derive from: its booking, or what its caller asked for where
// that is more (SPEC §6.6: a job booked below its flag keeps the limits the
// flag gives).
func startLimits(req StartRequest) proto.Resources { return req.Spec.Req.LimitsFor(req.Alloc) }

func (m *manager) slotLocFor(rt proto.RuntimeKind) slotLoc {
	if rt == proto.RuntimeContainer && m.useVolume() {
		return locVolume
	}
	return locHost
}

// slotRoom is the free space of the disk a location's slots live on and
// the reserve kran keeps there (SPEC §6.7); ok is false when not known:
// the Docker disk is measured by the cache trim and the slot check, and a
// reading older than two checks does not count.
func (m *manager) slotRoom(loc slotLoc) (free, reserve int64, at time.Time, ok bool) {
	var total int64
	if loc == locVolume {
		m.ct.mu.Lock()
		free, total, at = m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt
		fresh := m.now().Sub(m.ct.diskAt) <= 2*volumeDiskEvery
		m.ct.mu.Unlock()
		if total <= 0 || !fresh {
			return 0, 0, time.Time{}, false
		}
	} else {
		var err error
		if free, total, err = diskSpace(m.l.state); err != nil || total <= 0 {
			return 0, 0, time.Time{}, false
		}
		at = m.now()
	}
	reserve = m.reserveFor(total)
	if loc == locVolume {
		if h := m.vmHostDisk(); h != nil && h.Bounds() {
			// Guard both guest disk reserve and the Mac host volume floor:
			// a sparse VM disk can grow onto the host volume as new slots fill.
			// Conservatively retain the earlier of the guest and host reading
			// timestamps whenever the host bounds growth so slots filled after
			// an older host reading are always charged against host headroom.
			hostHeadroom := max(int64(0), h.HostFree-proto.VMHostDiskFloor)
			if guestHeadroom := free - reserve; hostHeadroom < guestHeadroom {
				free = reserve + hostHeadroom
			}
			if !h.Time.IsZero() && h.Time.Before(at) {
				at = h.Time
			}
		}
	}
	return free, reserve, at, true
}

// Slots reports the workspace slots (SPEC §6.7) for the node's status.
func (m *manager) Slots() proto.SlotState {
	// A full repository cannot receive another AcquireSlot until the
	// scheduler sees that the disk can hold another workspace.
	m.refreshGuestDisk()
	return m.pool.report()
}

func (m *manager) checkDiskFloor() error {
	free, total, err := diskSpace(m.l.state)
	if err != nil {
		return nil // unknown: do not block jobs on a failed statfs
	}
	floor := m.opts.DiskFloor
	if floor <= 0 {
		floor = diskFloor(total)
	}
	if free < floor {
		return fmt.Errorf("%w: %s has %s free, needs at least %s; free some space there", ErrDiskFloor, m.opts.NodeName, fmtGiB(free), fmtGiB(floor))
	}
	return nil
}

func (m *manager) AcquireSlot(ctx context.Context, repoID, hint string, rt proto.RuntimeKind) (proto.SlotRef, error) {
	if err := m.checkDiskFloor(); err != nil {
		return proto.SlotRef{}, err
	}
	if rt == proto.RuntimeContainer {
		if err := m.checkDockerDiskFloor(); err != nil {
			return proto.SlotRef{}, err
		}
		if err := m.checkHostDiskFloor(); err != nil {
			return proto.SlotRef{}, err
		}
		if r := m.cachePauseReason(); r != "" && !heldClass(ctx) {
			// Not for a job of the held class: the pause is for the others
			// (SPEC §6.2); its start stops a full pass still running.
			return proto.SlotRef{}, &cachePauseError{reason: r}
		}
	}
	loc := m.slotLocFor(rt)
	if loc == locVolume {
		if err := m.ensureContainerReadyOpt(ctx, nil, false); err != nil {
			return proto.SlotRef{}, err
		}
	}
	for tries := 0; ; tries++ {
		s, err := m.pool.acquire(ctx, repoID, hint, loc)
		if err != nil {
			return proto.SlotRef{}, err
		}
		err = m.wipeTornSlot(ctx, s)
		if err == nil {
			return m.pool.ref(s), nil
		}
		if errors.Is(err, ErrSlotUnusable) {
			// Its files cannot be deleted by kran's own user and could not
			// be given back: out of use, and the next slot is taken; after
			// the last try the answer is the error, with the slot out of use
			// all the same.
			m.pool.quarantine(s)
			if tries < maxSlotReplacements {
				continue
			}
			return proto.SlotRef{}, err
		}
		m.pool.release(s)
		return proto.SlotRef{}, err
	}
}

func (m *manager) ReleaseSlot(ref proto.SlotRef) {
	s, err := m.pool.lookup(ref)
	if err != nil {
		return
	}
	m.pool.release(s)
}

// Diff scans the slot once and plans the update. When the blob store
// already holds every file the slot lacks (an unchanged repo, or content
// another worktree sent), it carries the plan out right away and reports
// Committed: an unchanged sync then costs one scan (one helper run for a
// slot in the Docker volume), and Commit of the same manifest is a no-op.
func (m *manager) Diff(ctx context.Context, ref proto.SlotRef, mf *proto.Manifest) (proto.SyncPlan, error) {
	for replaced := 0; ; replaced++ {
		plan, err := m.diffSlot(ctx, ref, mf)
		if !errors.Is(err, ErrSlotUnusable) {
			if err != nil && replaced > 0 {
				// The slot given in place of the unusable one is nobody's
				// when the caller gets an error and no new ref: free it now,
				// not at the abandoned-slot pass.
				m.ReleaseSlot(ref)
			}
			return plan, err
		}
		// The slot holds entries kran could not make its own again
		// (slotowner.go): it is out of use and this job gets another, whose
		// ref the caller keeps (plan.Slot). Only when there is none is it
		// an answer, which is "busy", never a failure of the node.
		s, lerr := m.pool.lookup(ref)
		if lerr != nil {
			return plan, err
		}
		if replaced >= maxSlotReplacements {
			m.pool.quarantine(s)
			return plan, err
		}
		next, aerr := m.replaceSlot(ctx, s)
		if aerr != nil {
			return plan, fmt.Errorf("%w; and no other slot could be had: %v", err, aerr)
		}
		if h := m.tun.afterReplaceSlot; h != nil {
			h(next)
		}
		ref = m.pool.ref(next)
	}
}

// diffSlot is one Diff of the slot ref names.
func (m *manager) diffSlot(ctx context.Context, ref proto.SlotRef, mf *proto.Manifest) (proto.SyncPlan, error) {
	s, err := m.pool.lookup(ref)
	if err != nil {
		return proto.SyncPlan{}, err
	}
	if mf.RepoID != "" && mf.RepoID != s.repo {
		return proto.SyncPlan{}, fmt.Errorf("manifest of repo %s does not belong to slot of %s", short(mf.RepoID), short(s.repo))
	}
	if job := m.pool.jobOf(s); job != "" {
		return proto.SyncPlan{}, fmt.Errorf("slot %s/%d is in use by job %s", short(s.repo), s.index, job)
	}
	m.pool.setSynced(s, nil)
	plan := proto.SyncPlan{Slot: ref}
	// Shared: no blob the plan relies on is trimmed until it is carried out.
	m.blobs.trimMu.RLock()
	defer m.blobs.trimMu.RUnlock()
	stored := func(needed []string) bool {
		for _, h := range needed {
			if !m.blobs.has(h) {
				return false
			}
		}
		return true
	}
	var needed []string
	q := m.pool.quickCheck(s, mf)
	if s.loc == locHost {
		root := m.pool.hostPath(s)
		err := m.withOwnerRepair(ctx, s, func() error {
			needed, plan.Changed, plan.Deleted, plan.Committed = nil, 0, 0, false
			p, err := planSlot(root, mf, runtime.GOOS == "darwin", q)
			if err != nil {
				return err
			}
			needed, plan.Changed, plan.Deleted = p.needed, p.changed(), len(p.deletes)
			if stored(needed) {
				if err := applyPlanLocal(root, p, m.blobs, max(2, runtime.NumCPU()/2)); err != nil {
					return fmt.Errorf("sync to %s: %w", m.opts.NodeName, err)
				}
				plan.Committed = true
			}
			return nil
		})
		if err != nil {
			return plan, err
		}
	} else {
		err := m.withOwnerRepair(ctx, s, func() error {
			need, done, err := m.volumeSync(ctx, ref.Path, mf, q, func(n applyNeed) bool { return stored(n.Needed) })
			if err != nil {
				return err
			}
			needed, plan.Changed, plan.Deleted, plan.Committed = need.Needed, need.Changed, need.Deleted, done
			return nil
		})
		if err != nil {
			return plan, err
		}
	}
	if plan.Committed {
		m.pool.setSynced(s, mf)
		return plan, nil
	}
	sizes := make(map[string]int64, len(needed))
	for _, e := range mf.Entries {
		if e.Kind == proto.EntryFile {
			sizes[e.Hash] = e.Size
		}
	}
	for _, h := range needed {
		if !m.blobs.has(h) {
			plan.Missing = append(plan.Missing, h)
			plan.Bytes += sizes[h]
		} else {
			// Used now: the plan relies on it until its Commit, and a trim
			// for the host under a VM's disk deletes blobs unused for an
			// hour (hostbound.go).
			m.blobs.touch(h)
		}
	}
	return plan, nil
}

func (m *manager) PutBlob(ctx context.Context, hash string, size int64, r io.Reader) error {
	return m.blobs.put(ctx, hash, size, r)
}

func (m *manager) Commit(ctx context.Context, ref proto.SlotRef, mf *proto.Manifest) error {
	s, err := m.pool.lookup(ref)
	if err != nil {
		return err
	}
	if job := m.pool.jobOf(s); job != "" {
		return fmt.Errorf("slot %s/%d is in use by job %s", short(s.repo), s.index, job)
	}
	if m.pool.syncedTo(s) == mf {
		return nil // Diff carried it out already
	}
	q := m.pool.quickCheck(s, mf)
	err = m.withOwnerRepair(ctx, s, func() error {
		if s.loc == locHost {
			if _, err := commitLocal(m.pool.hostPath(s), mf, m.blobs, max(2, runtime.NumCPU()/2), runtime.GOOS == "darwin", q); err != nil {
				return fmt.Errorf("sync to %s: %w", m.opts.NodeName, err)
			}
			return nil
		}
		m.blobs.trimMu.RLock()
		_, err := m.volumeApply(ctx, applyReq{Op: "commit", Slot: ref.Path, Manifest: mf, Stale: q.staleList(), HashAll: q.hashAll}, m.openBlob)
		m.blobs.trimMu.RUnlock()
		if err != nil {
			return fmt.Errorf("sync to %s: %w", m.opts.NodeName, err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrSlotUnusable) {
			// The blobs this commit writes were sent for this slot's plan:
			// another slot is not given here, the origin places the job
			// again (the daemon answers "busy") and gets a good one.
			m.pool.quarantine(s)
		}
		return err
	}
	m.pool.setManifest(s, mf)
	return nil
}

func (m *manager) openBlob(hash string) (io.ReadCloser, int64, error) {
	if err := validHash(hash); err != nil { // the apply side names it
		return nil, 0, err
	}
	f, err := os.Open(m.blobs.path(hash))
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %s", ErrMissingBlob, short(hash))
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	m.blobs.touch(hash)
	return f, fi.Size(), nil
}

func (m *manager) Start(ctx context.Context, req StartRequest) (Process, error) {
	id := req.Spec.ID
	if err := validJobID(id); err != nil {
		return nil, err
	}
	if len(req.Spec.Argv) == 0 {
		return nil, errors.New("job has no command")
	}
	s, err := m.pool.lookup(req.Slot)
	if err != nil {
		return nil, err
	}
	if want := m.slotLocFor(req.Runtime); want != s.loc {
		return nil, fmt.Errorf("slot %s/%d does not belong to the %s runtime", short(s.repo), s.index, req.Runtime)
	}
	if job := m.pool.jobOf(s); job != "" {
		return nil, fmt.Errorf("slot %s/%d is in use by job %s", short(s.repo), s.index, job)
	}
	m.jobsMu.Lock()
	prev, dup := m.jobs[id]
	m.jobsMu.Unlock()
	dir := m.l.job(id)
	if _, err := os.Lstat(dir); dup || err == nil {
		// The origin starts the job again here (after a failed start it
		// tried elsewhere, or a backoff): an earlier attempt that has
		// ended gives way, one that still runs does not.
		if !m.retireEnded(ctx, id, prev) {
			return nil, fmt.Errorf("job %s already exists on %s", id, m.opts.NodeName)
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("job %s already exists on %s", id, m.opts.NodeName)
		}
		return nil, fmt.Errorf("job dir: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(dir)
			m.shareLeave(id) // counted by its CPU plan (cpushare.go), if it was
		}
	}()

	spec := superSpec{
		JobID: id, Node: m.opts.NodeName, Namespace: m.ns, Runtime: req.Runtime,
		TTY: req.Spec.TTY, Stdin: req.Spec.Stdin, Nice: req.Nice,
		LeaseTTL: m.tun.leaseTTL, HandoverTTL: m.tun.handoverTTL, NoHandover: req.NoHandover, KillGrace: m.tun.killGrace, SampleEvery: m.tun.sampleEvery,
		CPUs: startLimits(req).CPUs, CtlPath: ctlPath(dir, id), Slot: req.Slot,
		Borrower: req.Borrower, LendsMem: req.LendsMem, Kept: req.Kept, NodeLendsMem: req.NodeLendsMem,
	}
	if req.LeaseTTL > 0 {
		spec.LeaseTTL = req.LeaseTTL
	}
	// A native job goes into its own scope under kran.slice when systemd
	// user scopes work here (below); a container job never does.
	inSlice := (req.Runtime == proto.RuntimeNative || req.Runtime == "") && m.systemdRun != ""
	// "Free at start" is the runtime's own available memory where it has
	// memory of its own (the daemon passes it), else the host's.
	// The cap's base: the booking, or the caller's --mem where that is
	// more (SPEC §6.6, §6.8).
	spec.MemMax, spec.MemDefault = jobMemCap(startLimits(req).Mem, capAvailable(req.MemAvailable), req.Spec.Req.Mem > 0, req.Runtime, inSlice)
	if m.tun.memMax > 0 {
		spec.MemMax = m.tun.memMax
	}
	switch req.Runtime {
	case proto.RuntimeNative, "":
		spec.Runtime = proto.RuntimeNative
		err = m.nativeSpec(&spec, &req, s, dir)
	case proto.RuntimeContainer:
		// Until the job is tracked (it then counts as active), no cache
		// trim may start; one running now is stopped.
		defer m.holdCaches(ctx)()
		err = m.containerSpec(ctx, &spec, &req, s)
	default:
		err = fmt.Errorf("%w: unknown runtime %q", ErrRuntimeUnavailable, req.Runtime)
	}
	if err != nil {
		return nil, err
	}
	if spec.Runtime == proto.RuntimeNative && m.systemdRun != "" {
		spec.Cgroup, spec.Scope = true, m.scopeName(id)
	}
	m.diskProbes(&spec, s, dir)
	b, err := spec.marshal()
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, fileSpec), b, 0o600); err != nil {
		return nil, fmt.Errorf("job spec: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileLease), nil, 0o600); err != nil {
		return nil, fmt.Errorf("job lease: %w", err)
	}
	m.pool.setJob(s, id)
	if err := m.launch(ctx, dir, &spec); err != nil {
		m.pool.setJob(s, "")
		return nil, fmt.Errorf("start job on %s: %w", m.opts.NodeName, err)
	}
	ok = true
	js := m.track(id, dir, spec, req.OnPhase, s)
	if spec.CPUShare {
		m.shareTracked(id)
	}
	return &process{js: js}, nil
}

// diskProbes tells the supervisor where to look when the job fails: the
// disks of its slot and job dir (its tmp), or the Docker disk through the
// sync helper when the slot is in the volume.
func (m *manager) diskProbes(spec *superSpec, s *slot, dir string) {
	spec.DiskPaths = []string{dir}
	if s == nil {
		return
	}
	if s.loc == locVolume {
		spec.DiskExec = []string{"exec", m.syncName(), "df", "-B1", "--output=avail,size", ctrSlots}
		return
	}
	spec.DiskPaths = append(spec.DiskPaths, m.pool.hostPath(s))
}

// nativeSpec fills spec for the native runtime.
func (m *manager) nativeSpec(spec *superSpec, req *StartRequest, s *slot, dir string) error {
	root := m.pool.hostPath(s)
	he := m.hostEnv()
	tp, err := planToolchains(he, req.Spec.Req.Toolchains, m.opts.NodeName)
	if err != nil {
		return err
	}
	spec.ToolchainNote = tp.note
	if t := req.Spec.Req.Tmpfs; t != nil && *t > 0 {
		m.logf("job %s: --tmpfs is ignored: a native job has no tmpfs (only container jobs do)", req.Spec.ID)
	}
	tmp := filepath.Join(dir, dirTmp)
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return fmt.Errorf("job tmp: %w", err)
	}
	spec.Env = nativeEnv(he, req, m.opts.NodeName, root, tmp, tp)
	spec.NativeDocker = m.nativeDockerFor(req, spec.Env, dir)
	argv := leadingCdToSlot(req.Spec.Argv, req.Spec.Shell, req.Spec.Workspace.Root, root)
	st := m.setupFor(req, s, root)
	if script := m.goPreflightFor(req, s, root, root, st); script != "" {
		// Inside the tool environment (mise) the job runs in, before its command.
		argv = workspace.GoPreflightArgv(nativeArgv(argv, he.path, tp, ""), script)
	}
	spec.Argv = nativeArgv(argv, he.path, tp, he.mise)
	rel := path.Clean("/" + req.Spec.Workspace.Rel)[1:]
	spec.Dir = filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(spec.Dir, 0o755); err != nil {
		return fmt.Errorf("job dir in slot: %w", err)
	}
	if st != nil {
		st.Argv = []string{"/bin/sh", "-c", st.Run}
		st.Dir = root
		if len(tp.mise) > 0 && he.mise != "" {
			st.Argv = append(append(append([]string{he.mise, "exec"}, tp.mise...), "--"), st.Argv...)
		}
		spec.Setup = st
	}
	return nil
}

// goPreflightFor returns the Go module preflight script for req, or "": the
// job is a Go job (workspace.NeedsGoPreflight) in a tree with go.sum files
// and its setup is not already the auto-detected Go one (which runs
// before every Go job and fills with the job's proxy). It runs inside the job
// itself, so a project's own setup, which replaces the auto-detected one, does
// not take it away. root is the slot's path as the job sees it.
func (m *manager) goPreflightFor(req *StartRequest, s *slot, hostRoot, root string, st *setupStep) string {
	if !workspace.NeedsGoPreflight(req.Spec.Argv, req.Spec.Env) {
		return ""
	}
	var sums []string
	if mf := m.pool.manifestOf(s); mf != nil {
		paths := make([]string, 0, len(mf.Entries))
		for _, e := range mf.Entries {
			if e.Kind == proto.EntryFile {
				paths = append(paths, e.Path)
			}
		}
		sums = workspace.GoSumsFrom(paths)
	} else if hostRoot != "" {
		sums = workspace.GoSumsIn(hostRoot)
	}
	if len(sums) == 0 {
		return ""
	}
	if st != nil && workspace.IsGoSetup(st.Run) && req.Spec.Env["GOPROXY"] != "off" {
		return ""
	}
	return workspace.GoPreflightScript(root, sums, workspace.GoPreflightBudget)
}

// setupFor decides whether the project setup must run in this slot: the
// spec's setup or the auto-detected one, when its key (command + content
// of the key files) differs from the last successful run in the slot.
func (m *manager) setupFor(req *StartRequest, s *slot, hostRoot string) *setupStep {
	mf := m.pool.manifestOf(s)
	var hashes map[string]string
	if mf != nil {
		hashes = make(map[string]string, len(mf.Entries))
		for _, e := range mf.Entries {
			if e.Kind == proto.EntryFile {
				hashes[e.Path] = e.Hash
			}
		}
	}
	exists := func(rel string) bool {
		if hashes != nil {
			_, ok := hashes[rel]
			return ok
		}
		if hostRoot == "" {
			return false
		}
		_, err := os.Lstat(filepath.Join(hostRoot, filepath.FromSlash(rel)))
		return err == nil
	}
	sp := req.Spec.Setup
	if sp == nil {
		sp = workspace.SetupFor(exists, req.Spec.Argv)
	}
	if sp == nil || strings.TrimSpace(sp.Run) == "" {
		return nil
	}
	h := sha256.New()
	h.Write([]byte(sp.Run))
	keys := append([]string(nil), sp.Key...)
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte{0})
		h.Write([]byte(k))
		h.Write([]byte{0})
		if hashes != nil {
			h.Write([]byte(hashes[k]))
		} else if hostRoot != "" {
			if b, err := os.ReadFile(filepath.Join(hostRoot, filepath.FromSlash(k))); err == nil {
				sum := sha256.Sum256(b)
				h.Write(sum[:])
			}
		}
	}
	key := hex.EncodeToString(h.Sum(nil))
	keyFile := m.pool.setupKeyPath(s)
	if b, err := os.ReadFile(keyFile); err == nil && strings.TrimSpace(string(b)) == key && !sp.Always && !workspace.IsGoSetup(sp.Run) {
		return nil
	}
	return &setupStep{Run: sp.Run, KeyFile: keyFile, Key: key}
}

func (m *manager) Attach(ctx context.Context, jobID string) (Process, error) {
	if err := validJobID(jobID); err != nil {
		return nil, err
	}
	m.jobsMu.Lock()
	js, ok := m.jobs[jobID]
	m.jobsMu.Unlock()
	if ok {
		return &process{js: js}, nil
	}
	dir := m.l.job(jobID)
	var spec superSpec
	if err := readJSON(filepath.Join(dir, fileSpec), &spec); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w %s on %s", ErrUnknownJob, jobID, m.opts.NodeName)
		}
		// Unreadable or corrupt spec.json is uncertain evidence, not absence:
		// callers must not treat it as ErrUnknownJob and rerun elsewhere.
		return nil, fmt.Errorf("read job %s spec on %s: %w", jobID, m.opts.NodeName, err)
	}
	m.jobsMu.Lock()
	if js, ok := m.jobs[jobID]; ok {
		m.jobsMu.Unlock()
		return &process{js: js}, nil
	}
	m.jobsMu.Unlock()
	return &process{js: m.track(jobID, dir, spec, nil, nil)}, nil
}

// MeasuringCreated lists the active jobs whose supervisors read the
// containers they created into their live readings (liveSample.Created,
// created.go): a supervisor of an older kran, still running a job started
// before an upgrade, does not, and its job's containers stay counted among
// the runtime's other containers.
func (m *manager) MeasuringCreated() []string {
	m.jobsMu.Lock()
	var dirs []string
	var ids []string
	for id, js := range m.jobs {
		if !js.isDone() {
			ids, dirs = append(ids, id), append(dirs, js.dir)
		}
	}
	m.jobsMu.Unlock()
	now := time.Now()
	var out []string
	for i, id := range ids {
		var s liveSample
		// A reading that stopped (the supervisor's own stats read fails)
		// no longer stands for the containers.
		if readJSON(filepath.Join(dirs[i], fileLive), &s) == nil && s.Created && now.Sub(s.Time) <= 3*createdListEvery {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func (m *manager) Active() []string {
	m.jobsMu.Lock()
	defer m.jobsMu.Unlock()
	var out []string
	for id, js := range m.jobs {
		if !js.isDone() {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// HandOver marks the listed active jobs handed over: the supervisor of a
// marked job that sees no heartbeat after the mark waits HandoverTTL for
// one (watchLease). A job that ended, or that this manager does not know,
// is skipped.
func (m *manager) HandOver(ids []string) int {
	n := 0
	for _, id := range ids {
		m.jobsMu.Lock()
		js := m.jobs[id]
		m.jobsMu.Unlock()
		if js == nil || js.isDone() {
			continue
		}
		if err := touchFile(filepath.Join(js.dir, fileHandover)); err != nil {
			m.logf("hand over %s: %v", id, err)
			continue
		}
		n++
	}
	return n
}

// HandOverAll marks every active job, and keeps this manager from renewing
// leases from now on: it is the daemon's last act before it stops.
func (m *manager) HandOverAll() int {
	m.leaseMu.Lock()
	m.handedOver.Store(true)
	m.leaseMu.Unlock()
	return m.HandOver(m.Active())
}

// touchFile creates the file or sets its mtime to now.
func touchFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	f.Close()
	now := time.Now()
	return os.Chtimes(path, now, now)
}

func (m *manager) Run(ctx context.Context) error {
	// The runner image is built on the first container job (see
	// ensureImage), not here: most nodes never run one, and a build at
	// every start would cost minutes of CPU and gigabytes of disk.
	m.Reap(ctx)
	reap := time.NewTicker(m.tun.reapEvery)
	defer reap.Stop()
	trim := time.NewTicker(m.tun.trimEvery)
	defer trim.Stop()
	refresh := time.NewTicker(10 * time.Minute)
	defer refresh.Stop()
	// The CPU share's passes (cpushare.go) run beside this loop, so a
	// slow Docker never holds up the reaper; ctx ends both.
	go m.shareLoop(ctx)
	// When the containers jobs created were last used (lefttouch.go).
	go m.touchLoop(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-reap.C:
			if err := m.Reap(ctx); err != nil {
				m.logf("reaper: %v", err)
			}
		case <-trim.C:
			m.trimBlobs()
		case <-refresh.C:
			m.Refresh(ctx)
		}
	}
}

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// retireWait bounds the wait for the supervisor of an ended attempt to
// exit; the pauses between two looks at its lock double from
// retirePauseMin up to retirePauseMax.
const (
	retireWait     = 2 * time.Second
	retirePauseMin = 5 * time.Millisecond
	retirePauseMax = 250 * time.Millisecond
)

// supervisorExited reports that the attempt in dir wrote its status and
// its supervisor released the job's lock. The status is the supervisor's
// last write, but the lock goes only when its process has exited, so for a
// moment an ended attempt still looks alive, and a start that follows at
// once is given that moment. Without a status the attempt may still run:
// no wait. The status is read again at every look, so a directory another
// start made meanwhile is never taken for the ended one.
func supervisorExited(ctx context.Context, dir string) bool {
	deadline := time.Now().Add(retireWait)
	for pause := retirePauseMin; ; pause = min(2*pause, retirePauseMax) {
		if _, err := os.Stat(filepath.Join(dir, fileStatus)); err != nil {
			return false
		}
		if !supervisorAlive(dir) {
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(pause, left)):
		}
	}
}

// retireEnded removes what an earlier attempt of job id left on this node,
// when that attempt has ended: its record, its job directory and its
// containers, each by the job's exact id. It reports false (nothing
// removed) while the attempt may still run: tracked and not done, or its
// directory without a status, or with a supervisor that still holds the
// job's lock after retireWait (supervisorExited). A start that
// failed (its setup, say) keeps its directory for the origin to read, and
// the next start of the same job on this node collided with it ("job …
// already exists").
func (m *manager) retireEnded(ctx context.Context, id string, prev *jobState) bool {
	if prev != nil && !prev.isDone() {
		return false
	}
	dir := m.l.job(id)
	var spec superSpec
	if _, err := os.Lstat(dir); err == nil {
		if !supervisorExited(ctx, dir) {
			return false
		}
		readJSON(filepath.Join(dir, fileSpec), &spec)
	}
	m.jobsMu.Lock()
	if cur, ok := m.jobs[id]; ok && cur == prev {
		delete(m.jobs, id)
	}
	m.jobsMu.Unlock()
	if spec.Runtime == proto.RuntimeContainer {
		if dk, _ := m.docker(); dk != nil {
			name := m.ns + "-job-" + id
			// Only these two names: the job's container and its setup's.
			dk.run(ctx, nil, "rm", "--force", "--volumes", name, name+"-setup")
		}
	}
	if spec.CtlPath != "" && !strings.HasPrefix(spec.CtlPath, dir) {
		os.Remove(spec.CtlPath)
	}
	if err := os.RemoveAll(dir); err != nil {
		m.logf("job %s: could not remove the earlier attempt's directory: %v", id, err)
		return false
	}
	m.logf("job %s: started again here; the earlier attempt had ended, its record and directory are removed", id)
	return true
}
