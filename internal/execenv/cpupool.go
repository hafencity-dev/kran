package execenv

import (
	"math"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// A job's CPUs (SPEC §6.8, accept.cpu_cap). An ask is an estimate that
// places a job and weighs it against other jobs, never a cap: with "pool"
// (switched on per machine; "ask" is this version's default) a container
// job may use every CPU kran may use on the
// machine, the machine's CPUs less its reserve, and under contention the
// kernel divides them by weights in proportion to the jobs' asks. The
// machine's own room is kept by one cpuset that every job container shares
// (the highest-numbered CPUs; the reserve keeps the lowest), so all of
// kran's jobs together never run on more CPUs than kran may use, whatever
// each of them asked; a quota of the pool's size beside it never throttles
// and tells quota readers what the job may use. With "ask" a job is capped
// at its ask (`--cpus`), as before. When the CPUs a container may use are
// not known, a job falls back to "ask": never unbounded over the reserve.

// The cgroup v2 cpu.weight of one asked CPU: 100 (a container's default
// weight) for a job that is not niced, a quarter for a niced one
// (accept.nice), the factor the flat --cpu-shares 256 of "ask" mode meant
// against Docker's default 1024. cpu.weight runs from 1 to 10000, so
// weights stay in proportion to the ask up to 100 asked CPUs (400 niced);
// a larger ask weighs as much as that. An ask under one CPU, or none, weighs
// one CPU, so a tiny ask never starves.
const (
	cpuWeightUnit      = 100
	cpuWeightUnitNiced = 25
	cpuWeightMax       = 10000
	cpuShareMin        = 2      // Docker's and the kernel's lowest
	cpuShareMax        = 262144 // Docker's highest (cgroup v1 cpu.shares)
)

// cpuConv is how the node's container runtime turns Docker's --cpu-shares
// into the kernel's weight. runc and crun have two conversions for cgroup
// v2: the old linear one (shares 256 → weight 10) and the newer one that
// maps Docker's default 1024 to cgroup v2's default 100 (256 → 35, measured
// on every node of the fleet on 2026-11-30, runc 1.3). Neither keeps the
// weights in proportion to the shares, so kran picks the shares by the
// inverse of the node's conversion, read back once per daemon from the
// access check's container (access.go). cgroup v1 weighs by the shares
// themselves.
type cpuConv int

const (
	cpuConvUnknown  cpuConv = iota // not read: the newer conversion is assumed
	cpuConvV2                      // cgroup v2, 1024 → 100 (runc ≥ 1.3, crun ≥ 1.23)
	cpuConvV2Linear                // cgroup v2, 1 + (s−2)·9999/262142
	cpuConvV1                      // cgroup v1: the weight is the shares
)

// cpuWeightOf is the weight the kernel gets for shares under conv.
func cpuWeightOf(shares int, conv cpuConv) int {
	s := min(max(shares, cpuShareMin), cpuShareMax)
	switch conv {
	case cpuConvV1:
		return s
	case cpuConvV2Linear:
		return 1 + (s-2)*9999/262142
	}
	if s <= 2 {
		return 1
	}
	if s >= cpuShareMax {
		return cpuWeightMax
	}
	l := math.Log2(float64(s))
	return int(math.Ceil(math.Pow(10, (l*l+125*l)/612.0-7.0/34.0)))
}

// cpuConvOf reads the access check's answer: the cpu.weight a container
// started with --cpu-shares 256 got ("v1:<shares>" on cgroup v1).
func cpuConvOf(answer string) cpuConv {
	if strings.HasPrefix(answer, "v1:") {
		return cpuConvV1
	}
	w, err := strconv.Atoi(strings.TrimSpace(answer))
	switch {
	case err != nil:
		return cpuConvUnknown
	case w == cpuWeightOf(256, cpuConvV2):
		return cpuConvV2
	case w == cpuWeightOf(256, cpuConvV2Linear):
		return cpuConvV2Linear
	}
	return cpuConvUnknown
}

// cpuWeightFor is the weight a job asked for ask CPUs should get.
func cpuWeightFor(ask float64, niced bool) int {
	if math.IsNaN(ask) || ask < 1 {
		ask = 1
	}
	unit := float64(cpuWeightUnit)
	if niced {
		unit = cpuWeightUnitNiced
	}
	return int(math.Min(cpuWeightMax, math.Round(ask*unit)))
}

// cpuShares is a job container's --cpu-shares: the fewest shares whose
// weight under conv reaches the job's weight (cpuWeightFor), so the
// resulting weights stay in proportion to the asks.
func cpuShares(ask float64, niced bool, conv cpuConv) int {
	w := cpuWeightFor(ask, niced)
	if conv == cpuConvV1 {
		return min(max(int(math.Round(float64(w)*1024/cpuWeightUnit)), cpuShareMin), cpuShareMax)
	}
	lo, hi := cpuShareMin, cpuShareMax
	for lo < hi {
		mid := (lo + hi) / 2
		if cpuWeightOf(mid, conv) >= w {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// cpuPool is the set of CPUs every job container shares on this machine.
type cpuPool struct {
	// Set is the --cpuset-cpus value ("" = no cpuset needed: every CPU a
	// container may use is kran's to use, as in a Mac's Docker VM no larger
	// than the host less its reserve).
	Set string
	// N is how many CPUs kran may use in the runtime.
	N int
}

// poolFor computes the pool: kran may use the CPUs a container may use
// less the machine's reserve, rounded up to whole CPUs (a reserve of 2.5
// keeps 3), at least one. ids are the CPUs a container may run on (the
// access check reads them); hostCPUs the machine's own CPUs, which differ
// in a VM (a Mac's Docker VM, whose fixed size already bounds kran's jobs:
// a VM of 12 CPUs on a host of 14 with a reserve of 1 needs no cpuset).
// The reserve keeps the lowest-numbered CPUs (CPU 0 takes most interrupts
// and the owner's interactive work), kran the highest. ok is false when
// the CPUs are not known.
func poolFor(ids []int, hostCPUs int, reserve float64) (p cpuPool, ok bool) {
	n := len(ids)
	if n == 0 {
		return cpuPool{}, false
	}
	if hostCPUs <= 0 {
		hostCPUs = n
	}
	keep := int(math.Ceil(math.Max(0, reserve) - 1e-9))
	may := min(n, max(1, hostCPUs-keep))
	if may >= n {
		return cpuPool{N: n}, true
	}
	sorted := append([]int(nil), ids...)
	sort.Ints(sorted)
	return cpuPool{Set: cpuList(sorted[n-may:]), N: may}, true
}

// cpuList formats sorted CPU ids as a cpuset list ("4-15", "2,4-7").
func cpuList(ids []int) string {
	var b strings.Builder
	for i := 0; i < len(ids); {
		j := i
		for j+1 < len(ids) && ids[j+1] == ids[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(ids[i]))
		if j > i {
			b.WriteByte('-')
			b.WriteString(strconv.Itoa(ids[j]))
		}
		i = j + 1
	}
	return b.String()
}

// maxCPUID bounds the CPU ids parseCPUList reads: the kernel's own limit
// is far below it, and a list from a job's create request must not make
// the proxy expand billions of ids.
const maxCPUID = 4096

// parseCPUList reads a kernel CPU list ("0-3,8,10-11"); nil when it is
// not one, names a CPU id of maxCPUID or more, or expands to more ids
// than that (a list repeating its ranges).
func parseCPUList(s string) []int {
	var out []int
	for _, part := range strings.Split(strings.TrimSpace(s), ",") {
		if part == "" {
			continue
		}
		lo, hi, rng := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return nil
		}
		b := a
		if rng {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return nil
			}
		}
		if b >= maxCPUID || len(out)+(b-a+1) > maxCPUID {
			return nil // ids or their count beyond any kernel's: not a CPU list
		}
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out
}

// cpuPlan is what a container job's CPU arguments come from.
type cpuPlan struct {
	CapMode string  // accept.cpu_cap
	Reserve float64 // the machine's CPU reserve in force
	// IDs are the CPUs a container may run on (nil: not known); Conv how
	// --cpu-shares become weights; CPUSet whether Docker can pin a
	// container to CPUs; HostCPUs the machine's own CPUs.
	IDs      []int
	Conv     cpuConv
	CPUSet   bool
	HostCPUs int
	Niced    bool
}

// effectiveCPUCap resolves accept.cpu_cap: unset ("") defaults to "share"
// (elastic pool sharing with differentiated ceilings protecting latency-
// sensitive and gate jobs). Explicit "ask" and "pool" are honored; unknown
// values fall back conservatively to "ask".
func effectiveCPUCap(mode string) string {
	switch mode {
	case "", "share":
		return "share"
	case "pool":
		return "pool"
	default:
		return "ask"
	}
}

// planCPUs sets a container job's CPU fields. "" defaults to "share" (elastic
// pool sharing with per-job ceilings, cpushare.go); "ask" caps at ask; "pool"
// uses the shared pool without per-job ceilings. CPUs not known: "ask" (why
// says so).
func planCPUs(spec *superSpec, p cpuPlan) (why string) {
	spec.CPUAskCap, spec.CPUSet, spec.CPUPoolMax, spec.CPUShares = false, "", 0, 0
	spec.CPUShare, spec.CPUSharePool = false, 0
	mode := effectiveCPUCap(p.CapMode)
	if mode != "pool" && mode != "share" {
		spec.CPUAskCap = true
		return ""
	}
	pool, ok := poolFor(p.IDs, p.HostCPUs, p.Reserve)
	if !ok {
		spec.CPUAskCap = true
		return "the CPUs a container may use here are not known yet; jobs are capped at their ask until they are"
	}
	spec.CPUShares = cpuShares(spec.CPUs, p.Niced, p.Conv)
	spec.CPUPoolMax = float64(pool.N)
	// "share": the same pool, under a ceiling per job that the manager
	// sets from the running jobs' asks (cpushare.go).
	spec.CPUShare = mode == "share"
	if spec.CPUShare {
		spec.CPUSharePool = float64(pool.N)
	}
	switch {
	case pool.Set == "":
	case p.CPUSet:
		spec.CPUSet = pool.Set
	default:
		why = "Docker here cannot pin a container to CPUs; each job may use " + strconv.Itoa(pool.N) + " CPUs, but kran's jobs together are not bounded by the reserve"
	}
	if p.Conv == cpuConvUnknown {
		why = strings.TrimPrefix(why+"; the runtime's conversion of --cpu-shares to weights was not read, the newer one (1024 → 100) is assumed", "; ")
	}
	return why
}

// containerCPUs fills a container job's CPU fields from the machine's
// cap mode and reserve (StartRequest.CPUCap, ReserveCPUs) and what the
// access check read of the runtime; a note is logged once per change.
func (m *manager) containerCPUs(spec *superSpec, req *StartRequest, dk *dockerEnv) {
	dk.mu.Lock()
	ids, conv := dk.cpuIDs, dk.cpuConv
	dk.mu.Unlock()
	why := planCPUs(spec, cpuPlan{CapMode: req.CPUCap, Reserve: req.ReserveCPUs, IDs: ids, Conv: conv,
		CPUSet: dk.info.CPUSet, HostCPUs: runtime.NumCPU(), Niced: req.Nice > 0})
	if spec.CPUShare {
		spec.CPUPoolMax = m.shareJoin(spec.JobID, spec.CPUs, spec.CPUSharePool)
	}
	m.cpuNoteMu.Lock()
	changed := why != m.cpuNote
	m.cpuNote = why
	m.cpuNoteMu.Unlock()
	if changed && why != "" && m.logf != nil {
		m.logf("container runtime: %s", why)
	}
}

// cpusAskEnv is KRAN_CPUS_ASK: the CPUs the job was placed and weighed by
// (its booking or its flag, whichever is more; "0" when none), so a job can
// size what costs memory (test processes, workers) by it while its threads
// use what the machine has free. Not a cap and not a quota; for a job
// without --cpus it is the estimate, which follows its use.
func cpusAskEnv(ask float64) string {
	if math.IsNaN(ask) {
		ask = 0
	}
	return strconv.FormatFloat(math.Max(0, ask), 'f', -1, 64)
}
