// Package execenv executes jobs on a target node: slots, manifest apply,
// blob cache, project setup, runtimes (native/container), the per-job
// supervisor, process-tree kill, resource caps and the reaper. SPEC §6.2,
// §6.7, §6.8.
package execenv

import (
	"context"
	"io"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Manager is the target-side execution API. The daemon calls it for jobs
// arriving from peers (remote) — local jobs are executed by the CLI itself.
// All methods are safe for concurrent use.
type Manager interface {
	// Runtimes reports what this node can execute (probed at start and
	// refreshed by Refresh).
	Runtimes(ctx context.Context) []proto.Runtime
	Refresh(ctx context.Context) error

	// AcquireSlot reserves a slot for the repo (preferring the slot last
	// used by worktree `hint`). Blocks until one is free or ctx ends.
	AcquireSlot(ctx context.Context, repoID, hint string, rt proto.RuntimeKind) (proto.SlotRef, error)
	// Diff compares a manifest with the slot and returns the blobs it needs.
	Diff(ctx context.Context, slot proto.SlotRef, m *proto.Manifest) (proto.SyncPlan, error)
	// PutBlob stores one blob (content must hash to `hash`; verified).
	PutBlob(ctx context.Context, hash string, size int64, r io.Reader) error
	// Commit materializes the manifest into the slot (atomic per file,
	// deletes extras except Keep, restores modes and mtimes).
	Commit(ctx context.Context, slot proto.SlotRef, m *proto.Manifest) error
	ReleaseSlot(slot proto.SlotRef)

	// Start runs the job's setup (if needed) and command under a detached
	// supervisor and returns a handle. Setup output goes to the same output
	// stream, preceded by a Phase callback.
	Start(ctx context.Context, req StartRequest) (Process, error)
	// Attach reconnects to a running or finished job (after daemon restart).
	Attach(ctx context.Context, jobID string) (Process, error)
	// Active lists job IDs with live supervisors.
	Active() []string
	// MeasuringCreated lists the active jobs whose live readings include
	// the containers they created through kran's proxy (SPEC §6.3).
	MeasuringCreated() []string
	// HandOver marks the listed active jobs handed over (their supervisors
	// wait HandoverTTL for the next heartbeat) and returns how many it
	// marked; HandOverAll marks every active job and, as the daemon stops,
	// makes this manager's Renew a no-op, so a heartbeat still in flight
	// cannot undo the mark.
	HandOver(ids []string) int
	HandOverAll() int

	// Reap runs one reaper pass (also runs periodically once Run is called).
	Reap(ctx context.Context) error
	// Run starts background loops (reaper, cache trim) until ctx ends.
	Run(ctx context.Context) error
}

type StartRequest struct {
	Spec    proto.JobSpec
	Slot    proto.SlotRef
	Runtime proto.RuntimeKind
	Alloc   proto.Resources // admitted resources; caps derive from it (SPEC §6.8)
	// MemAvailable is the memory available in the job's runtime when that
	// runtime has memory of its own (SPEC §6.3): it bounds the job's memory
	// cap. 0: the host's available memory applies (measured at start).
	MemAvailable int64
	Nice         int
	// CPUCap is the machine's accept.cpu_cap ("pool": a container job may
	// use every CPU kran may use here; else, "ask" or "", it is capped at
	// its ask) and
	// ReserveCPUs the machine's CPU reserve in force (SPEC §6.8, §6.13).
	CPUCap      string
	ReserveCPUs float64
	Origin      string // origin node name (KRAN_ORIGIN)
	// Borrower: the job runs on memory other jobs lent (SPEC §6.3): it goes
	// first in the kernel's kill order (oom_score_adj 1000) and its end
	// reason says so. LendsMem: it may lend memory: a container job of it
	// ranks after every borrower (0, as if its owner ran it).
	Borrower, LendsMem bool
	// Kept: a --firm job or one of the machine's hold class where memory is
	// lent: the last of kran's jobs in the kill order (oomscore.Kept).
	Kept bool
	// NodeLendsMem: this machine lends memory (accept.lend has "mem"): a
	// native job that neither borrows nor lends ranks above a lender
	// (oomscore.For).
	NodeLendsMem bool
	// OnPhase is called on setup/running transitions.
	OnPhase func(proto.Phase)
	// LeaseTTL is the lease of this job (0: LeaseTTL): the one its origin
	// publishes, 15 s for an origin that publishes none. NoHandover: the
	// supervisor ignores hand-over marks (that origin gives a job up after
	// its own lease and never says it is coming back).
	LeaseTTL   time.Duration
	NoHandover bool
}

// LegacyLeaseTTL is the lease kran had before it published one (SPEC §6.2):
// what a job of an origin that publishes none gets.
const LegacyLeaseTTL = 15 * time.Second

// Process is a supervised job. Output is a single ordered stream of frames
// (stdout/stderr) addressed by byte offset so a reattaching reader resumes.
type Process interface {
	JobID() string
	// Output returns a reader of output frames starting at offset; it
	// blocks for new output and returns io.EOF after the job ended and all
	// output was delivered. Each Read yields whole frames encoded with
	// proto.WriteFrame (FrameStdout / FrameStderr).
	Output(offset int64) io.ReadCloser
	// Stdin writes to the job's stdin (when spec.Stdin); CloseStdin sends EOF.
	Stdin() io.WriteCloser
	Resize(proto.TTY) error
	Signal(name string) error
	// Renew extends the lease (SPEC §6.2) by LeaseTTL from now.
	Renew() error
	// Live returns current cpu (cores) and memory of the job tree.
	Live() proto.Resources
	// Wait blocks until the job ended and returns its exit.
	Wait(ctx context.Context) (proto.Exit, error)
}

// LeaseTTL is how long a job survives without a heartbeat. It outlasts a
// link that flaps: on 2026-11-23 mariuspc's connection dropped for 48 s (and
// on other occasions for 13 to 48 s), which a lease of 15 s turned into two
// lost jobs of 93 and 22 minutes. Cancels do not wait for it: job.cancel
// and a gone kran run stop the job at once.
const LeaseTTL = 120 * time.Second

// HandoverTTL is how long a job survives without a heartbeat once its
// daemon (the target's, or its origin's) said it stops on purpose and will
// be back: a restart or an upgrade, however slow, never costs a running job
// (SPEC §6.2). A heartbeat ends it: the lease is LeaseTTL again.
const HandoverTTL = 10 * time.Minute

// Options configure a Manager.
type Options struct {
	StateDir    string // node state dir (slots/, blobs/, jobs/)
	NodeName    string
	Self        string // path of the running kran binary (for `kran internal supervise`)
	LinuxBinary string // path to a linux kran binary of the node arch (container runtime on darwin)
	BlobCap     int64  // bytes; 0 = default (20 GiB, 8 GiB on a host of a VM, at most a tenth of the disk)
	// JobSpoolBudget bounds the bytes finished jobs' dirs hold (their
	// output spools go first, then whole dirs, oldest first); 0 =
	// DefaultJobSpoolBudget, below zero = no bound.
	JobSpoolBudget int64
	DiskFloor      int64 // bytes; 0 = default max(10 GiB, 5%)
	// CacheBudget bounds the container runtime's shared caches (bytes;
	// 0 = min(20 GiB, a quarter of the Docker disk)).
	CacheBudget int64
	// HeldClassBusy reports whether a job of the node's held class
	// (accept.hold, SPEC §6.12) runs or waits on this node; nil: none does.
	// While one does, no pause for the caches starts (SPEC §6.2).
	HeldClassBusy func() bool
	// BuildCacheOff: runtime.container.build_cache_trim = "off": the node
	// does not trim Docker's build cache when its disk nears the floor
	// (SPEC §6.2).
	BuildCacheOff bool
	// BuildCacheOn: build_cache_trim = "on": the step runs also on an
	// engine that is not kran's own (unset: only on a lima or colima VM the
	// node reads, SPEC §6.2).
	BuildCacheOn bool
	// CacheTrimMargin is how far above DiskReserve the Docker disk should
	// stay: below reserve plus margin, a trim runs while jobs run (bytes;
	// 0 = max(5 GiB, 5% of the disk)).
	CacheTrimMargin int64
	// DiskReserve is the free space kran keeps on the disks it fills
	// (Docker disk: caches, then idle slots; this machine's disk: idle
	// slots), bytes; 0 = max(25 GiB, 20%), at most 50 GiB.
	DiskReserve int64
	// SlotsPerRepo is how many workspace slots one repository may have per
	// location (SPEC §6.7); 0 = SlotsPerRepo(CPUs).
	SlotsPerRepo int
	Logf         func(format string, args ...any)

	// Container is config runtime.container.enabled: "auto" (default:
	// offered when Docker is reachable), "true"/"on" or "false"/"off".
	Container string
	// FreshHomeFor names the container jobs (accept terms, judged by the
	// job's labels, pin and owner) that run with a fresh home of their own
	// (runtime.container.fresh_home_for, SPEC §6.8).
	FreshHomeFor []string
	// FsyncOff: runtime.container.fsync = "off": the job's fsync-family
	// calls on its own files are answered, not done (SPEC §6.8).
	FsyncOff bool
	// Namespace prefixes every system resource kran creates: systemd slice
	// and scopes, Docker containers, volumes and the runner image. Default
	// "kran". Tests and side-by-side installs use their own (e.g.
	// "kran-test") so reapers never touch each other's resources.
	Namespace string
	// VMDisk returns the node's latest reading of the host under its
	// container runtime's VM disk (metrics, RuntimeMetrics.VMDisk; nil:
	// none). Below proto.VMHostDiskFloor container slots are refused and
	// the reaper trims kran's own state (SPEC §6.2).
	VMDisk func() *proto.VMHostDisk
	// VMInside returns the local prober's latest guest disk sample.
	VMInside func() *proto.RuntimeInside
	// HostTrimOffUntil keeps the reaper's trim for the host under the VM's
	// disk off until then (runtime.container.host_trim_off_until; zero:
	// on). The placement bound holds regardless.
	HostTrimOffUntil time.Time
	// CPUCap is accept.cpu_cap as the daemon read it at its start: jobs
	// that run under the CPU share and survive a restart get their
	// ceilings from it (cpushare.go); each start passes its own too.
	CPUCap string
	// ShareNoLend: accept.cpu_share_lend = false: under "share" a job's
	// unused share is not lent to the others (cpulend.go).
	ShareNoLend bool
	// RootlessEngine: the owner's opt-in file (config.RootlessOptInFile) to the
	// --needs rootless-engine class (SPEC §6.15). Without it a job of the
	// class is refused here, whatever its origin placed, and the class's
	// image is never built.
	RootlessEngine bool
}

// RootlessProber is the optional part of a Manager that reads whether a
// container of the --needs rootless-engine class can start a rootless
// engine here (SPEC §6.15): one throw-away container with the class's
// options.
type RootlessProber interface {
	ProbeRootlessEngine(ctx context.Context) proto.RootlessEngine
}

// Trimmer is the optional part of a Manager that runs the trim pass on
// demand (`kran trim`): idle workspaces, finished job spool over its
// budget, blobs over their cap. It never removes a volume, an image or a
// running job's dir. dry removes nothing.
type Trimmer interface {
	Trim(ctx context.Context, dry bool) proto.TrimResult
}

// LeftTrimmer is the optional part of a Manager that removes the
// containers jobs left behind (`kran trim --left-containers`, SPEC §6.8):
// created through kran's proxy, the creator ended longer ago than
// olderThan, not kept on purpose, nothing running attached to them. Never a
// volume or an image. dry removes nothing.
type LeftTrimmer interface {
	TrimLeft(ctx context.Context, olderThan time.Duration, dry bool) proto.TrimLeftResult
}

// New returns the production Manager.
func New(opts Options) (Manager, error) { return newManager(opts) }
