package metrics

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// vmHeld is what the host holds for the runtime's VM (SPEC §6.2): every
// page the VM touched, resident or compressed or swapped out, each once,
// and of it what the host compressed or swapped out.
type vmHeld struct {
	touched, compressed int64
	why                 string // no reading: why, with the figures
	// kind names the check that refused it, without figures: the log says
	// each kind once, however the figures in why move.
	kind string
	// returns: the tied process takes back what its guest frees; known
	// once the process is tied, whatever the checks of its figures say.
	returns bool
}

func refused(kind, why string) vmHeld { return vmHeld{why: why, kind: kind} }

// readVMHeld reads the footprint of the process that holds the memory of
// kran's own VM (vmtie.go) with macOS's footprint tool. It reads nothing,
// and says why, on another OS, when that process cannot be told apart from
// every other VM's, or when the tool's figures disagree with each other.
func (d *dockerProbe) readVMHeld(ctx context.Context, endpoint string, now time.Time) vmHeld {
	if d.goos != "darwin" {
		return refused("os", "kran reads what a VM holds only on macOS")
	}
	pid, h := d.tieVM(ctx, endpoint, now)
	if h.why != "" {
		return h
	}
	out, err := d.p.run(ctx, 5*time.Second, "/usr/bin/footprint", "-p", strconv.Itoa(pid), "-f", "bytes", "--swapped")
	if err != nil {
		r := refused("footprint", "footprint failed: "+firstLine(err.Error()))
		r.returns = h.returns
		return r
	}
	r := parseFootprint(string(out))
	r.returns = h.returns
	return r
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
	var r vmHeld
	switch used := total - free; {
	case h.touched < used-256<<20:
		r = refused("less", fmt.Sprintf("the hypervisor process holds %d MiB, less than the %d MiB its VM uses: not this VM's", h.touched>>20, used>>20))
	case h.touched > total+max(1<<30, total/10):
		r = refused("more", fmt.Sprintf("the hypervisor process holds %d MiB, more than the VM's %d MiB: not this VM's", h.touched>>20, total>>20))
	default:
		return h
	}
	r.returns = h.returns
	return r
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
