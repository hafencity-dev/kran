package metrics

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

const (
	vzPath = "/System/Library/Frameworks/Virtualization.framework/Versions/A/XPCServices/com.apple.Virtualization.VirtualMachine.xpc/Contents/MacOS/com.apple.Virtualization.VirtualMachine"
	// footprint's output for a VM of 32 GiB that touched 24 GiB, 2 GiB of
	// it compressed (the shape the tool prints on macOS 26).
	vzFootprint = `======================================================================
com.apple.Virtualization.VirtualMachine [4242]: 64-bit    Footprint: 25769803776 B (16384 bytes per page)
======================================================================

      Dirty     (Swapped)         Clean   Reclaimable    Regions    Category
        ---           ---           ---           ---        ---    ---
25735004160 B  2147483648 B           0 B           0 B        152    app-specific tag 1
25769803776 B  2147483648 B     3211264 B       32768 B       4365    TOTAL

Auxiliary data:
    phys_footprint: 25770770432 B
    phys_footprint_peak: 25770917888 B
`
)

// The VM uses 22 of its 32 GiB.
const vmHeldMeminfo = "MemTotal:       33554432 kB\nMemFree:        10485760 kB\nMemAvailable:   20971520 kB\n"

func vmHeldProbe(t *testing.T, extra map[string]string) (*dockerProbe, *fakeRunner, *[]string) {
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": vmHeldMeminfo,
		"-A -o pid=,comm=":                 "    1 /sbin/launchd\n 4242 " + vzPath + "\n 4300 /usr/bin/top\n",
		"footprint -p 4242":                vzFootprint,
	}}
	for k, v := range extra {
		fr.out[k] = v
	}
	var logs []string
	d, _ := insideProbe(t, fr, &logs)
	d.goos = "darwin"
	return d, fr, &logs
}

// On a Mac the node reads what the host holds for its VM, each page once,
// just before the VM's own figures, and sends it with them.
func TestVMHeldReadBeforeTheFiguresInside(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, nil)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside == nil || rm.Inside.VMTouched != 25769803776 || rm.Inside.VMCompressed != 2147483648 || rm.Inside.VMWhy != "" {
		t.Fatalf("inside = %+v", rm.Inside)
	}
	fp, cat := -1, -1
	for i, c := range fr.calls {
		if strings.Contains(c, "footprint -p 4242") && fp < 0 {
			fp = i
		}
		if strings.Contains(c, "cat /proc/meminfo") && cat < 0 {
			cat = i
		}
	}
	if fp < 0 || cat < 0 || fp > cat {
		t.Fatalf("footprint at %d, meminfo at %d (%q)", fp, cat, fr.calls)
	}
}

// No reading, and the reason, when the figure cannot be tied to the
// runtime's VM or disagrees with itself or with the VM.
func TestVMHeldRefusedWhenItCannotBeTrusted(t *testing.T) {
	two := "  4242 " + vzPath + "\n 4343 " + vzPath + "\n"
	for name, c := range map[string]struct {
		extra map[string]string
		why   string
	}{
		"no hypervisor": {map[string]string{"-A -o pid=,comm=": " 1 /sbin/launchd\n"}, "no hypervisor process runs on this machine"},
		"two":           {map[string]string{"-A -o pid=,comm=": two}, "2 hypervisor processes run on this machine, and kran cannot tell which holds its runtime"},
		"tool disagrees": {map[string]string{"footprint -p 4242": strings.Replace(vzFootprint, "phys_footprint: 25770770432 B", "phys_footprint: 20000000000 B", 1)},
			"footprint's dirty memory (24576 MiB) and phys_footprint (19073 MiB) disagree"},
		"no TOTAL": {map[string]string{"footprint -p 4242": "Footprint: 1 B\n"}, "footprint did not report the hypervisor process's dirty, swapped and physical memory"},
		"swapped unparsable": {map[string]string{"footprint -p 4242": strings.Replace(vzFootprint, "25769803776 B  2147483648 B", "25769803776 B  2.0G B", 1)},
			"footprint did not report the hypervisor process's dirty, swapped and physical memory"},
		"larger than the VM": {map[string]string{"footprint -p 4242": strings.NewReplacer("25769803776 B  2147483648", "40000000000 B  2147483648", "25770770432", "40000000000").Replace(vzFootprint)},
			"the hypervisor process holds 38146 MiB, more than the VM's 32768 MiB: not this VM's"},
		"less than the VM uses": {map[string]string{"footprint -p 4242": strings.NewReplacer("25769803776 B  2147483648", "20000000000 B  2147483648", "25770770432", "20000000000").Replace(vzFootprint)},
			"the hypervisor process holds 19073 MiB, less than the 22528 MiB its VM uses: not this VM's"},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, logs := vmHeldProbe(t, c.extra)
			d.refresh(context.Background())
			rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
			if rm.Inside == nil || rm.Inside.VMTouched != 0 || rm.Inside.VMWhy != c.why {
				t.Fatalf("inside = %+v, want why %q", rm.Inside, c.why)
			}
			if rm.Inside.MemFree != 10<<30 {
				t.Errorf("the VM's own figures were lost: %+v", rm.Inside)
			}
			if n := countLogs(*logs, "is not measured: "+c.why); n != 1 {
				t.Errorf("%d log lines say so: %q", n, *logs)
			}
		})
	}
}

// On Linux nothing is read: the rule before applies, and says why.
func TestVMHeldNotReadOffMacOS(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, nil)
	d.goos = "linux"
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside == nil || rm.Inside.VMTouched != 0 || rm.Inside.VMWhy != "kran reads what a VM holds only on macOS" {
		t.Fatalf("inside = %+v", rm.Inside)
	}
	if n := fr.count("footprint"); n != 0 {
		t.Errorf("footprint ran %d times off macOS", n)
	}
}

// A check that keeps failing with moving figures is logged once, and the
// log's memory of what it said does not grow with the figures.
func TestVMHeldLogKeyHasNoFigures(t *testing.T) {
	d, fr, logs := vmHeldProbe(t, map[string]string{"footprint -p 4242": strings.NewReplacer("25769803776 B  2147483648", "20000000000 B  2147483648", "25770770432", "20000000000").Replace(vzFootprint)})
	for i := 0; i < 5; i++ {
		// The VM's use moves, so the sentence's figures move.
		fr.mu.Lock()
		fr.out["exec kran-sync cat /proc/meminfo"] = fmt.Sprintf("MemTotal:       33554432 kB\nMemFree:        %d kB\nMemAvailable:   20971520 kB\n", 10485760-i*262144)
		fr.mu.Unlock()
		d.insideGate = newProbeGate(0, 0)
		d.refresh(context.Background())
	}
	if n := countLogs(*logs, "is not measured: the hypervisor process holds"); n != 1 {
		t.Errorf("%d log lines for one kind of refusal: %q", n, *logs)
	}
	d.p.logMu.Lock()
	keys := 0
	for k := range d.p.logged {
		if strings.HasPrefix(k, "vm-held:") {
			keys++
		}
	}
	d.p.logMu.Unlock()
	if keys != 1 {
		t.Errorf("%d log keys for one kind of refusal", keys)
	}
}
