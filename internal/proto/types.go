// Package proto holds the types shared by the CLI, the daemon, peers and the
// web UI. JSON field names are part of the public API (the UI and --json
// output depend on them); change them only together with every consumer.
package proto

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// APIVersion is the local HTTP API and run-session version. Peers compare
// ProtocolMajor in hello; a mismatch refuses the connection with a reason.
const (
	APIVersion    = "v1"
	ProtocolMajor = 1
	ProtocolMinor = 1
)

// DiskFloor is the free space below which a node takes no remote jobs and
// kran stops filling the disk: 5% of it, at least 10 GiB and at most
// 20 GiB (5% of a large disk that is otherwise fine would keep a node out
// with tens of GiB free).
func DiskFloor(total int64) int64 {
	return max(10<<30, min(total/20, 20<<30))
}

// MemCap is a job's memory cap (SPEC §6.8). Only memory the user asked
// for explicitly (--mem, or a .kran.toml rule's mem) caps a job: twice
// that, at least 2 GiB, at most what is free when it starts. A learned or
// default estimate never does (0 = no cap): it places and books the job,
// but a command whose needs grew past it (more tests than last time) must
// not be killed for it; memory the machine really lacks is the kernel's
// and the node's guards' business, and kran says so when it happens.
func MemCap(alloc, avail int64, explicit bool) int64 {
	if alloc <= 0 || !explicit {
		return 0
	}
	c := max(2*alloc, 2<<30)
	if avail > 0 && c > avail {
		c = max(avail, alloc)
	}
	return c
}

// DefaultMemCap is the cap of a job without --mem where nothing above it
// bounds the memory of kran's jobs together (SPEC §6.8): a container job
// (its Docker VM on macOS, Docker's own cgroup on Linux) and a native job
// on a node without kran.slice (macOS, Linux without a systemd user
// session). There one runaway job could fill the machine or the VM, whose
// kernel then kills whatever it picks: another job, a test database, the
// sync helper. Twice the estimate, at least 8 GiB, at most what is free
// when it starts. A local or native job inside kran.slice gets no cap
// without --mem: the slice bounds them all.
func DefaultMemCap(alloc, avail int64) int64 {
	if alloc <= 0 {
		return 0
	}
	c := max(2*alloc, 8<<30)
	if avail > 0 && c > avail {
		c = max(avail, alloc)
	}
	return c
}

// Process caps on Linux (systemd TasksMax, threads included). A job's scope
// and kran.slice as a whole stop a runaway fork loop at the cap instead of
// letting it take the machine down; a parallel build with threaded test
// binaries stays far below either.
const (
	JobTasksMax   = 8192
	SliceTasksMax = 16384
)

// ---------------------------------------------------------------------------
// Nodes

// NodeStatus is the scheduling status of a node as seen from this daemon.
type NodeStatus string

const (
	NodeOnline   NodeStatus = "online"
	NodeOffline  NodeStatus = "offline"  // not reachable; Reason says why
	NodeDraining NodeStatus = "draining" // finishes running jobs, accepts none
	NodeDegraded NodeStatus = "degraded" // reachable but failing (circuit breaker open) or disk floor hit
)

// RuntimeKind is how a node executes a job.
type RuntimeKind string

const (
	RuntimeNative    RuntimeKind = "native"
	RuntimeContainer RuntimeKind = "container"
)

// NodeInfo is the static description of a node (refreshed on daemon start and
// every 10 minutes).
type NodeInfo struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`   // GOOS
	Arch      string `json:"arch"` // GOARCH
	OSVersion string `json:"os_version"`
	Version   string `json:"version"` // kran version
	// LeaseTTLSeconds: how long this node's supervisors keep a job without
	// a heartbeat (execenv.LeaseTTL); an origin never gives a job there up
	// before that (0: an older kran, 15 s then).
	LeaseTTLSeconds float64   `json:"lease_ttl_s,omitempty"`
	CPUModel        string    `json:"cpu_model"`
	CPUs            int       `json:"cpus"`      // logical CPUs
	PerfCPUs        int       `json:"perf_cpus"` // performance cores where known (big.LITTLE / Apple P-cores), else CPUs
	MemTotal        int64     `json:"mem_total"`
	DiskTotal       int64     `json:"disk_total"` // volume holding the state dir
	GPUs            []GPU     `json:"gpus,omitempty"`
	Runtimes        []Runtime `json:"runtimes"`
	// SingleCoreScore is a relative CPU speed score from a short built-in
	// benchmark (higher is faster); used as the initial speed prior.
	SingleCoreScore float64           `json:"single_core_score"`
	Labels          map[string]string `json:"labels,omitempty"`
	StartedAt       time.Time         `json:"started_at"`
}

type GPU struct {
	Vendor   string `json:"vendor"` // nvidia | apple | amd
	Model    string `json:"model"`
	MemTotal int64  `json:"mem_total,omitempty"` // 0 when unified with system memory
	Unified  bool   `json:"unified"`             // shares system memory (GB10, Apple)
}

// Runtime is one way a node can execute jobs.
type Runtime struct {
	Kind RuntimeKind `json:"kind"`
	OS   string      `json:"os"`   // OS seen by the job (container: "linux")
	Arch string      `json:"arch"` // arch seen by the job
	// CPUs and Mem bound what this runtime can use (container: the Docker
	// VM's resources on macOS, the host's on Linux).
	CPUs      int    `json:"cpus"`
	Mem       int64  `json:"mem"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"` // why not available
	// Toolchains found on this runtime, e.g. {"go":"1.25.10","node":"24.8.0","mise":"2026.10.1"}.
	Toolchains map[string]string `json:"toolchains,omitempty"`
	Docker     bool              `json:"docker"` // jobs can reach a Docker daemon
	// NoKillScore: kran cannot give a borrower's container on this runtime
	// its oom_score_adj, so a borrower there is not first in the kernel's
	// kill order and no idle job lends its memory there (SPEC §6.3). No
	// runtime of this version says so: rootless Docker takes the borrower's
	// raise too. false from an older node, which cannot be told apart.
	NoKillScore bool `json:"no_kill_score,omitempty"`
	// the container runtime's image is not built yet. On a node that ran
	// container jobs before, the daemon builds it at start and the runtime
	// is unavailable until then (Reason says so); elsewhere the first
	// container job builds it (about 30 s) before it can start.
	FirstUse bool `json:"first_use,omitempty"`
	// Caches: the container runtime's shared caches as its last trim
	// found them (nil until one ran).
	Caches *CacheStatus `json:"caches,omitempty"`
	// HostTrim: the last reaper pass for a host short under the runtime's
	// VM disk (SPEC §6.2); nil until one ran.
	HostTrim *VMHostTrim `json:"host_trim,omitempty"`
	// BuildCacheTrim: the last time the node trimmed Docker's build cache
	// for a disk near its floor (SPEC §6.2); nil until one ran, and unless
	// it is switched off.
	BuildCacheTrim *BuildCacheTrim `json:"build_cache_trim,omitempty"`
	// DiskHolders are the largest holders of the runtime's disk as the node
	// last read them, largest first (at most DiskHoldersMax), while the
	// disk is within the margin of the floor; the scheduler names them in
	// the reason a job waits for disk (SPEC §6.2). Nil when not read.
	DiskHolders []DiskHolder `json:"disk_holders,omitempty"`
	// LeftContainers are the containers jobs created through kran's Docker
	// proxy whose creators ended more than LeftAfter ago, as the node last
	// read them (SPEC §6.8, "containers jobs leave behind"); nil: none, not
	// read, or an older node.
	LeftContainers []LeftContainer `json:"left_containers,omitempty"`
	// RecentContainers are the job's foreground containers (it attached to
	// them) that still run after their job ended less than LeftAfter ago,
	// named at once (SPEC §6.8). A field of its own: an origin that does not
	// know it ignores it, never takes them for left over a day ago.
	RecentContainers []LeftContainer `json:"recent_containers,omitempty"`
	// Problem: a defect of the node itself (not of Docker) that keeps this
	// runtime unavailable and that an operator fixes by hand. Reason carries
	// the same thing as one sentence.
	Problem *RuntimeProblem `json:"problem,omitempty"`
	// SlotLoc says where this runtime's jobs get their workspace slots
	// (SlotLocHost, SlotLocVolume; SPEC §6.7); "" from an older node.
	SlotLoc string `json:"slot_loc,omitempty"`
	// PipeUserPagesSoft is fs.pipe-user-pages-soft of the Linux kernel this
	// runtime's jobs run under (the host's, or on macOS the Docker VM's as
	// last read through the sync helper); 0 = unknown or not Linux. kran
	// only reports it (kran doctor), it never changes it.
	PipeUserPagesSoft int64 `json:"pipe_user_pages_soft,omitempty"`
	// FsyncOff: the node's container jobs run with fsync off
	// (runtime.container.fsync = "off", SPEC §6.8): a test that depends on
	// durability can fail there and nowhere else.
	FsyncOff bool `json:"fsync_off,omitempty"`
	// Hold: the runtime is unavailable for a while by kran's own choice,
	// and says so as data beside Available false and Reason (nil: no such
	// hold). A caller waits for it, at most until Until, instead of taking
	// the runtime for gone (SPEC §6.2).
	Hold *RuntimeHold `json:"hold,omitempty"`
}

// OriginSpoolStatus is an origin's spool after its last pass: the bytes of
// final jobs' output kept, the budget (below zero: none), what of the kept
// is from the last day (it stays whatever the budget), and when.
type OriginSpoolStatus struct {
	Kept   int64     `json:"kept"`
	Budget int64     `json:"budget"`
	Day    int64     `json:"day"`
	At     time.Time `json:"at"`
}

// RuntimeHold is a runtime held back for a while (Runtime.Hold).
type RuntimeHold struct {
	// Reason is what holds it: RuntimeHoldCacheTrim.
	Reason string `json:"reason"`
	// Since when it holds, and when it ends at the latest (UTC).
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	// Free and Reserve: the Docker disk's free bytes as last measured and
	// the free bytes kran keeps there (0: not measured).
	Free    int64 `json:"free"`
	Reserve int64 `json:"reserve"`
	// Trimming: the trim runs; else it waits for Waiting running container
	// jobs to end before it starts.
	Trimming bool `json:"trimming"`
	Waiting  int  `json:"waiting"`
	// Used and Budget are set when the hold is for the caches' budget, not
	// for the disk: the bytes the caches held at the last measure and the
	// budget they are over by a quarter or more (SPEC §6.2).
	Used   int64 `json:"used,omitempty"`
	Budget int64 `json:"budget,omitempty"`
}

// RuntimeHoldCacheTrim: new container jobs wait for a starved cache trim
// on the Docker disk (SPEC §6.2), at most 15 minutes.
const RuntimeHoldCacheTrim = "cache-trim"

// PipeUserPagesDefault is the kernel's default fs.pipe-user-pages-soft:
// once one user's pipes hold that many pages, every new pipe of the user
// gets a single page, and a writer that puts more than 4 KiB into a pipe
// nobody reads yet blocks. All jobs of a node run as one user.
// PipeUserPagesWanted is what kran doctor asks for.
const (
	PipeUserPagesDefault = 16384
	PipeUserPagesWanted  = 262144
)

