package metrics

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// hypervisorProcs are the processes that hold a Linux VM's memory on a Mac,
// by the name ps shows: Apple's Virtualization framework runs every VM in
// an XPC service of this name (lima and colima with vz, Docker Desktop,
// podman's applehv, …); qemu and krunkit hold the guest's memory themselves.
var hypervisorProcs = []string{"com.apple.Virtualization.VirtualMachine", "qemu-system-", "krunkit"}

func isHypervisor(comm string) bool {
	base := filepath.Base(strings.TrimSpace(comm))
	for _, p := range hypervisorProcs {
		if strings.HasPrefix(base, p) {
			return true
		}
	}
	return false
}

// vmHeld is what the host holds for the runtime's VM (SPEC §6.2): every
// page the VM touched, resident or compressed or swapped out, each once,
// and of it what the host compressed or swapped out.
type vmHeld struct {
	touched, compressed int64
	why                 string // no reading: why, with the figures
	// kind names the check that refused it, without figures: the log says
	// each kind once, however the figures in why move.
	kind string
}

func refused(kind, why string) vmHeld { return vmHeld{why: why, kind: kind} }

// readVMHeld reads the footprint of the machine's one hypervisor process
// with macOS's footprint tool. It reads nothing, and says why, on another
// OS, without exactly one hypervisor process, or when the tool's figures
// disagree with each other.
func (d *dockerProbe) readVMHeld(ctx context.Context) vmHeld {
	if d.goos != "darwin" {
		return refused("os", "kran reads what a VM holds only on macOS")
	}
	out, err := d.p.run(ctx, 3*time.Second, psPath(), "-A", "-o", "pid=,comm=")
	if err != nil {
		return refused("ps", "ps failed: "+firstLine(err.Error()))
	}
	pid, why := oneHypervisor(string(out))
	if why != "" {
		return refused("process", why)
	}
	out, err = d.p.run(ctx, 5*time.Second, "/usr/bin/footprint", "-p", strconv.Itoa(pid), "-f", "bytes", "--swapped")
	if err != nil {
		return refused("footprint", "footprint failed: "+firstLine(err.Error()))
	}
	return parseFootprint(string(out))
}

// oneHypervisor finds the one hypervisor process in `ps -A -o pid=,comm=`.
func oneHypervisor(s string) (int, string) {
	pid, n := 0, 0
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !isHypervisor(strings.Join(f[1:], " ")) {
			continue
		}
		p, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		pid = p
		n++
	}
	switch {
	case n == 0:
		return 0, "no hypervisor process runs on this machine"
	case n > 1:
		return 0, fmt.Sprintf("%d hypervisor processes run on this machine, and kran cannot tell which holds its runtime", n)
	}
	return pid, ""
}

// parseFootprint reads `footprint -p <pid> -f bytes --swapped`: the TOTAL
// row's Dirty (every page the process holds, resident or not) and Swapped
// (compressed or swapped out) columns, checked against the
// phys_footprint the same output reports.
func parseFootprint(s string) vmHeld {
	var dirty, swapped, phys int64 = -1, -1, -1
	// A figure that does not parse is no figure: never 0.
	num := func(s string) int64 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return -1
		}
		return n
	}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) >= 7 && f[len(f)-1] == "TOTAL" && f[1] == "B" && f[3] == "B":
			dirty, swapped = num(f[0]), num(f[2])
		case len(f) == 3 && f[0] == "phys_footprint:" && f[2] == "B":
			phys = num(f[1])
		}
	}
	switch {
	case dirty <= 0 || swapped < 0 || phys <= 0:
		return refused("unreadable", "footprint did not report the hypervisor process's dirty, swapped and physical memory")
	case swapped > dirty:
		return refused("swapped", "footprint reports more swapped than dirty memory")
	case absDiff(dirty, phys) > max(64<<20, phys/50):
		return refused("disagree", fmt.Sprintf("footprint's dirty memory (%d MiB) and phys_footprint (%d MiB) disagree", dirty>>20, phys>>20))
	}
	return vmHeld{touched: dirty, compressed: swapped}
}

// checkVMHeld holds a reading against the VM's own figures, read after it:
// what the VM uses it must have touched, and it cannot hold much more than
// its memory.
func checkVMHeld(h vmHeld, total, free int64) vmHeld {
	if h.why != "" {
		return h
	}
	if used := total - free; h.touched < used-256<<20 {
		return refused("less", fmt.Sprintf("the hypervisor process holds %d MiB, less than the %d MiB its VM uses: not this VM's", h.touched>>20, used>>20))
	}
	if h.touched > total+max(1<<30, total/10) {
		return refused("more", fmt.Sprintf("the hypervisor process holds %d MiB, more than the VM's %d MiB: not this VM's", h.touched>>20, total>>20))
	}
	return h
}

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

// psPath is ps where every Unix keeps it; the PATH of a service may lack it.
func psPath() string {
	if fileExists("/bin/ps") {
		return "/bin/ps"
	}
	return "ps"
}
