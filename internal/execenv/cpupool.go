package execenv

import (
	"math"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

// A job's CPUs (SPEC §6.8, accept.cpu_cap). An ask is an estimate that
// places a job and weighs it against other jobs, never a cap: with "pool"
// (the default) a container job may use every CPU kran may use on the
// machine, the machine's CPUs less its reserve, and under contention the
// kernel divides them by weights in proportion to the jobs' asks. The
// machine's own room is kept by one cpuset that every job container shares
// (the highest-numbered CPUs; the reserve keeps the lowest), so all of
// kran's jobs together never run on more CPUs than kran may use, whatever
// each of them asked. With "ask" a job is capped at its ask (`--cpus`), as
// before.

// cpuShareUnit is the weight of one asked CPU (Docker's --cpu-shares; 1024
// is Docker's default for a container, cgroup v2's cpu.weight 39). A niced
// job (accept.nice) weighs a quarter as much per CPU: the same factor the
// flat --cpu-shares 256 of the "ask" mode gives against the default 1024.
const (
	cpuShareUnit = 1024
	cpuShareMin  = 2      // Docker's and the kernel's lowest
	cpuShareMax  = 262144 // Docker's highest (cgroup v1 cpu.shares)
)

// cpuShares is a job container's --cpu-shares: in proportion to its ask
// (at least one CPU's worth for a job that asked for less or nothing,
// so a tiny ask never starves), a quarter of that when niced.
func cpuShares(ask float64, niced bool) int {
	w := math.Max(ask, 1) * cpuShareUnit
	if niced {
		w /= 4
	}
	return int(math.Min(cpuShareMax, math.Max(cpuShareMin, math.Round(w))))
}

// cpuPool is the set of CPUs every job container shares on this machine.
type cpuPool struct {
	// Set is the --cpuset-cpus value ("" = no cpuset: the runtime's
	// CPUs are all kran may use, or Docker cannot set one).
	Set string
	// N is how many CPUs kran may use in the runtime (0 = all of them).
	N int
}

// poolFor computes the pool: kran may use the runtime's CPUs less the
// machine's reserve, rounded up to whole CPUs (a reserve of 2.5 keeps 3),
// at least one. ids are the runtime's online CPUs; hostCPUs the machine's
// own CPUs, which differ from the runtime's in a VM (a Mac's Docker VM,
// whose fixed size already bounds kran's jobs: a VM of 12 CPUs on a host
// of 14 with a reserve of 1 needs no cpuset). The reserve keeps the
// lowest-numbered CPUs (CPU 0 takes most interrupts and the owner's
// interactive work), kran the highest.
func poolFor(ids []int, hostCPUs int, reserve float64) cpuPool {
	n := len(ids)
	if n == 0 {
		return cpuPool{}
	}
	if hostCPUs <= 0 {
		hostCPUs = n
	}
	keep := int(math.Ceil(math.Max(0, reserve) - 1e-9))
	may := min(n, max(1, hostCPUs-keep))
	if may >= n {
		return cpuPool{}
	}
	sorted := append([]int(nil), ids...)
	sort.Ints(sorted)
	return cpuPool{Set: cpuList(sorted[n-may:]), N: may}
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

// parseCPUList reads a kernel CPU list ("0-3,8,10-11").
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
		for c := a; c <= b; c++ {
			out = append(out, c)
		}
	}
	return out
}

// runtimeCPUIDs are the online CPUs of the kernel Docker runs on: this
// machine's own when Docker runs on it (Linux, WSL2: the same count as
// Docker reports), else 0..ncpu-1 (a VM's vCPUs).
func runtimeCPUIDs(ncpu int, readFile func(string) ([]byte, error)) []int {
	if runtime.GOOS == "linux" && readFile != nil {
		if b, err := readFile("/sys/devices/system/cpu/online"); err == nil {
			if ids := parseCPUList(string(b)); len(ids) == ncpu {
				return ids
			}
		}
	}
	ids := make([]int, max(0, ncpu))
	for i := range ids {
		ids[i] = i
	}
	return ids
}

// containerCPUs fills a container job's CPU fields from the machine's
// cap mode and reserve (StartRequest.CPUCap, ReserveCPUs).
func (m *manager) containerCPUs(spec *superSpec, req *StartRequest, info dockerInfo) {
	planCPUs(spec, req.CPUCap, req.ReserveCPUs, runtimeCPUIDs(info.NCPU, os.ReadFile), runtime.NumCPU(), info.CPUSet)
	if spec.CPUPoolMax > 0 && m.logf != nil {
		m.logf("job %s: Docker here cannot pin a container to CPUs; the job may use %g CPUs, but kran's jobs together are not bounded by the reserve", req.Spec.ID, spec.CPUPoolMax)
	}
}

// planCPUs sets a container job's CPU fields: capMode "ask" caps it at
// its ask; otherwise it runs on the pool, as a cpuset where Docker can set
// one (cpuset), else bounded by the pool's size: that keeps the reserve
// against any one job, not against several together.
func planCPUs(spec *superSpec, capMode string, reserve float64, ids []int, hostCPUs int, cpuset bool) {
	spec.CPUAskCap, spec.CPUSet, spec.CPUPoolMax = false, "", 0
	if capMode == "ask" {
		spec.CPUAskCap = true
		return
	}
	p := poolFor(ids, hostCPUs, reserve)
	switch {
	case p.Set == "":
	case cpuset:
		spec.CPUSet = p.Set
	default:
		spec.CPUPoolMax = float64(p.N)
	}
}

// cpusAskEnv is KRAN_CPUS_ASK: the CPUs the job was placed and weighed by
// (its ask or booking, whichever is more; "0" when none), so a job can
// size what costs memory (test processes, workers) by it while its
// threads use what the machine has free. Not a cap and not a quota.
func cpusAskEnv(ask float64) string {
	return strconv.FormatFloat(math.Max(0, ask), 'f', -1, 64)
}