// RuntimeProblem codes.
const (
	// ProblemLinuxBinaryMissing: the Linux kran for this daemon's own
	// version is not in the node's binary cache, so the container runtime
	// (macOS: the sync helper and the runner image) cannot be set up.
	ProblemLinuxBinaryMissing = "linux_binary_missing"
	// ProblemLinuxBinaryNotFile: the path exists but is not a regular file.
	ProblemLinuxBinaryNotFile = "linux_binary_not_a_file"
	// ProblemLinuxBinaryNotExecutable: the file exists without execute permission.
	ProblemLinuxBinaryNotExecutable = "linux_binary_not_executable"
)

// RuntimeProblem says what is wrong with a runtime and how to fix it.
type RuntimeProblem struct {
	Code    string `json:"code"`
	Version string `json:"version,omitempty"` // the daemon's version the file is for
	Path    string `json:"path,omitempty"`    // where the daemon looks for it
	// Release: the version is a published release, so the file is the same
	// asset `kran upgrade` fetches. False for a development build.
	Release bool   `json:"release,omitempty"`
	Fix     string `json:"fix,omitempty"` // what to do, one sentence
}

// CacheStatus describes the container runtime's shared caches (toolchains,
// module and package caches, the persistent home) after their last trim.
type CacheStatus struct {
	Used      int64 `json:"used"`      // bytes
	Budget    int64 `json:"budget"`    // bytes the caches may use
	DiskFree  int64 `json:"disk_free"` // free bytes on the Docker disk
	DiskTotal int64 `json:"disk_total"`
	// Reserve is the free space kran keeps on that disk, trimming its
	// caches and then idle slots.
	Reserve   int64     `json:"reserve,omitempty"`
	Reclaimed int64     `json:"reclaimed"` // bytes the last trim freed
	At        time.Time `json:"at"`        // when it ran
	// Deletable is the part of the caches a full trim may delete (cache
	// entries of kinds kran knows; not the persistent home's other files or
	// installed binaries), as the last scan found it; Scanned says it was
	// measured (0 is then "nothing", not "unknown"). The caches that stay
	// whatever a trim does are Used less Deletable.
	Deletable int64 `json:"deletable,omitempty"`
	Scanned   bool  `json:"scanned,omitempty"`
	// Floor is kran's disk floor on that disk and Margin how far above it
	// the node starts its own trim of what jobs leave in Docker (SPEC §6.2,
	// "the floor margin"); 0 from an older node.
	Floor  int64 `json:"floor,omitempty"`
	Margin int64 `json:"margin,omitempty"`
	// ScratchRemoved and ScratchBytes: the jobs' scratch folders the last
	// trim removed from the shared home (a top-level folder no dot entry,
	// quiet for a day, SPEC §6.8); 0 from an older node.
	ScratchRemoved int   `json:"scratch_removed,omitempty"`
	ScratchBytes   int64 `json:"scratch_bytes,omitempty"`
}

// DiskHoldersMax is how many holders a runtime names.
const DiskHoldersMax = 3

// DiskHolder is one thing that holds room on the runtime's disk: kran's
// own volume or a kind of what jobs left in Docker, by name and size, never
// by content (SPEC §6.2, "what holds the disk").
type DiskHolder struct {
	Name  string `json:"name"`            // "kran-cache", "Docker build cache", "Docker images", a volume's name
	Bytes int64  `json:"bytes"`           // what it holds on the disk
	Items int    `json:"items,omitempty"` // how many (images, build cache entries); 0 for one volume
}

// DiskHoldersWords lists holders as "Docker images 38.4 GiB (10), kran-cache
// 24.7 GiB", sizes by size ("" for none).
func DiskHoldersWords(hs []DiskHolder, size func(int64) string) string {
	var out string
	for i, h := range hs {
		if i > 0 {
			out += ", "
		}
		out += h.Name + " " + size(h.Bytes)
		if h.Items > 1 {
			out += fmt.Sprintf(" (%d)", h.Items)
		}
	}
	return out
}

// BuildCacheTrim is what the node's own pass over Docker's build cache did
// when its disk came within the margin of the floor (SPEC §6.2): the build
// cache nothing used for a day (BuildKit's records, never an image, a
// volume or a container) and what that freed.
type BuildCacheTrim struct {
	At         time.Time `json:"at"`
	Entries    int       `json:"entries"`               // build cache records removed
	Freed      int64     `json:"freed"`                 // bytes BuildKit says they held
	FreeBefore int64     `json:"free_before,omitempty"` // free on the Docker disk before and after (0: not read)
	FreeAfter  int64     `json:"free_after,omitempty"`
	Error      string    `json:"error,omitempty"` // the call failed: what Docker said
	// Off: the step did not run at At (the disk was near the floor); nothing
	// else is set then. Shared says why: the engine is not kran's own (a
	// host's Docker, Docker Desktop, OrbStack), so the step is off unless
	// runtime.container.build_cache_trim = "on"; unset, "off" was set.
	Off    bool `json:"off,omitempty"`
	Shared bool `json:"shared,omitempty"`
}

// NodeMetrics are live measurements (sampled every 2 s, published every 2 s).
type NodeMetrics struct {
	Time         time.Time `json:"time"`
	Load1        float64   `json:"load1"`
	CPUBusy      float64   `json:"cpu_busy"`               // 0..1 over the sample window, all CPUs
	CPUPressure  float64   `json:"cpu_pressure,omitempty"` // PSI some avg10 (Linux), 0..100
	MemUsed      int64     `json:"mem_used"`
	MemAvailable int64     `json:"mem_available"`
	MemPressure  float64   `json:"mem_pressure,omitempty"` // PSI some avg10 (Linux) / memorystatus level mapped to 0..100 (macOS)
	// MemPressureMeasured: MemPressure was read (0 is then "none", not
	// "unknown"). A scheduler that needs to know the host is not short of
	// memory takes an unmeasured pressure as unknown (SPEC §6.3, guard).
	MemPressureMeasured bool `json:"mem_pressure_measured,omitempty"`
	// MemPressureLevel is the host OS's own verdict on its memory pressure
	// where it gives one (macOS kern.memorystatus_vm_pressure_level):
	// MemLevelNormal, MemLevelWarn or MemLevelCritical; "" where it is not
	// read (Linux, an older node). A Mac at warn or critical is short of
	// memory (SPEC §6.3, guard (c)); at normal it vouches for a job in its
	// VM when what the VM holds is not measured (SPEC §6.3).
	MemPressureLevel string `json:"mem_pressure_level,omitempty"`
	SwapUsed         int64  `json:"swap_used"`
	SwapTotal        int64  `json:"swap_total"`
	// MemCompressed is memory the host holds compressed in RAM, as the
	// extra memory it needs to hold it uncompressed again: (pages stored in
	// the compressor − pages the compressor occupies) × page size (macOS).
	// nil: not measured, or a host that does not compress this way (Linux:
	// zswap and zram show as used swap).
	MemCompressed *int64  `json:"mem_compressed,omitempty"`
	IOPressure    float64 `json:"io_pressure,omitempty"` // PSI some avg10 (Linux)
	DiskFree      int64   `json:"disk_free"`
	GPUUtil       float64 `json:"gpu_util,omitempty"` // 0..1
	GPUMemUsed    int64   `json:"gpu_mem_used,omitempty"`
	NetRxBps      float64 `json:"net_rx_bps"`
	NetTxBps      float64 `json:"net_tx_bps"`
	// Per-runtime live availability (container runtime on macOS reflects the VM).
	Runtimes map[RuntimeKind]RuntimeMetrics `json:"runtimes,omitempty"`
}

type RuntimeMetrics struct {
	CPUBusy      float64 `json:"cpu_busy"`
	MemAvailable int64   `json:"mem_available"`
	// Inside is the node's reading of the runtime's own kernel, for a
	// runtime with memory of its own (Runtime.OwnMemory). nil: not measured
	// from inside (no good reading, or a node that does not take one); the
	// scheduler then keeps the host as the gate (SPEC §6.3, guard).
	Inside *RuntimeInside `json:"inside,omitempty"`
	// VMDisk is the host side of the runtime's VM disk where that is a file
	// on this machine (a Mac's lima/colima instance): the host volume under
	// it and how much more the file may grow, read at most every
	// RuntimeDiskEvery (SPEC §6.3). nil: not such a runtime, or not read.
	VMDisk *VMHostDisk `json:"vm_disk,omitempty"`
	// OthersBooked and OthersUsed are, for a runtime with memory of its own,
	// the containers in it that kran jobs created and left running (they
	// carry kran.created_by: a test database server left for later jobs):
	// Σ the most each held since it started, at most its memory limit, and
	// Σ what each holds now, page cache left out (an older node: as docker
	// stats shows them). Nobody books their memory, so the scheduler counts
	// the first, less OthersLent, as booked in the runtime and the rest of
	// it, beyond what they hold now, as memory they may still take (SPEC
	// §6.3). Containers no kran job created are not in it: their use is in
	// the runtime's live reading. Nor is one whose creator still runs on the
	// node: it is in that job's own reading and booked with it. 0: none, or
	// not read.
	OthersBooked int64 `json:"others_booked,omitempty"`
	OthersUsed   int64 `json:"others_used,omitempty"`
	// OthersLent is the part of OthersBooked the containers give back by
	// their recent use (SPEC §6.3, "a container at rest is booked by its
	// use"): Σ
	// OtherContainer.Lends less those Kept, which stay counted for servers
	// waking before a reading shows it. The scheduler books them at
	// OthersBooked - OthersLent where the node books by use and its runtime
	// is not short. 0 on a stale read, and from an older node.
	OthersLent int64 `json:"others_lent,omitempty"`
	// OthersLentMeasured is OthersLent where the room kept for the wakes is
	// only what this build measured the containers hold (SPEC §6.3, "a
	// container at rest on a short host"): a peak an older kran recorded
	// (OtherContainer.Measured) is not kept as truth. It is never below
	// OthersLent; the scheduler takes it only where the host reads short. 0:
	// none, or an older node.
	OthersLentMeasured int64 `json:"others_lent_measured,omitempty"`
	// OthersAgeS is the age in seconds of the read OthersUsed comes from,
	// set when it is stale (older than a fresh read; nothing is given back
	// then). Past the time the node keeps it, it is 0: not read. 0: fresh,
	// or an older node.
	OthersAgeS int64 `json:"others_age_s,omitempty"`
	// Others are those containers one by one, the largest count first:
	// what kran status shows, so a machine's owner sees why it lends less.
	Others []OtherContainer `json:"others,omitempty"`
}

