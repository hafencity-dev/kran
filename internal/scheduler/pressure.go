package scheduler

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Contention beyond free CPUs: a node whose memory is thrashing or whose
// disks are saturated runs every job slower, even with cores idle (load 40
// on 20 cores at 30% CPU busy is tasks waiting on reclaim and swap-in).
// The placement score multiplies a job's expected run time on a node by
// slowdown = 1 / (1 - stall), where stall is the share of time a new job
// is expected to wait, combined from independent sources:
// stall = 1 - Π(1 - s_i).
//
// Linux reports PSI "some" avg10 (share of time at least one task was
// stalled). Memory stalls hit any job that allocates, so memory "some"
// counts fully; I/O "some" counts half: with one busy disk, "some task
// waited" overstates what a new job waits. A full swap while memory is
// tight means every new allocation forces reclaim. macOS has no PSI: CPU
// contention comes from the run queue (load per core), memory from the
// kernel's memory status level.
//
// CPU contention counts for what it was measured to cost. A job's usual
// time already holds the load its machine usually has, and a run queue
// counts threads, not stalls (a Linux VM's among them). On a recorded week
// (35,000 runs against the same command's usual time on the same machine)
// jobs on Macs with 1.5 to 2 threads per core ran 1.03 times as long, with
// 2 to 2.5 1.09, 2.5 to 3 1.16, 3 to 4 1.34; on Linux at a CPU "some" under
// 75 % 1.03, above it 1.12. Until 2026-12-22 the run queue counted as if
// jobs got one core's share of it (2.5 threads: 2.5 times as long) and CPU
// "some" at half: three of four placements on the MacBooks were scored two
// to three times too slow, and jobs went to slower machines instead.
const (
	psiCPUWeight = 0.1
	// queueCost is what a run queue costs: 1 + queueCost × (threads per
	// core - 1)².
	queueCost    = 0.05
	psiMemWeight = 1.0
	psiIOWeight  = 0.5
	// Swap at least swapFullShare used while memory is tight (memory
	// PSI ≥ 10 or under 10% available) adds swapFullStall.
	swapFullShare = 0.9
	swapFullStall = 0.2
	// macOS memory status: pressure (100 - memorystatus_level) above
	// macMemFloor counts, scaled to at most macMemStall.
	macMemFloor = 75.0
	macMemStall = 0.6
	// maxStall caps the slowdown at 5x: beyond that the metrics say little
	// more than "very slow".
	maxStall = 0.8
	// slowNote is the slowdown from which reasons mention it.
	slowNote = 1.2
)

// pressure is a node's (or VM's) contention and what causes it.
type pressure struct {
	slow   float64  // ≥ 1, multiplies run time
	causes []string // e.g. "memory pressure 40%", "full swap"
}

func noPressure() pressure { return pressure{slow: 1} }

// hostPressure derives the slowdown from a node's live metrics.
func hostPressure(m proto.NodeMetrics, info proto.NodeInfo) pressure {
	if m.Time.IsZero() {
		return noPressure()
	}
	var b stallBuilder
	psi := m.CPUPressure > 0 || m.MemPressure > 0 || m.IOPressure > 0
	switch {
	case info.OS == "linux" && psi:
		b.add(psiCPUWeight*m.CPUPressure/100, "CPU pressure", m.CPUPressure)
		b.add(psiMemWeight*m.MemPressure/100, "memory pressure", m.MemPressure)
		b.add(psiIOWeight*m.IOPressure/100, "I/O pressure", m.IOPressure)
	case info.OS == "darwin":
		b.addLoad(m.Load1, info.CPUs)
		if m.MemPressure > macMemFloor {
			b.add(macMemStall*(m.MemPressure-macMemFloor)/(100-macMemFloor), "memory pressure", m.MemPressure)
		}
	default:
		// No PSI (old kernel, other OS): the run queue is all there is.
		b.addLoad(m.Load1, info.CPUs)
	}
	// macOS grows swap on demand, so a "full" swap says nothing there.
	if info.OS != "darwin" && m.SwapTotal > 0 && float64(m.SwapUsed) >= swapFullShare*float64(m.SwapTotal) {
		tight := m.MemPressure >= 10 || (info.MemTotal > 0 && m.MemAvailable < info.MemTotal/10)
		if tight {
			b.add(swapFullStall, "full swap", 0)
		}
	}
	return b.result()
}