// OtherContainer is one container a kran job created and left running in a
// runtime with memory of its own, as the node counts it
// (RuntimeMetrics.Others).
type OtherContainer struct {
	Name string `json:"name"`
	// Counted is the most it held since it started (or since the node first
	// read it, whichever is later), at most its memory limit.
	Counted int64 `json:"counted"`
	Used    int64 `json:"used,omitempty"` // what it holds now; 0: not read
	// Lends is what of Counted lies above its booking by its recent use,
	// Counted - Lends, while it rests (its creator gone, its readings
	// covering the node's window, none above its booking, SPEC §6.3).
	// 0: counted at its peak, also on a stale reading.
	Lends int64 `json:"lends,omitempty"`
	// Kept: its Lends stays counted after all, room for it to wake.
	Kept bool `json:"kept,omitempty"`
	// AgeS is the age in seconds of its last good reading, set when that is
	// stale. 0: fresh, or an older node.
	AgeS int64 `json:"age_s,omitempty"`
	// CreatedBy is the kran job that created it through kran's Docker proxy
	// (its kran.created_by label); "" for one created otherwise.
	CreatedBy string `json:"created_by,omitempty"`
	// Carried: Counted is a peak an older kran recorded (it counted page
	// cache); Measured is the most this build read it hold since (SPEC
	// §6.3). false: Counted is this build's own reading.
	Carried  bool  `json:"carried,omitempty"`
	Measured int64 `json:"measured,omitempty"`
}

// RuntimeInside is what a runtime's own kernel says about its memory
// (its /proc/meminfo), read by the node from inside the runtime.
type RuntimeInside struct {
	Time         time.Time `json:"time"`          // when it was read (the node's clock, like NodeMetrics.Time)
	MemTotal     int64     `json:"mem_total"`     // the kernel's total; the engine reports the same
	MemAvailable int64     `json:"mem_available"` // what a job can get, caches reclaimed
	// MemFree is memory nothing in the runtime holds, not even its caches:
	// the only part a job can take that the host may not have handed to the
	// runtime yet (SPEC §6.3).
	MemFree int64 `json:"mem_free"`
	// VMTouched is the host memory the runtime's VM has touched and holds,
	// resident or compressed or swapped out, each page once (macOS: the
	// footprint of the machine's one hypervisor process), read just before
	// the figures above; VMCompressed is the part of it the host holds
	// compressed or swapped out. A VM that never gives memory back holds
	// every page it touched, so a job in it can newly take from the host
	// only pages it never touched and pages the host compressed (SPEC
	// §6.3). 0: not read, and VMWhy says why.
	VMTouched    int64  `json:"vm_touched,omitempty"`
	VMCompressed int64  `json:"vm_compressed,omitempty"`
	VMWhy        string `json:"vm_why,omitempty"`
	// VMReturnsFree: the hypervisor tied to the runtime (above) takes back
	// the memory its guest frees (free page reporting: krunkit started with
	// --free-page-reporting, qemu with a virtio-balloon whose
	// free-page-reporting is on). Only then does reclaiming the guest's page
	// cache give the host memory back (SPEC §6.3, "returning a VM's
	// memory"); a Virtualization.framework VM keeps every page it touched.
	VMReturnsFree bool `json:"vm_returns_free,omitempty"`
	// FileCache is the guest kernel's file page cache (Active(file) +
	// Inactive(file): clean or dirty file pages, never shared memory) and
	// SwapTotal its swap; 0: none, or an older node.
	FileCache int64 `json:"file_cache,omitempty"`
	SwapTotal int64 `json:"swap_total,omitempty"`
	// DiskFree and DiskTotal are the runtime's own disk where kran's job
	// workspaces live (/kran/slots in the helper container: a VM's own disk,
	// not the host's), read at most every RuntimeDiskEvery; 0: not read. A
	// node whose runtime disk is below proto.DiskFloor takes no job in that
	// runtime (SPEC §6.3).
	DiskFree  int64 `json:"disk_free,omitempty"`
	DiskTotal int64 `json:"disk_total,omitempty"`
	// DiskReadAt is the time of the successful df, independent of the
	// memory sample. Cached figures retain the time of their original read.
	DiskReadAt time.Time `json:"disk_read_at,omitzero"`
}

// RuntimeDiskEvery is how often a node reads its runtime's own disk.
const RuntimeDiskEvery = 30 * time.Second

// VMHostDiskFloor is the free space kran keeps on the host volume that
// holds a VM's growable disk file (SPEC §6.3): below it that VM takes no
// new job and the reaper trims kran's own state (SPEC §6.2). The VM's
// guest floor (DiskFloor, 10-20 GiB) protects the jobs in the VM; this
// one protects the Mac around it: the appliance and the measurements it
// runs, and its owner, need room that a VM file growing into the last
// free gigabytes would take (2026-11-27, devmac: 46 GB free in the guest
// with 28 GB left on the Mac, falling 16 GB in 3.5 h). 30 GiB is about
// six hours of that fall, time for an owner to act.
const VMHostDiskFloor int64 = 30 << 30

// VMDiskGrowMin is the headroom (apparent size less allocated blocks)
// below which a VM disk file counts as fully allocated: it cannot take
// more from the host, so the host does not bound it.
const VMDiskGrowMin int64 = 1 << 30

// VMHostDisk is what the host says about a VM disk that is a file on it
// (RuntimeMetrics.VMDisk).
type VMHostDisk struct {
	Time time.Time `json:"time"` // when it was read (the node's clock)
	// Instance is the lima instance directory the files belong to; Files
	// the disk files found there (diffdisk, a colima data disk).
	Instance string   `json:"instance,omitempty"`
	Files    []string `json:"files"`
	// HostFree and HostTotal are the host volume holding the files
	// (statfs: free for an unprivileged user).
	HostFree  int64 `json:"host_free"`
	HostTotal int64 `json:"host_total"`
	// Apparent and Allocated are the files' sizes and the blocks they hold
	// on the host, summed.
	Apparent  int64 `json:"apparent"`
	Allocated int64 `json:"allocated"`
}

// Grow is how much more the files may still take from the host.
func (h *VMHostDisk) Grow() int64 {
	if h == nil {
		return 0
	}
	return max(0, h.Apparent-h.Allocated)
}

// Fresh reports whether the reading counts for a sample taken at: at most
// three RuntimeDiskEvery old.
func (h *VMHostDisk) Fresh(at time.Time) bool {
	if h == nil || h.Time.IsZero() || h.HostTotal <= 0 {
		return false
	}
	age := at.Sub(h.Time)
	return age <= 3*RuntimeDiskEvery && age >= -RuntimeInsideAhead
}

// Bounds reports whether the host bounds the VM's disk: its files can
// still grow by VMDiskGrowMin or more.
func (h *VMHostDisk) Bounds() bool { return h.Grow() >= VMDiskGrowMin }

// HostRoom is the host's free space a VM's jobs may still fill: HostFree
// less VMHostDiskFloor (negative below the floor).
func (h *VMHostDisk) HostRoom() int64 { return h.HostFree - VMHostDiskFloor }

// Short reports whether the host keeps less than VMHostDiskFloor free
// under a VM disk that can still grow.
func (h *VMHostDisk) Short() bool { return h.Bounds() && h.HostFree < VMHostDiskFloor }

// VMDiskRoom is the disk free for jobs in a runtime (SPEC §6.3): the
// guest's free space (guestFree, 0 = not read), and for a VM disk the host
// bounds (VMHostDisk.Bounds) the host's room less its floor when that is
// smaller. short: the guest is below its floor (guestShort) or the host
// below VMHostDiskFloor. byHost: the host's figure is the binding one.
// known: anything was read.
func VMDiskRoom(guestFree int64, guestShort bool, host *VMHostDisk) (free int64, short, byHost, known bool) {
	free, short, known = guestFree, guestShort, guestFree > 0
	if host == nil || !host.Bounds() {
		return free, short, false, known
	}
	room := max(0, host.HostRoom())
	if !known || room < free {
		free, byHost = room, true
	}
	return free, short || host.Short(), byHost, true
}

// VMHostTrim is what the reaper's last pass for a host short under a VM's
// disk did (SPEC §6.2), in its order: idle slots in the guest, then
// finished job dirs and blobs on the host.
type VMHostTrim struct {
	At             time.Time `json:"at"`
	HostFreeBefore int64     `json:"host_free_before"`
	HostFreeAfter  int64     `json:"host_free_after"`
	Slots          int       `json:"slots,omitempty"`       // idle workspace slots removed in the guest
	SlotsFreed     int64     `json:"slots_freed,omitempty"` // guest bytes they held (the guest's free space before and after)
	JobDirs        int       `json:"job_dirs,omitempty"`    // finished job dirs removed on the host
	JobDirsFreed   int64     `json:"job_dirs_freed,omitempty"`
	Blobs          int       `json:"blobs,omitempty"` // blobs removed on the host
	BlobsFreed     int64     `json:"blobs_freed,omitempty"`
	// ReturnedAt is when the VM last gave the blocks it no longer uses
	// back to the host, Returned what the host had more after it.
	Returned   int64     `json:"returned,omitempty"`
	ReturnedAt time.Time `json:"returned_at,omitzero"`
	// OffUntil: the passes are off until then
	// (runtime.container.host_trim_off_until); At is zero when none ran.
	OffUntil time.Time `json:"off_until,omitzero"`
}

// DiskShort reports whether the reading shows the runtime's own disk below
// kran's floor (proto.DiskFloor), and how much is free.
func (in *RuntimeInside) DiskShort() (free int64, short bool) {
	if in == nil || in.DiskTotal <= 0 {
		return 0, false
	}
	return in.DiskFree, in.DiskFree < DiskFloor(in.DiskTotal)
}

// VMNewToHost is the most a job in the runtime can newly take from the host
// when the node reads what the VM holds: the free memory inside it that the
// VM never touched (its memory less what it touched, plus margin for the
// guest kernel's own share that MemTotal leaves out, at most what is free),
// and what the host holds of the VM compressed or swapped out. ok is false
// without that reading.
func (in *RuntimeInside) VMNewToHost(margin int64) (grow int64, ok bool) {
	untouched, compressed, ok := in.VMNewToHostParts(margin)
	return untouched + compressed, ok
}

// VMNewToHostParts is VMNewToHost in its two kinds of page: the free memory
// inside the VM that it never touched, and what the host holds of the VM
// compressed or swapped out. The scheduler charges the first as a share of a
// job's memory (SPEC §6.3), the second in full.
func (in *RuntimeInside) VMNewToHostParts(margin int64) (untouched, compressed int64, ok bool) {
	if in == nil || in.VMTouched <= 0 {
		return 0, 0, false
	}
	untouched = min(max(0, in.MemTotal-in.VMTouched)+max(0, margin), max(0, in.MemFree))
	return untouched, max(0, in.VMCompressed), true
}

// The age rule of a RuntimeInside (SPEC §6.2). It is combined with the
// host figures of the sample that carries it, so its age is measured
// against that sample, on the node's own clock. The node reads every
// RuntimeInsideEvery, also when overloaded; a reading counts while it is
// at most RuntimeInsideFresh (three intervals: one failed read does not
// switch the rule) older than the sample, and at most RuntimeInsideAhead
// newer (a sample is stamped when it begins and may take that long to
// complete; anything further ahead is a clock that jumped).
const (
	RuntimeInsideEvery = 5 * time.Second
	RuntimeInsideFresh = 3 * RuntimeInsideEvery
	RuntimeInsideAhead = RuntimeInsideEvery
)

// Good reports whether the reading counts for metrics sampled at.
func (in *RuntimeInside) Good(at time.Time) bool {
	if in == nil || in.Time.IsZero() || in.MemTotal <= 0 {
		return false
	}
	age := at.Sub(in.Time)
	return age <= RuntimeInsideFresh && age >= -RuntimeInsideAhead
}

// RuntimeHeadroom is what a kernel's own system keeps of mem: 5 %, at
// least 512 MiB (SPEC §6.3). kran never books it, and a node whose
// available memory falls below it is in a squeeze.
func RuntimeHeadroom(mem int64) int64 { return max(512<<20, mem/20) }

// OwnMemory reports whether the runtime has memory of its own, apart
// from host's: it does not run on the host's kernel (SPEC §6.3). That is a
// container runtime whose engine reports another OS than the host's or
// another total memory than the host has: a Linux VM behind the engine,
// whatever the hypervisor. An engine on the host's own kernel reads the
// same total as the host does, to the byte.
func (rt Runtime) OwnMemory(host NodeInfo) bool {
	if rt.Kind != RuntimeContainer {
		return false
	}
	if rt.OS != host.OS {
		return true
	}
	return rt.Mem > 0 && host.MemTotal > 0 && rt.Mem != host.MemTotal
}

// Resources is an amount of CPU (cores, fractional) and memory (bytes).
type Resources struct {
	CPUs float64 `json:"cpus"`
	Mem  int64   `json:"mem"`
}

// NodeState is everything the UI and scheduler know about a node.
type NodeState struct {
	Info      NodeInfo    `json:"info"`
	Metrics   NodeMetrics `json:"metrics"`
	Status    NodeStatus  `json:"status"`
	Reason    string      `json:"reason,omitempty"`
	Self      bool        `json:"self"`      // this daemon's own node
	Link      LinkInfo    `json:"link"`      // zero for Self
	Capacity  Resources   `json:"capacity"`  // schedulable after reserve
	Reserve   Resources   `json:"reserve"`   // owner headroom
	Allocated Resources   `json:"allocated"` // Σ admitted kran jobs (what they were admitted with)
	Free      Resources   `json:"free"`      // what the scheduler would admit now (the host pool: a native job)
	// FreeByRuntime is what the scheduler would admit now for a job of a
	// runtime with memory of its own (Runtime.OwnMemory): the tightest of
	// that runtime's room and what the job costs the host (SPEC §6.3).
	// Runtimes that share the host pool are not listed: Free is theirs.
	FreeByRuntime map[RuntimeKind]Resources `json:"free_by_runtime,omitempty"`
	// RuntimeGuard says, in a few words, why a job in such a runtime must
	// also fit the host's free memory in full just now (SPEC §6.3, guard):
	// "not measured from inside", "the host is short of memory", …
	// Absent while the runtime's own room decides.
	RuntimeGuard map[RuntimeKind]string `json:"runtime_guard,omitempty"`
	// OthersCounted is what the scheduler counts now for the containers jobs
	// left running in a runtime with memory of its own
	// (RuntimeMetrics.OthersBooked, less OthersLent where it may). Absent:
	// none counted, or an older daemon.
	OthersCounted map[RuntimeKind]int64 `json:"others_counted,omitempty"`
	Running       int                   `json:"running"` // kran jobs running here
	Accepts       bool                  `json:"accepts"` // accept.enabled
	LastSeen      time.Time             `json:"last_seen,omitempty"`
	// config accept.max_jobs (0 = unlimited) so origins
	// respect a peer's job limit when placing.
	MaxJobs int `json:"max_jobs,omitempty"`
	// HoldInUse is what the jobs of the node's hold class booked there
	// (SPEC §6.12): the hold is held only beyond it. Absent: no hold, or
	// an older node.
	HoldInUse *Resources `json:"hold_in_use,omitempty"`
	// jobs other origins run on this node.
	Guests []JobRef `json:"guests,omitempty"`
	// IDs of the jobs counted in Allocated (from the node's own
	// scheduler snapshot). Lets an origin tell which of its placements a
	// peer's report already includes, so they are not counted twice.
	AllocatedJobs []string `json:"allocated_jobs,omitempty"`
	// DrainedBy and DrainedAt say who drained the machine for the whole
	// mesh and when (its own clock): its own name, the linked machine
	// that asked (`kran drain <it>` typed there), or "config" for
	// accept.start_drained. Empty while it takes jobs, and for a machine
	// drained only from the one that shows it (`kran drain --here`) or
	// running an older kran.
	DrainedBy string    `json:"drained_by,omitempty"`
	DrainedAt time.Time `json:"drained_at,omitempty"`
	// RuntimeChanged and LinkChanged: the last time this daemon saw one of
	// the node's runtimes become available or unavailable, or its link come
	// up or go down, and the sentence it logged for it ("nodes: <node>: ...").
	// Absent: nothing changed since this daemon started, or an older kran.
	RuntimeChanged *StateChange `json:"runtime_changed,omitempty"`
	LinkChanged    *StateChange `json:"link_changed,omitempty"`
	// Via names the linked machine this one is seen through (it is not
	// linked with the answering machine itself): its figures are that
	// machine's view, nothing is placed on it from here, and a drain or
	// resume of it goes through Via. Empty for directly linked machines.
	Via string `json:"via,omitempty"`
	// ViaStale means no relay returned a current report. Status stays
	// offline for older clients, but this machine's state is unknown.
	ViaStale bool `json:"via_stale,omitempty"`
	// HeldHere: the answering machine holds a drain of its own for this
	// one (`kran drain --here`, or a fallback "drained here only"). A
	// pointer, so a machine that does not say (older) reads as nil.
	HeldHere *bool `json:"held_here,omitempty"`
	// AcceptRule is what the machine takes from other machines (SPEC
	// §6.11); nil: everything (also every machine older than that).
	AcceptRule *AcceptRule `json:"accept_rule,omitempty"`
	// Slots: the node's workspace slots (SPEC §6.7); nil from a node that
	// does not report them (older: 4 per repository, not counted).
	Slots *SlotState `json:"slots,omitempty"`
	// FreeOutsideHold is Free without the room the machine holds back for
	// a class of jobs (SPEC §6.12): what any job outside that class may
	// use. nil when the machine holds nothing back.
	FreeOutsideHold *Resources `json:"free_outside_hold,omitempty"`
	// MeasuredBooking: the node books a flagged job at its measured
	// estimate capped by the flag, and derives the job's limits from the
	// flag (SPEC §6.6). false (older): a flagged job is placed and booked
	// there at its flag, as before, so its cap there never drops.
	MeasuredBooking bool `json:"measured_booking,omitempty"`
	// Lends says what the node lends to other jobs of what its running jobs
	// booked and do not use (SPEC §6.3): LendCPUs, LendMem. Empty: nothing
	// (also every node older than lending), and then no scheduler counts a
	// booking there below its ask.
	Lends []string `json:"lends,omitempty"`
	// MemByUse: where the node lends memory, it books every job that may
	// lend by what it has shown in this run, places only jobs that may be
	// started again on lent memory, and reports a borrower its lending
	// ended (Exit.Evicted) (SPEC §6.3). false (older): no scheduler of this
	// version lends memory there; it counts every job's memory at its ask.
	MemByUse bool `json:"mem_by_use,omitempty"`
	// BookedByAsk is the part of Booked that jobs book at their full ask
	// (in a warm-up without a learned need, without a fresh reading, using
	// its whole ask, while the node is short, or on a node that lends
	// nothing; a firm or hold-class job's CPUs); the rest follows their use or a learned need (SPEC
	// §6.3). nil from an older node.
	BookedByAsk *Resources `json:"booked_by_ask,omitempty"`
	// EvictedToday is how many jobs kran's memory lending ended on this
	// machine since its local midnight (Exit.Evicted; counted by the
	// machine, from its daemon's start): ends of kran's memory lending only.
	EvictedToday int `json:"evicted_today,omitempty"`
	// RuntimeOOMToday is how many jobs ended there since its local midnight
	// because the machine (or its VM) ran out of memory as a whole and its
	// kernel took them below their own caps (Exit.RuntimeOOM; from its
	// daemon's start): kept apart from EvictedToday and from hold ends
	// (HoldLoans.EvictedToday).
	RuntimeOOMToday int `json:"runtime_oom_today,omitempty"`
	// OwnCapToday is how many jobs ended there at their own memory cap
	// since its local midnight (Exit.OwnCap; from its daemon's start).
	OwnCapToday int `json:"own_cap_today,omitempty"`
	// HoldLoans: the jobs that run on the room this node holds for a
	// class, lent to them until a job of the class needs it, and whether it
	// lends now (SPEC §6.12, [accept.hold] lend_to_restartable). nil where
	// the node lends nothing of its hold (or is older).
	HoldLoans *HoldLoans `json:"hold_loans,omitempty"`
	// KnowsHoldLoans: this kran gives a hold's loans back for a job of the
	// class (SPEC §6.12). A node lends its hold only while every connected
	// linked machine says so.
	KnowsHoldLoans bool `json:"knows_hold_loans,omitempty"`
	// Booked is Σ the bookings of the jobs admitted here now: Allocated
	// (what they were admitted with) less what is lent. nil from a node that
	// does not say (older): then it is Allocated.
	Booked *Resources `json:"booked,omitempty"`
	// AskLimit is the most the jobs here may have asked for together
	// (accept.cpu_asks and mem_asks × Capacity, SPEC §6.3). nil: no such
	// bound (older; it lends nothing).
	AskLimit *Resources `json:"ask_limit,omitempty"`
	// CPULend says how the node books a lending job's CPUs by its use
	// (accept.cpu_lend_after and cpu_lend_window, SPEC §6.3), so every
	// scheduler books its jobs there by the node's own figures. nil from a
	// node that does not say (older): the rule before them, 2 minutes and
	// 5 minutes (CPULendOld).
	CPULend *CPULend `json:"cpu_lend,omitempty"`
	// IOGate is the node's own I/O-pressure gate (accept.io_pressure_max
	// and io_pressure_window, SPEC §6.3): while Above, the node takes no
	// new job. nil: no gate (off, or an older node: no limit).
	IOGate *IOGate `json:"io_gate,omitempty"`
	// InUse is what the kran jobs admitted here use now, as measured
	// (beside Allocated, what they were admitted with). nil from a node
	// that does not say (older).
	InUse *Resources `json:"in_use,omitempty"`
	// ReserveBy and ReserveAt say who set Reserve and when (`kran reserve`,
	// SPEC §6.13; its own clock): the machine's name, a linked machine,
	// or "a through c". Empty: the reserve is the machine's configuration.
	ReserveBy string    `json:"reserve_by,omitempty"`
	ReserveAt time.Time `json:"reserve_at,omitempty"`
	// OriginSpool: the output this machine keeps of the final jobs it
	// submitted, as its last spool pass counted it (SPEC §6.2); nil until
	// one ran, or from an older node. kran doctor reads it.
	OriginSpool *OriginSpoolStatus `json:"origin_spool,omitempty"`
	// LoopbackRefusal: how a closed port on the node's own loopback
	// answered its daemon's last probe (SPEC §6.14); nil until one ran, or
	// from an older node: unknown.
	LoopbackRefusal *LoopbackRefusal `json:"loopback_refusal,omitempty"`
	// RootlessEngine: whether a job of this node may start a rootless
	// container engine (SPEC §6.15): the daemon's probe of its class's
	// container, on a node whose owner opted in (the file accept-rootless-engine beside config.toml).
	// nil: not opted in, or an older node: it does not offer the need.
	RootlessEngine *RootlessEngine `json:"rootless_engine,omitempty"`
	// Unread names what the node has not read once since its daemon started
	// (SPEC §6.3, "the first reading"): UnreadHost, its host's memory, or
	// UnreadInside(kind), the kernel of a runtime with memory of its own
	// read from inside. Until each is read, the node answers busy to every
	// job it would judge by it. Absent: all read, or an older node.
	Unread []string `json:"unread,omitempty"`
}