// Memory pressure from which a host counts as short of memory: Linux PSI
// "some" avg10 in percent, as for a full swap above.
const shortMemPSI = 10.0

// hostShortOfMemory reports whether the host is taking memory from its
// processes right now, or has no buffer left: its memory pressure is at the
// level the score counts, under a tenth of its memory is available, or its
// available memory is below the owner's reserve. A VM's memory is among
// what a host takes back first, so a job that touches it then costs the
// host real memory although the VM holds it already; and the reserve is
// what absorbs everything kran does not measure, so below it nothing does
// (SPEC §6.3, guard).
func hostShortOfMemory(m proto.NodeMetrics, info proto.NodeInfo, reserve int64) bool {
	if m.Time.IsZero() {
		return false
	}
	switch info.OS {
	case "darwin":
		// macOS's own verdict counts too: at warn or critical it is short
		// (SPEC §6.3, guard (c)), whatever its memorystatus level reads.
		if m.MemPressure > macMemFloor || m.MemPressureLevel == proto.MemLevelWarn || m.MemPressureLevel == proto.MemLevelCritical {
			return true
		}
	default:
		if m.MemPressure >= shortMemPSI {
			return true
		}
	}
	if m.MemAvailable < reserve {
		return true
	}
	return info.MemTotal > 0 && m.MemAvailable < info.MemTotal/10
}

// HostShortOfMemory is hostShortOfMemory for the node's own use: a Mac
// gives its VM's page cache back while its host is short (SPEC §6.3,
// "returning a VM's memory"), by the same test that binds the VM's jobs to
// the host's live memory.
func HostShortOfMemory(m proto.NodeMetrics, info proto.NodeInfo, reserve int64) bool {
	return hostShortOfMemory(m, info, reserve)
}

// vmPressure is the contention a job in the node's Linux VM sees: the
// host's (the VM's cores, memory and disk are the host's) plus the VM's
// own CPU saturation.
func vmPressure(host pressure, busy float64) pressure {
	b := stallBuilder{stall: stallOf(host.slow), causes: append([]string(nil), host.causes...)}
	if busy > 0.95 {
		// The VM reports its busy share only; a saturated VM queues jobs.
		b.add(0.25*(busy-0.95)/0.05, "a busy Linux VM", 0)
	}
	return b.result()
}

type stallBuilder struct {
	stall  float64
	causes []string
}

func (b *stallBuilder) add(s float64, cause string, pct float64) {
	if s <= 0.02 {
		return
	}
	s = math.Min(s, maxStall)
	b.stall = 1 - (1-b.stall)*(1-s)
	if s >= 0.05 {
		if pct > 0 {
			cause += " " + fmtNum(math.Round(pct)) + "%"
		}
		b.causes = append(b.causes, cause)
	}
}

// addLoad counts run-queue oversubscription: with load L on n cores a
// CPU-bound job gets n/L of a core.
func (b *stallBuilder) addLoad(load float64, cpus int) {
	if cpus <= 0 || load <= float64(cpus) {
		return
	}
	over := load/float64(cpus) - 1
	b.add(1-1/(1+queueCost*over*over), "load "+fmtNum(math.Round(load*10)/10)+" on "+fmtNum(float64(cpus))+" cores", 0)
}

func (b *stallBuilder) result() pressure {
	s := math.Min(b.stall, maxStall)
	return pressure{slow: 1 / (1 - s), causes: b.causes}
}

// loadContention returns a smooth convex slowdown multiplier (>= 1) from
// effective CPU utilization u = (measured_busy_cores + pending_cpu) / total_cpus.
// Flat 1.0 up to 0.55 (light load uses near-tie spread without distorting
// completion estimates); convex quadratic knees at 0.55 and 0.85 push spillover
// smoothly as machines approach real saturation.
func loadContention(u float64) float64 {
	if u <= 0.55 {
		return 1.0
	}
	over55 := u - 0.55
	pen := 1.0 + 1.5*over55*over55
	if u > 0.85 {
		over85 := u - 0.85
		pen += 3.0 * over85 * over85
	}
	return math.Min(pen, 5.0)
}