// The host OS's memory pressure levels (NodeMetrics.MemPressureLevel).
const (
	MemLevelNormal   = "normal"
	MemLevelWarn     = "warn"
	MemLevelCritical = "critical"
)

// What a node lends (NodeState.Lends, accept.lend).
const (
	LendCPUs = "cpus"
	LendMem  = "mem"
)

// CPULend is how a node books a job's CPUs once they follow its use
// (NodeState.CPULend, SPEC §6.3): after AfterSeconds of fresh readings,
// min(ask, max(p × 1.5, p + 1)), p the most CPUs it used within the last
// WindowSeconds.
type CPULend struct {
	AfterSeconds  float64 `json:"after_s"`
	WindowSeconds float64 `json:"window_s"`
}

// CPULendOld is the rule of every node that does not say its figures
// (older): 2 minutes of readings, the peak of the last 5 minutes.
var CPULendOld = CPULend{AfterSeconds: 120, WindowSeconds: 300}

// The bounds of a node's CPU figures (accept.cpu_lend_after and
// cpu_lend_window): the config refuses a value outside them, and a figure
// received from a node is held within them (CPULend.Durations).
const (
	CPULendAfterMin  = 10 * time.Second
	CPULendAfterMax  = 10 * time.Minute
	CPULendWindowMin = 30 * time.Second
	CPULendWindowMax = 30 * time.Minute
)

// Durations are the figures a scheduler books a node's jobs by (SPEC §6.3):
// each one the node said, held within its bounds; CPULendOld's for a node
// that says none (c nil) and for a figure that is zero, negative or not a
// number, never "no warm-up".
func (c *CPULend) Durations() (after, window time.Duration) {
	fig := func(said, old float64, lo, hi time.Duration) time.Duration {
		if c == nil || !(said > 0) || math.IsInf(said, 0) {
			return time.Duration(old * float64(time.Second))
		}
		// Held within the bounds in seconds, before the conversion, so a
		// huge figure cannot overflow a Duration.
		return time.Duration(math.Min(math.Max(said, lo.Seconds()), hi.Seconds()) * float64(time.Second))
	}
	var a, w float64
	if c != nil {
		a, w = c.AfterSeconds, c.WindowSeconds
	}
	return fig(a, CPULendOld.AfterSeconds, CPULendAfterMin, CPULendAfterMax),
		fig(w, CPULendOld.WindowSeconds, CPULendWindowMin, CPULendWindowMax)
}

// LendsWhat reports whether lends holds what.
func LendsWhat(lends []string, what string) bool {
	for _, l := range lends {
		if l == what {
			return true
		}
	}
	return false
}

// ReserveRequest is the body of POST /api/v1/nodes/{name}/reserve (SPEC
// §6.13): what the named machine keeps free from kran's jobs. A nil field
// keeps that part as it is; Clear returns to the machine's configuration
// (and is given alone).
type ReserveRequest struct {
	CPUs  *float64 `json:"cpus,omitempty"`
	Mem   *int64   `json:"mem,omitempty"`
	Clear bool     `json:"clear,omitempty"`
}

// ReserveResult answers POST /api/v1/nodes/{name}/reserve (SPEC §6.13):
// the named machine's reserve afterwards. A call that could not change it
// is answered with HTTP 409 and an APIError that says why.
type ReserveResult struct {
	Node    string    `json:"node"`
	Reserve Resources `json:"reserve"`
	// By and At: who set it and when; empty when it is the configuration.
	By string    `json:"by,omitempty"`
	At time.Time `json:"at,omitempty"`
}

// DrainScope says where a drain or resume took effect.
type DrainScope string

const (
	// DrainMesh: the named machine drained or resumed itself, so every
	// machine linked with it sees it.
	DrainMesh DrainScope = "mesh"
	// DrainHere: only the machine that answered stops (or starts again)
	// sending new jobs to the named one (`kran drain --here`).
	DrainHere DrainScope = "here"
)

// DrainResult answers POST /api/v1/nodes/{name}/drain and /resume: the
// named machine's state afterwards, as far as the answering daemon
// knows it. A call whose outcome is not what was asked is answered with
// HTTP 409 and an APIError that says what the state is instead.
type DrainResult struct {
	Node string `json:"node"`
	// Draining: the named machine takes no new jobs from the answering
	// one (for any reason: it drained itself, or this machine holds it).
	Draining bool       `json:"draining"`
	Scope    DrainScope `json:"scope"`
	// Mesh: the named machine drains itself (every linked machine sees
	// it), with who asked and when.
	Mesh      bool      `json:"mesh"`
	DrainedBy string    `json:"drained_by,omitempty"`
	DrainedAt time.Time `json:"drained_at,omitempty"`
	// Here: the answering machine holds a drain of its own for it.
	Here bool `json:"here"`
	// Note is one sentence on what happened beyond the asked effect
	// (a fallback, what remains), "" when there is nothing to add.
	Note string `json:"note,omitempty"`
	// After a resume: linked machines that still hold the machine with a
	// drain of their own (HeldBy; the call then fails), and those that
	// could not say (Unknown: not answering, or older).
	HeldBy  []string `json:"held_by,omitempty"`
	Unknown []string `json:"unknown,omitempty"`
}

// StateChange is the last change of one kind (NodeState.RuntimeChanged,
// NodeState.LinkChanged) as the daemon saw it: when, and the sentence it
// logged (what changed, why, how long the state before had lasted).
type StateChange struct {
	At  time.Time `json:"at"`
	Why string    `json:"why"`
}

type LinkInfo struct {
	Address   string  `json:"address,omitempty"`   // address in use
	Direction string  `json:"direction,omitempty"` // both | outbound | inbound
	RTTMillis float64 `json:"rtt_ms,omitempty"`
	// BandwidthBps is the EWMA of measured upload throughput to this node.
	BandwidthBps float64 `json:"bandwidth_bps,omitempty"`
	Connected    bool    `json:"connected"`
	// the node's clock minus this node's, measured over the
	// link (midpoint of a request, fastest of several samples); the error is
	// at most ClockRTTMillis/2. ClockRTTMillis is 0 when not measured.
	ClockOffsetMillis float64 `json:"clock_offset_ms,omitempty"`
	ClockRTTMillis    float64 `json:"clock_rtt_ms,omitempty"`
	// DropsToday is how many times this node's session to that node was lost
	// since the local midnight (counted by this daemon, from its start): a
	// flaky link shows here, jobs reattach after each drop.
	DropsToday int `json:"drops_today,omitempty"`
}

// ---------------------------------------------------------------------------
// Jobs

type JobState string

const (
	JobQueued    JobState = "queued"
	JobSyncing   JobState = "syncing"
	JobSetup     JobState = "setup"
	JobRunning   JobState = "running"
	JobSucceeded JobState = "succeeded" // exit 0
	JobFailed    JobState = "failed"    // non-zero exit of the command
	JobCanceled  JobState = "canceled"
	JobInfraErr  JobState = "infra_error" // kran failed after the job started
	JobLost      JobState = "lost"        // lease expired; target lost contact
)

// Starting reports whether a job is between placement and its command's
// start (syncing, setup). A daemon restart is safest outside this window:
// queued and running jobs carry over a restart (they are restored and
// reattached), a starting one is settled with its target first.
func (s JobState) Starting() bool { return s == JobSyncing || s == JobSetup }

// Terminal reports whether no further transitions happen.
func (s JobState) Terminal() bool {
	switch s {
	case JobSucceeded, JobFailed, JobCanceled, JobInfraErr, JobLost:
		return true
	}
	return false
}

type Priority string

const (
	PriorityHigh   Priority = "high"
	PriorityNormal Priority = "normal"
	PriorityLow    Priority = "low"
)

type OwnerKind string

const (
	OwnerHuman  OwnerKind = "human"
	OwnerClaude OwnerKind = "claude"
	OwnerCodex  OwnerKind = "codex"
	OwnerAgent  OwnerKind = "agent" // other coding agent / IDE
	OwnerCI     OwnerKind = "ci"
)

type Owner struct {
	Kind OwnerKind `json:"kind"`
	ID   string    `json:"id"`   // stable within a session: session id or ancestor pid
	Name string    `json:"name"` // display name, e.g. "claude · acme-a1"
}

// OSPolicy controls where a job may run relative to the origin OS.
type OSPolicy string

const (
	OSSame OSPolicy = "same"
	OSAny  OSPolicy = "any"
)

// Placement preference from flags.
type Prefer string

const (
	PreferAuto   Prefer = "auto"
	PreferLocal  Prefer = "local"  // --local: origin only
	PreferRemote Prefer = "remote" // --remote: never origin; no fallback
)

type Requirements struct {
	CPUs   float64  `json:"cpus,omitempty"` // explicit --cpus (0 = estimate)
	Mem    int64    `json:"mem,omitempty"`  // explicit --mem (0 = estimate)
	GPU    bool     `json:"gpu,omitempty"`
	OS     OSPolicy `json:"os"`
	Node   string   `json:"node,omitempty"` // --node pin
	Prefer Prefer   `json:"prefer"`
	// OriginOnly is set by the CLI when the job cannot leave the origin
	// (cwd outside workspace, localhost references, rule); Reason explains.
	OriginOnly       bool   `json:"origin_only,omitempty"`
	OriginOnlyReason string `json:"origin_only_reason,omitempty"`
	// Toolchains required by the workspace, e.g. {"go":"1.25.10","node":"24"}.
	Toolchains map[string]string `json:"toolchains,omitempty"`
	// NoDocker keeps the Docker socket out of a container job (.kran.toml
	// docker = false, --no-docker). The socket is root-equivalent on
	// rootful Docker.
	NoDocker bool `json:"no_docker,omitempty"`
	// Tmpfs is the size in bytes of a container job's own exec tmpfs at
	// KRAN_TMPFS (kran run --tmpfs, a rule's tmpfs); 0 asks for none, nil
	// for the default: the lesser of 2 GiB and a quarter of the job's
	// memory cap (SPEC §6.8).
	Tmpfs *int64 `json:"tmpfs,omitempty"`
	// Firm: the job is booked at its --cpus/--mem (or a rule's) whatever
	// kran measured for it (kran run --firm, a rule's firm = true; SPEC
	// §6.6).
	Firm bool `json:"firm,omitempty"`
	// RerunEvicted: the job may be started again when kran's own memory
	// lending ends it ([submit] rerun_evicted, kran run --rerun-evicted;
	// SPEC §6.1 step 8, §6.3). Only such a job is placed on lent memory.
	RerunEvicted bool `json:"rerun_evicted,omitempty"`
	// HoldLoan: the origin placed the job in room the node holds for a
	// class it is not of, lent to it until a job of the class needs it
	// (SPEC §6.12). Only then does a node admit it there.
	HoldLoan bool `json:"hold_loan,omitempty"`
	// HoldEvicted: how often a node ended the job to give the room it holds
	// for a class to a job of that class. At MaxHoldEvictions the job is
	// placed in held room only on a final loan: while no job of the class
	// runs or waits there, and the class does not end it before the hold's
	// lend_max_run has passed since it was placed (HoldLoans.FinalOpen,
	// SPEC §6.12). Beyond MaxHoldEvictions (ended on a final loan) it is
	// not placed in held room again.
	HoldEvicted int `json:"hold_evicted,omitempty"`
	// HoldEvictedRan: the longest run, in seconds, of an attempt a node
	// ended for its class (its exit's wall time): a job whose ended
	// attempt ran lend_max_run or longer gets no final loan (SPEC §6.12).
	HoldEvictedRan float64 `json:"hold_evicted_ran,omitempty"`
	// UnderReserveOK: the kran run that sent the job runs one placed under
	// its machine's reserve in a scope of its own (LocalEnvelope.
	// UnderReserve, SPEC §6.3). An older kran run does not say so, and its
	// job is never placed there: it would run inside kran.slice, whose
	// limit keeps the whole reserve.
	UnderReserveOK bool `json:"under_reserve_ok,omitempty"`
	// Needs names what a machine must offer for the job to be placed
	// there (kran run --needs, the Need* constants; SPEC §6.3). Whether a
	// machine whose reading is not known counts as offering it is the
	// need's own rule (NeedLoopbackRefusal: yes; NeedRootlessEngine: no).
	// An older daemon ignores the field, so kran run sends it only to one
	// that lists the need's capability (NeedCapability).
	Needs []string `json:"needs,omitempty"`
}

// NeedLoopbackRefusal: a connect to a closed 127.0.0.1 port is refused at
// once there. The job is never placed on a machine whose reading is
// "hangs" (SPEC §6.14); any other reading, none yet and an older node's
// count as refusing.
const NeedLoopbackRefusal = "loopback-refusal"

// NeedRootlessEngine: the job may start a rootless container engine
// (podman) as its own user, in a container of a class of its own (SPEC
// §6.15). Only a machine whose reading is "ok" offers it: none yet, an
// older node, one whose owner did not opt in, "blocked" and "unknown" do
// not, and a job never runs on its origin's own machine (kran runs it
// there as the caller's process, not in its container).
const NeedRootlessEngine = "rootless-engine"

// KnownNeeds are the values kran run --needs takes.
var KnownNeeds = []string{NeedLoopbackRefusal, NeedRootlessEngine}

// NeedCapability is the capability a daemon lists when it places by need.
func NeedCapability(need string) string { return "needs." + need }

// Has reports whether the job needs need.
func (r Requirements) Has(need string) bool {
	for _, n := range r.Needs {
		if n == need {
			return true
		}
	}
	return false
}

// NeedsLoopbackRefusal reports whether the job may run only where a
// closed 127.0.0.1 port is refused.
func (r Requirements) NeedsLoopbackRefusal() bool { return r.Has(NeedLoopbackRefusal) }

// RefusesClosedPorts is the rule of NeedLoopbackRefusal for one reading:
// only "hangs" fails it; nil (not read yet, an older node) passes.
func (r *LoopbackRefusal) RefusesClosedPorts() bool { return r.Reading() != LoopbackHangs }

// A small job that may run only on its origin (--local, or origin-only)
// may start there under the owner's reserve (SPEC §6.3, "Small
// origin-only jobs under the reserve"): what the agent that sent it would
// otherwise run in its own shell. These are its bounds.
const (
	// SmallHereMem is the most memory such a job may ask for: a go test
	// of one package, a vitest of one file.
	SmallHereMem int64 = 2 << 30
	// SmallHereCPUs is the most CPUs it may ask for.
	SmallHereCPUs = 2.0
	// SmallHereCap is the most memory its own cap gives it, at most the
	// available memory less half the reserve at its start: twice the
	// largest ask, so that a few such jobs that outgrow their estimate
	// cannot take the reserve's other half together.
	SmallHereCap = 2 * SmallHereMem
)

// Restartable reports whether kran may end the job and start it again
// (its caller allows it, and it forwards no input a restart could not
// replay): what a loan of a hold's room needs (SPEC §6.12).
func (s JobSpec) Restartable() bool { return s.Req.RerunEvicted && !s.Stdin }

// MaxHoldEvictions: a job a node ended this often for the class it holds
// room for is not lent held room again while a job of the class runs or
// waits there; while none does, it may run there on a final loan, which
// the class does not end before lend_max_run has passed since it was
// placed (SPEC §6.12).
const MaxHoldEvictions = 2

// HoldLoans is NodeState.HoldLoans.
type HoldLoans struct {
	// Open: the node lends its held room now; Why says why not.
	Open bool   `json:"open"`
	Why  string `json:"why,omitempty"`
	// Jobs are the loans running (or starting) there.
	Jobs []HoldLoan `json:"jobs,omitempty"`
	// EvictedToday is how many loans the node ended for its class since
	// its local midnight (from its daemon's start).
	EvictedToday int `json:"evicted_today,omitempty"`
	// CountsUse: the node judges a job of its class with the memory its
	// loans use given back, on the host as well as in its VM (SPEC §6.12);
	// false: an older node, which gives back only their bookings there.
	CountsUse bool `json:"counts_use,omitempty"`
	// Beside: while a job of the class runs there, what a new loan may
	// still take of the held room (Room) and the room kept from loans for
	// one more job of the class (Kept, zero where its hold says
	// class_at_once = 1), SPEC §6.12. nil while no job of the class runs,
	// or from an older node.
	Beside *HoldBeside `json:"beside,omitempty"`
	// FinalOpen: the node takes, now, a job it ended MaxHoldEvictions
	// times for its class on a final loan of its held room, which the class
	// does not end before lend_max_run has passed since it was placed: it
	// lends (Open), no final loan runs there, no job of the class runs
	// there, waits in its own queue, or was refused there within the
	// hold's quiet time (SPEC §6.12). FinalWhy says why not; both empty: an
	// older node, which never takes such a job there.
	FinalOpen bool   `json:"final_open,omitempty"`
	FinalWhy  string `json:"final_why,omitempty"`
	// Final are the final loans running (or starting) there that the class
	// may not end yet: inside the held room like Jobs, but a job of the
	// class waits for them, each until Until (placed + lend_max_run), from
	// when it is listed in Jobs and the class may end it. Apart from Jobs,
	// so an older origin counts them as taken room, never as room its
	// class may have.
	Final []HoldLoan `json:"final,omitempty"`
}

// HoldBeside is what a node lends of its held room beside a running job
// of its class, and what it keeps for one more (SPEC §6.12).
type HoldBeside struct {
	Room        Resources `json:"room"`
	Kept        Resources `json:"kept"`
	ClassAtOnce int       `json:"class_at_once"`
}

// HoldLoan is one job on a node's held room: its ID there, its booking and
// ask, whether it runs in the node's VM, and since when it is being ended
// for the class (zero: it is not).
type HoldLoan struct {
	Job    string    `json:"job"`
	Booked Resources `json:"booked"`
	Asked  Resources `json:"asked"`
	VM     bool      `json:"vm,omitempty"`
	Ending time.Time `json:"ending,omitzero"`
	// Repo and Runtime say which workspace slots the loan holds there
	// (SPEC §6.7): a job of the class sees them as free too.
	Repo    string      `json:"repo,omitempty"`
	Runtime RuntimeKind `json:"runtime,omitempty"`
	// Used is the memory the loan uses now by the node's reading of it
	// (0: no reading, or an older node): what it gives back when it ends,
	// so a job of the class is judged with it free (SPEC §6.12).
	Used int64 `json:"used,omitempty"`
	// Until: for a final loan (HoldLoans.Final), from when the class may
	// end it (placed + lend_max_run): the most a job of the class waits
	// for it.
	Until time.Time `json:"until,omitzero"`
}

// LentTotal is what the loans booked together.
func (h *HoldLoans) LentTotal() Resources {
	var r Resources
	if h == nil {
		return r
	}
	for _, l := range h.Jobs {
		r.CPUs += l.Booked.CPUs
		r.Mem += l.Booked.Mem
	}
	return r
}

// RerunMarkStderr: a job started again marks the restart on stderr only
// (JobSpec.RerunMark); otherwise on both streams.
const RerunMarkStderr = "stderr"

// MayBorrow reports whether a job may be placed on memory other jobs lent
// (SPEC §6.3): its caller allows a restart, it forwards no input (which a
// restart could not replay), and it is not firm.
func (s JobSpec) MayBorrow() bool {
	return s.Req.RerunEvicted && !s.Stdin && !s.Req.Firm
}

// LimitsFor is what a job's limits (its memory cap, a container's --cpus)
// are derived from: its booking, or what the caller asked for where that
// is more. A job booked below its flag (SPEC §6.6: the flag caps what was
// measured) keeps the limits the flag gives, never lower than before.
func (r Requirements) LimitsFor(alloc Resources) Resources {
	return Resources{CPUs: math.Max(alloc.CPUs, r.CPUs), Mem: max(alloc.Mem, r.Mem)}
}

type Workspace struct {
	Root   string `json:"root"`    // absolute path on origin
	RepoID string `json:"repo_id"` // see SPEC §6.7
	Rel    string `json:"rel"`     // cwd relative to Root ("" = root); "../.." never
	Git    bool   `json:"git"`
	Branch string `json:"branch,omitempty"`
	Name   string `json:"name"` // display: worktree dir name
}

type TTY struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