// cpuRampWindow is how long a newly placed job's unmaterialized startup CPU
// demand is damped into effective utilization while waiting for live readings
// to reflect its steady-state CPU consumption.
const cpuRampWindow = 20 * time.Second

func stallOf(slow float64) float64 {
	if slow <= 1 {
		return 0
	}
	return 1 - 1/slow
}

// note is a reason fragment like "slowed ~2.6x by memory pressure 40%, full
// swap", or "" when the slowdown is small.
func (p pressure) note() string {
	if p.slow < slowNote {
		return ""
	}
	n := "slowed ~" + fmtNum(math.Round(p.slow*10)/10) + "x"
	if len(p.causes) > 0 {
		n += " by " + strings.Join(p.causes, ", ")
	}
	return n
}

// runtimeDisk is the disk free for the jobs of the node's runtime of kind
// (SPEC §6.3): a disk of its own (a Mac's Linux VM: RuntimeInside.DiskTotal
// from a good reading) is short below kran's floor, and a VM disk file
// whose host keeps less than proto.VMHostDiskFloor (RuntimeMetrics.VMDisk,
// a fresh reading) is short too.
func runtimeDisk(st proto.NodeState, kind proto.RuntimeKind) diskBound {
	m := st.Metrics
	if m.Time.IsZero() {
		return diskBound{}
	}
	rm := m.Runtimes[kind]
	var guestFree int64
	var guestShort bool
	if in := rm.Inside; in.Good(m.Time) {
		guestFree, guestShort = in.DiskShort()
	}
	host := rm.VMDisk
	if !host.Fresh(m.Time) {
		host = nil
	}
	free, short, byHost, _ := proto.VMDiskRoom(guestFree, guestShort, host)
	return diskBound{free: free, short: short, byHost: byHost, host: host}
}

// diskBound is the disk free for a runtime's jobs and what binds it.
type diskBound struct {
	free   int64
	short  bool
	byHost bool // the host's free space under the VM's disk file binds it
	host   *proto.VMHostDisk
}

// runtimeDiskReason says why the runtime's disk takes no job: "its Linux
// VM's disk almost full (3.0 GiB free)", or, bound by the host, "its Linux
// VM's disk is bound by the Mac: 25.0 GiB free there, below the 30.0 GiB
// kran keeps". The disk's largest holders follow where the node read them:
// "its Linux VM's disk almost full (9.7 GiB free; the largest holders:
// Docker images 38.4 GiB (10), kran-cache 24.7 GiB, Docker build cache
// 21.3 GiB)".
func runtimeDiskReason(st proto.NodeState, rt proto.Runtime, b diskBound) string {
	if b.host != nil && b.host.Short() {
		return fmt.Sprintf("%s is bound by %s: %s free there, below the %s kran keeps",
			runtimeDiskWords(st, rt), hostWords(st), fmtBytes(b.host.HostFree), fmtBytes(proto.VMHostDiskFloor))
	}
	r := fmt.Sprintf("%s almost full (%s free", runtimeDiskWords(st, rt), fmtBytes(b.free))
	if w := proto.DiskHoldersWords(rt.DiskHolders, fmtBytes); w != "" {
		// What the node sees on the disk, so the one who reads the reason
		// knows what to remove (SPEC §6.2); names and sizes only.
		r += "; the largest holders: " + w
	}
	return r + ")"
}

// hostWords names the machine around a VM: "the Mac" on macOS.
func hostWords(st proto.NodeState) string {
	if st.Info.OS == "darwin" {
		return "the Mac"
	}
	return "the host"
}

// runtimeDiskWords names the runtime's own disk: "its Linux VM's disk", or
// "its Docker disk" for an engine on the host's kernel.
func runtimeDiskWords(st proto.NodeState, rt proto.Runtime) string {
	if rt.OwnMemory(st.Info) {
		return "its Linux VM's disk"
	}
	return "its Docker disk"
}