// JobSpec is what the CLI submits.
type JobSpec struct {
	ID        string            `json:"id"` // assigned by the daemon if empty
	Argv      []string          `json:"argv"`
	Shell     string            `json:"shell,omitempty"` // --sh string; Argv then is [$SHELL,"-c",Shell]
	Cwd       string            `json:"cwd"`             // absolute on origin
	Workspace Workspace         `json:"workspace"`
	Env       map[string]string `json:"env"` // already filtered (SPEC §6.5)
	Req       Requirements      `json:"req"`
	TTY       *TTY              `json:"tty,omitempty"` // nil = not a terminal
	Stdin     bool              `json:"stdin"`         // forward stdin
	// RerunMark: where a restart after kran's lending ended the job is
	// marked in its output: "" both streams (a line on stdout too),
	// RerunMarkStderr only stderr (kran run --rerun-mark stderr, for a
	// stdout a program reads).
	RerunMark  string            `json:"rerun_mark,omitempty"`
	Owner      Owner             `json:"owner"`
	Priority   Priority          `json:"priority"`
	Labels     map[string]string `json:"labels,omitempty"`
	NoFallback bool              `json:"no_fallback,omitempty"`
	// Setup overrides auto-detected setup (from .kran.toml).
	Setup *SetupSpec `json:"setup,omitempty"`
	// Sync include/exclude from .kran.toml.
	SyncInclude []string  `json:"sync_include,omitempty"`
	SyncExclude []string  `json:"sync_exclude,omitempty"`
	SubmittedAt time.Time `json:"submitted_at"`
	ClientPID   int       `json:"client_pid"`
	// ClientReconnect is how long (seconds) this job's kran run redials a lost
	// daemon (proto.ClientReconnect; 0 = a kran run older than that, which
	// gives up after 20 s). A restart need not wait for a queued job whose
	// kran run outlasts it.
	ClientReconnect int `json:"client_reconnect_s,omitempty"`
	// OriginEnv describes the origin's user and tools so a container job
	// can match them (SPEC §6.8). Filled by the origin daemon.
	OriginEnv *OriginEnv `json:"origin_env,omitempty"`
}

// OriginEnv is what a container job needs to look like the origin.
type OriginEnv struct {
	User string `json:"user,omitempty"` // login name
	Home string `json:"home,omitempty"` // home directory
	TZ   string `json:"tz,omitempty"`   // IANA time zone, e.g. "Europe/Berlin"
	// Toolchains are the origin's native versions, e.g. {"go":"1.25.3",
	// "node":"24.8.0"}: the defaults for tools the workspace does not pin.
	Toolchains map[string]string `json:"toolchains,omitempty"`
}

type SetupSpec struct {
	Run string   `json:"run"`
	Key []string `json:"key"` // files whose content keys the setup
	// Always: run it before every job, not only when its key changed for
	// the slot: what it prepares lives outside the slot, in a cache shared
	// by the node's slots and trimmed by kran (Go's module cache, SPEC
	// §6.7). An older target ignores it.
	Always bool `json:"always,omitempty"`
}

// Estimate is the scheduler's expectation for a job.
type Estimate struct {
	CPUs     float64 `json:"cpus"`
	Mem      int64   `json:"mem"`
	Duration float64 `json:"duration_s"`
	Samples  int     `json:"samples"` // runs of this fingerprint behind it; 0 = none
	// Source is where cpu/mem came from: "learned" (this fingerprint's
	// runs), "repo:go-test" (runs of the family in this repo),
	// "family:go-test" (static default), "flag" or "rule".
	Source string `json:"source"`
	// DurationSource is where Duration came from ("learned",
	// "repo:go-test", "family:go-test"): flags and rules set only cpu/mem.
	DurationSource string `json:"duration_source,omitempty"`
	// RepoSamples counts the runs of the job's family in its repo that a
	// "repo:" estimate (or duration) is built from.
	RepoSamples int `json:"repo_samples,omitempty"`
	// LearnedMem is the memory this command is known to need, LearnedRuns
	// the runs it rests on: 3 or more of its own (largest peak, p90 from
	// 10, × 1.25), else 10 or more of its family in its repository (the
	// largest peak any of them had, × 1.25). 0: not known. A node that
	// lends memory books a job at it from admission and never lends below
	// it (SPEC §6.3).
	LearnedMem  int64 `json:"learned_mem,omitempty"`
	LearnedRuns int   `json:"learned_runs,omitempty"`
	// MemCurve is what runs of this command's curve family (its repo
	// family, the shape of its arguments, its CPU class) still used from
	// each age on (MemAgeEdges): entry i is p90 over the runs that lived
	// into age bucket i of the most memory each used from there to its
	// end, × 1.25. It ends at the first bucket fewer than 20 of the
	// family's last 24 runs reached; empty: not known, or the family is
	// careful after a lending end. Where memory is lent a job is booked at
	// the entry of its age, at least its own peak × 1.25, until a reading
	// shows more or it is older than the curve (SPEC §6.3).
	MemCurve []int64 `json:"mem_curve,omitempty"`
	// ResultOnly: the command is a check (tests, vet, type check, lint)
	// whose result is its output and exit code; it writes no file the
	// caller would need afterwards, so where it runs costs nothing but time.
	ResultOnly bool `json:"result_only,omitempty"`
	// Typical: the memory is its family's typical need (a command without
	// runs of its own, no --mem, SPEC §6.6): the origin places it only
	// where the runtime's free memory also holds its default cap floor.
	Typical bool `json:"typical,omitempty"`
}

type Usage struct {
	CPUSeconds float64 `json:"cpu_seconds"`
	// PeakMem is the most memory the job needed: without page cache the
	// kernel can take back (anonymous memory, shmem/tmpfs, kernel memory)
	// where the target sampled it so (SPEC §6.3, §6.6); an older target, or
	// a job too short for a sample, reports its reading with page cache.
	PeakMem int64 `json:"peak_mem"`
	// PeakMemCache is the most it held with page cache (memory.peak, or
	// `docker stats`'s figure) where PeakMem leaves the cache out; 0
	// otherwise. Evidence only: nothing is booked or learned from it.
	PeakMemCache int64 `json:"peak_mem_cache,omitempty"`
	// TmpfsPeak is the most the job's own tmpfs (KRAN_TMPFS) held at any
	// of kran's readings; 0 for a job without one or never read.
	TmpfsPeak int64 `json:"tmpfs_peak,omitempty"`
	// MemByAge is the most memory the job used in each age bucket
	// (MemAgeEdges), as its live readings count it (page cache the kernel
	// can take back left out where the runtime tells it apart): what the
	// family's use curve is learned from (Estimate.MemCurve). One entry per
	// bucket the job reached; empty from an older target.
	MemByAge    []int64 `json:"mem_by_age,omitempty"`
	WallSeconds float64 `json:"wall_seconds"`
	SyncBytes   int64   `json:"sync_bytes,omitempty"`
	SyncSeconds float64 `json:"sync_seconds,omitempty"`
	// ScanSeconds is the part of SyncSeconds the origin spent on its own
	// tree: waiting for a scan's turn and scanning.
	ScanSeconds  float64 `json:"scan_seconds,omitempty"`
	SetupSeconds float64 `json:"setup_seconds,omitempty"`
}

// Job is the daemon's view of a job (live and history).
type Job struct {
	Spec     JobSpec     `json:"spec"`
	State    JobState    `json:"state"`
	Node     string      `json:"node,omitempty"` // target node name once placed
	Runtime  RuntimeKind `json:"runtime,omitempty"`
	Local    bool        `json:"local"`    // ran on origin
	Fallback bool        `json:"fallback"` // ran locally after a remote failure
	// DiskShort: it failed while a disk it wrote to was full (Exit.DiskShort).
	DiskShort bool `json:"disk_short,omitempty"`
	// Reason is why the job waits (queued), what it is doing when that
	// says more (syncing, setup, reconnecting), and once it ended: why it
	// failed (infra error, memory cap, canceled) or else why it ran where
	// it ran (PlaceReason).
	Reason string `json:"reason,omitempty"`
	// Held: submitted while a restart of kran waits for the queue to drain;
	// it joins the queue after the restart (or when the wait ends) and does
	// not count as queued for that wait.
	Held bool `json:"held,omitempty"`
	// PlaceReason is the scheduler's rationale for the placement ("devmac:
	// 12 CPUs free, est. 1m vs 3m here"); set once placed, kept for good.
	PlaceReason string     `json:"place_reason,omitempty"`
	Estimate    Estimate   `json:"estimate"`
	Alloc       Resources  `json:"alloc"`
	Usage       Usage      `json:"usage"`
	Live        *Resources `json:"live,omitempty"` // current cpu/mem while running
	// Booked is what a running job is booked at now, below Alloc where it
	// lends (SPEC §6.3); absent: Alloc (or an older node).
	Booked      *Resources `json:"booked,omitempty"`
	ExitCode    *int       `json:"exit_code,omitempty"`
	Signal      string     `json:"signal,omitempty"`
	Fingerprint string     `json:"fingerprint"`
	QueuedAt    time.Time  `json:"queued_at"`
	StartedAt   time.Time  `json:"started_at,omitempty"`
	EndedAt     time.Time  `json:"ended_at,omitempty"`
	Origin      string     `json:"origin"` // origin node name
	QueuePos    int        `json:"queue_pos,omitempty"`
	// when the job was placed, when the user's
	// command started (same as StartedAt), and the last phase report
	// (sync/setup progress) while it is not running yet.
	PlacedAt  time.Time `json:"placed_at,omitempty"`
	RunningAt time.Time `json:"running_at,omitempty"`
	Phase     *Phase    `json:"phase,omitempty"`
	// Tree is the digest of the files the job was sent with
	// (Manifest.Digest); empty for a job that ran in its own working tree.
	// Two jobs with the same fingerprint and tree ran the same command on
	// the same files: evidence of how much work is repeated, nothing is
	// decided by it.
	Tree string `json:"tree,omitempty"`
	// Attempt counts the job's starts once kran's lending ended one and it
	// started again (SPEC §6.1 step 8): 0 or 1 is the first. Evicted says
	// why each earlier attempt ended. AttemptOutput is how much output the
	// earlier attempts wrote (the current attempt's output on its target
	// starts there).
	Attempt       int      `json:"attempt,omitempty"`
	Evicted       []string `json:"evicted,omitempty"`
	AttemptOutput int64    `json:"attempt_output,omitempty"`
	// EvictedBy is, for each entry of Evicted in its order, which of kran's
	// kinds of end it was (EndLending, EndHold, EndRuntimeOOM, EndPressure, …);
	// EndedBy the kind of the last attempt's end when kran ended it and did
	// not start it again. An older record has neither.
	EvictedBy []string `json:"evicted_by,omitempty"`
	EndedBy   string   `json:"ended_by,omitempty"`
	// WaitedSeconds is how long a queued job has waited so far, a finished
	// or placed one in all before it was placed; WaitFor names what it
	// waits for now, as a closed word (WaitMemory, WaitCPUs, WaitHold, ...;
	// "" when placed or unknown).
	WaitedSeconds float64 `json:"waited_s,omitempty"`
	WaitFor       string  `json:"wait_for,omitempty"`
}

// What a queued job waits for (Job.WaitFor): the bound that kept it from
// the machine it would come to first.
const (
	WaitMemory = "memory" // memory: the bookings, the live memory or the asks of its pool
	WaitCPUs   = "cpus"   // CPUs
	WaitHold   = "hold"   // room a machine holds back for a class of jobs (SPEC §6.12)
	WaitSlots  = "slots"  // workspace slots of its repository (SPEC §6.7)
	WaitNode   = "node"   // the machine it is pinned to is offline, drained or refuses it
	WaitTurn   = "turn"   // room exists; it is held for a job that goes before it, or waits for a better machine
	WaitOther  = "other"  // anything else (backoff after a failed start, a restart of kran)
)

// MaxEvictionRestarts is how often kran starts a job again that its own
// memory lending ended (SPEC §6.1 step 8).
const MaxEvictionRestarts = 2

// MaxLostRestarts is how often kran starts a job again that was lost after
// it had started (EndLost), on top of the starts after evictions.
const MaxLostRestarts = 2

// AttemptJobID is the ID a job's attempt n has on its target: the job's own
// for the first, "<id>-r<n>" for a restart, so a restart never meets the
// files, scope or container of an earlier attempt there.
func AttemptJobID(id string, attempt int) string {
	if attempt <= 1 {
		return id
	}
	suffix := "-r" + strconv.Itoa(attempt)
	if len(id)+len(suffix) > 64 {
		id = id[:64-len(suffix)]
	}
	return id + suffix
}

// ---------------------------------------------------------------------------
// State and events (local API, SSE)

type Stats struct {
	JobsToday        int `json:"jobs_today"`
	OffloadedToday   int `json:"offloaded_today"`
	FallbacksToday   int `json:"fallbacks_today"`
	FailedInfraToday int `json:"failed_infra_today"`
	// SavedSeconds estimates origin wall time avoided by offloading today.
	SavedSecondsToday float64            `json:"saved_seconds_today"`
	CPUSecondsByNode  map[string]float64 `json:"cpu_seconds_by_node"`
	// start of "today" (local midnight on the daemon).
	Since time.Time `json:"since"`
}

type State struct {
	Version VersionInfo `json:"version"`
	Self    string      `json:"self"` // this node's name
	Nodes   []NodeState `json:"nodes"`
	Jobs    []Job       `json:"jobs"`  // active jobs (queued..running) then most recent 100 finished
	Queue   []string    `json:"queue"` // job IDs in dispatch order
	Owners  []OwnerStat `json:"owners"`
	Stats   Stats       `json:"stats"`
	// MeshJobs are the running and waiting jobs of the other origins this
	// machine sees (the directly linked machines, and through them the
	// machines they link, marked Via), each as its origin shows it (SPEC
	// §6.10): shown only, never scheduled, canceled or changed from here.
	// Absent from an older kran.
	MeshJobs []MeshJob `json:"mesh_jobs,omitempty"`
	// MeshJobsMore: per origin, its active jobs its answer left out (over
	// MeshJobsMax).
	MeshJobsMore map[string]int `json:"mesh_jobs_more,omitempty"`
}

// MeshJob is a job of another origin as that origin showed it at SeenAt
// (Job.Origin names it). Stale: that origin has not answered since; it is
// shown so, with SeenAt, for MeshJobsKeep, then left out.
//
// Via names the linked machine its origin's jobs were seen through when
// this machine does not link the origin itself (SPEC §6.10, one hop, as
// with machines); empty when the origin answered directly.
type MeshJob struct {
	Job
	Stale  bool      `json:"stale,omitempty"`
	SeenAt time.Time `json:"seen_at"`
	Via    string    `json:"via,omitempty"`
}

// MeshJobsKeep is how long the jobs of an origin that stopped answering
// are still shown, as stale.
const MeshJobsKeep = time.Minute

// MeshJobsEvent (EventMeshJobs) is the whole list of other origins' jobs
// whenever it changes.
type MeshJobsEvent struct {
	Jobs []MeshJob      `json:"jobs"`
	More map[string]int `json:"more,omitempty"`
}

type OwnerStat struct {
	Owner   Owner `json:"owner"`
	Running int   `json:"running"`
	Queued  int   `json:"queued"`
}

type EventType string

const (
	EventState       EventType = "state"        // full State (first event, and after resync)
	EventNode        EventType = "node"         // NodeState
	EventNodeMetrics EventType = "node.metrics" // {name, metrics}
	EventJob         EventType = "job"          // Job
	EventQueue       EventType = "queue"        // {queue:[ids]}
	EventStats       EventType = "stats"        // Stats
	EventLog         EventType = "log"          // daemon notable log line {level,msg,time}
	EventMeshJobs    EventType = "mesh.jobs"    // MeshJobsEvent: other origins' jobs (SPEC §6.10)
)

type Event struct {
	Type EventType `json:"type"`
	Seq  uint64    `json:"seq"`
	Time time.Time `json:"time"`
	Data any       `json:"data"`
}

type NodeMetricsEvent struct {
	Name    string      `json:"name"`
	Metrics NodeMetrics `json:"metrics"`
}

type VersionInfo struct {
	Version   string `json:"version"`
	Commit    string `json:"commit"`
	BuildDate string `json:"build_date"`
	API       string `json:"api"`
	Protocol  string `json:"protocol"` // "1.0"
	// Capabilities names what a client may rely on beyond the API version
	// where an older daemon would ignore a new request field and do
	// something else (the Cap* constants). A daemon older than a capability
	// does not list it, so a client that needs it refuses instead of sending
	// the request.
	Capabilities []string `json:"capabilities,omitempty"`
}

// CapCancelIfQueued: the daemon honors CancelRequest.IfQueued (POST
// /api/v1/jobs/{id}/cancel). An older daemon ignores the field and cancels a
// running job, so `kran cancel --if-queued` never sends it without this.
const CapCancelIfQueued = "cancel.if_queued"

// Capabilities is what this build's daemon lists in VersionInfo.
func Capabilities() []string {
	return []string{CapCancelIfQueued, NeedCapability(NeedLoopbackRefusal), NeedCapability(NeedRootlessEngine)}
}

// HasCapability reports whether the daemon that sent v lists c.
func (v VersionInfo) HasCapability(c string) bool {
	for _, x := range v.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

// CancelRequest is the optional body of POST /api/v1/jobs/{id}/cancel.
type CancelRequest struct {
	// IfQueued cancels the job only while it has not been placed: the
	// daemon decides under the lock that places it (see CancelResult). Only
	// sent when set, and only to a daemon that lists CapCancelIfQueued.
	IfQueued bool `json:"if_queued,omitempty"`
}

// CancelResult answers a cancel with IfQueued set (HTTP 200; a cancel
// without it answers 204 as before).
type CancelResult struct {
	// Canceled: the job had not started and is canceled; nothing of it ran
	// anywhere. False: nothing was changed.
	Canceled bool `json:"canceled"`
	// State is the job's state when the daemon decided: queued when
	// Canceled; else the state it was in (syncing, setup, running or an end
	// state), or "placed" for a job a node has been chosen for that has not
	// reached syncing yet.
	State string `json:"state"`
}

// CancelStatePlaced is CancelResult.State of a job placed but not yet syncing.
const CancelStatePlaced = "placed"

// DaemonInfo says which process serves the local API, so
// `kran service` can tell a daemon its service manager runs from one started
// on demand that must hand over (GET /api/v1/daemon).
type DaemonInfo struct {
	PID int `json:"pid"`
	// Supervisor is the service manager that started it ("systemd",
	// "launchd"), "" when started on demand or by hand.
	Supervisor string    `json:"supervisor,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

// APIError is the JSON body of every non-2xx API response.
type APIError struct {
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"` // what to do next
	// RunLocally (run sessions, FrameError): nothing of the job ran or
	// can still run anywhere, so kran run may run it itself. After a
	// remote decision kran run falls back only on such an error.
	RunLocally bool `json:"run_locally,omitempty"`
}

// QueueEvent is the Data of an EventQueue event.
// typed payload so the client, TUI and UI decode the same shape.
type QueueEvent struct {
	Queue []string `json:"queue"`
}

// LogEvent is the Data of an EventLog event.
// typed payload for notable daemon log lines.
type LogEvent struct {
	Level string    `json:"level"` // "info" | "warn" | "error"
	Msg   string    `json:"msg"`
	Time  time.Time `json:"time"`
	Node  string    `json:"node,omitempty"`
	JobID string    `json:"job_id,omitempty"`
}

// OutputChunk is one message of the followed job log (GET
// /api/v1/jobs/{id}/log?follow=1, unnamed SSE messages).
// binary-safe log streaming for the CLI and the UI.
type OutputChunk struct {
	Offset int64  `json:"offset"`           // payload offset after this chunk
	Data   string `json:"data"`             // the bytes as UTF-8 text (never splits a character)
	Stream string `json:"stream,omitempty"` // "stdout" | "stderr"
	B64    string `json:"b64,omitempty"`    // the same bytes, base64 (exact, for non-UTF-8 output)
}

// JobRef is a job another origin runs on a node (NodeState.Guests).
// show jobs from other machines.
type JobRef struct {
	ID     string     `json:"id"`
	Origin string     `json:"origin"`
	Owner  Owner      `json:"owner"`
	Argv   []string   `json:"argv,omitempty"`
	Alloc  Resources  `json:"alloc"`
	Live   *Resources `json:"live,omitempty"`
}

// The kinds of end kran itself makes (Job.EvictedBy, EndedBy; SPEC §6.1
// step 8): its memory lending ended a borrower (EndLending), a node gave
// the room it holds for a class to a job of the class (EndHold), or the
// machine or its VM ran out of memory as a whole and its kernel took the
// job below its own cap (EndRuntimeOOM).
const (
	EndLending    = "lending"
	EndHold       = "hold"
	EndRuntimeOOM = "runtime_oom"
	// EndPressure: a node in a memory squeeze ended the job, the youngest
	// low-priority one there that may be started again, before its kernel
	// had to end anything (SPEC §6.3).
	EndPressure = "pressure"
	// EndLost: a job that had started was lost for good (its node did not
	// come back within the lease or hand-over, or no longer knew it), and
	// kran started it again or, where its caller did not allow that, ended
	// it (SPEC §6.1 step 8).
	EndLost = "lost"
	// EndOwnCap is no end of kran's: the job hit its own memory cap
	// (Exit.OwnCap). It is recorded beside them (Job.EndedBy) so that the
	// three are never mixed with it.
	EndOwnCap = "own_cap"
)

// MemAgeEdges are the ends of the age buckets a job's memory use is kept in
// (Usage.MemByAge, Estimate.MemCurve): the age is the time since the job's
// first reading; the last bucket has no end. Doubling buckets: a curve
// says most where jobs change most, early.
var MemAgeEdges = []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute,
	4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, 64 * time.Minute}

// MemAgeBucket is the bucket of age (0 … len(MemAgeEdges)).
func MemAgeBucket(age time.Duration) int {
	for i, e := range MemAgeEdges {
		if age < e {
			return i
		}
	}
	return len(MemAgeEdges)
}

// MemCurveAt is the curve's entry for a job of age; false past its last
// entry (an age too few runs lived to: the curve says nothing there) and
// for an empty curve.
func MemCurveAt(curve []int64, age time.Duration) (int64, bool) {
	if b := MemAgeBucket(age); b < len(curve) {
		return curve[b], true
	}
	return 0, false
}

// IOGate says whether a node's I/O pressure (PSI some avg10) has stayed
// above its limit for the whole window, as the node itself judged from its
// own samples, so every origin sees one answer. Jobs already running are
// never touched by it; it only stops new ones (SPEC §6.3).
type IOGate struct {
	Max           float64 `json:"max"`            // percent; the node's accept.io_pressure_max
	WindowSeconds int     `json:"window_seconds"` // how long it must stay above Max
	Pressure      float64 `json:"pressure"`       // the latest reading
	Above         bool    `json:"above"`          // above Max for the whole window: no new job
}
