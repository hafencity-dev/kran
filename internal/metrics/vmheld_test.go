package metrics

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// colimaHome builds a colima home with its default profile's socket and
// the lima instance behind it (host agent pid 4100), and points the
// engine's address at that socket. It returns the instance's directory.
func colimaHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), ".colima")
	inst := filepath.Join(home, "_lima", "colima")
	for _, d := range []string{filepath.Join(home, "default"), inst} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		filepath.Join(home, "default", "docker.sock"): "",
		filepath.Join(inst, "lima.yaml"):              "vmType: vz\n",
		filepath.Join(inst, "ha.pid"):                 "4100\n",
		filepath.Join(inst, "disk"):                   "",
	} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("DOCKER_HOST", "unix://"+filepath.Join(home, "default", "docker.sock"))
	return inst
}

// vmHeldProbe is a Mac node whose engine is colima's: its instance's host
// agent runs, one Virtualization.framework VM (4242) has the instance's
// files open, and another VM (4343) beside it has other files open.
func vmHeldProbe(t *testing.T, extra map[string]string) (*dockerProbe, *fakeRunner, *[]string) {
	inst := colimaHome(t)
	fr := &fakeRunner{out: map[string]string{
		"info --format":                    insideEngineInfo,
		"stats --no-stream":                insideStats,
		"exec kran-sync cat /proc/meminfo": vmHeldMeminfo,
		"-A -o pid=,comm=":                 "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4242 " + vzPath + "\n 4343 " + vzPath + "\n 4300 /usr/bin/top\n",
		"lsof -n -P -F pn":                 "p4242\nfcwd\nn/\nn" + inst + "/disk\nn" + inst + "/vz-efi\np4343\nn/\nn/Users/x/VMs/other.bundle/Disk.img\n",
		"footprint -p 4242":                vzFootprint,
	}}
	for k, v := range extra {
		fr.out[k] = strings.ReplaceAll(v, "INST", inst)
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
	for name, c := range map[string]struct {
		extra map[string]string
		why   string
	}{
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

// kran's VM is the one behind its runtime, found through the runtime's own
// files: with several VMs on the machine the right one is read, and a VM
// whose hypervisor kran does not know is never taken for another's.
func TestVMHeldTiedToTheRuntimesOwnVM(t *testing.T) {
	for name, c := range map[string]struct {
		extra map[string]string
		pid   string // footprint is read for this process; "" = refused
		why   string
	}{
		"two VMs, the instance's is read": {nil, "4242", ""},
		"kran's VM under a hypervisor kran does not name, another VM beside it": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4343 " + vzPath + "\n 5000 /Applications/Other.app/Contents/MacOS/other-vmm\n",
			"lsof -n -P -F pn": "p4343\nn/Users/x/VMs/other.bundle/Disk.img\n"},
			"", `no hypervisor process has the files of lima instance "colima" open`},
		"no VM process at all": {map[string]string{"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n"},
			"", `no hypervisor process runs for lima instance "colima"`},
		"two processes hold the instance's files": {map[string]string{"lsof -n -P -F pn": "p4242\nnINST/disk\np4343\nnINST/disk\n"},
			"", `2 hypervisor processes have the files of lima instance "colima" open`},
		"host agent not running": {map[string]string{"-A -o pid=,comm=": "    1 /sbin/launchd\n 4242 " + vzPath + "\n"},
			"", `the host agent of lima instance "colima" does not run`},
		"pid file names another program": {map[string]string{"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /usr/bin/vim\n 4242 " + vzPath + "\n"},
			"", `the host agent of lima instance "colima" does not run`},
		"several VMs, lsof refused": {map[string]string{"lsof -n -P -F pn": ""}, "", `no hypervisor process has the files of lima instance "colima" open`},
	} {
		t.Run(name, func(t *testing.T) {
			d, fr, _ := vmHeldProbe(t, c.extra)
			d.refresh(context.Background())
			rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
			if rm.Inside == nil || rm.Inside.VMWhy != c.why {
				t.Fatalf("inside = %+v, want why %q", rm.Inside, c.why)
			}
			if c.pid == "" {
				if rm.Inside.VMTouched != 0 || fr.count("footprint") != 0 {
					t.Errorf("a VM not tied to the runtime was read: %+v, footprint calls %d", rm.Inside, fr.count("footprint"))
				}
				return
			}
			if rm.Inside.VMTouched != 25769803776 || fr.count("footprint -p "+c.pid) != 1 || fr.count("footprint") != 1 {
				t.Errorf("inside = %+v; footprint calls %q", rm.Inside, fr.calls)
			}
		})
	}
}

// Not served by lima or colima (another runtime's socket): nothing is read.
func TestVMHeldNotReadForAnotherRuntime(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, nil)
	sock := filepath.Join(t.TempDir(), ".docker", "run", "docker.sock")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", "unix://"+sock)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside == nil || rm.Inside.VMTouched != 0 || rm.Inside.VMWhy != "its container runtime is not served by a lima or colima instance, so kran cannot tell which VM is its own" {
		t.Fatalf("inside = %+v", rm.Inside)
	}
	if fr.count("footprint") != 0 || fr.count("lsof") != 0 {
		t.Errorf("calls %q", fr.calls)
	}
}

// A lima instance under qemu is tied by its qemu.pid and qemu's arguments.
func TestVMHeldTiedThroughQemuPid(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, map[string]string{
		"-A -o pid=,comm=":  "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4444 /opt/homebrew/bin/qemu-system-aarch64\n 4242 " + vzPath + "\n",
		"-o args= -p 4444":  "/opt/homebrew/bin/qemu-system-aarch64 -m 32768 -drive file=INST/diffdisk -pidfile INST/qemu.pid\n",
		"footprint -p 4444": vzFootprint,
	})
	inst := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), "/default/docker.sock") + "/_lima/colima"
	if err := os.WriteFile(filepath.Join(inst, "qemu.pid"), []byte("4444\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside == nil || rm.Inside.VMTouched == 0 || fr.count("footprint -p 4444") != 1 || fr.count("lsof") != 0 {
		t.Fatalf("inside = %+v; calls %q", rm.Inside, fr.calls)
	}
	// The same pid file naming a qemu of another instance: refused.
	d2, _, _ := vmHeldProbe(t, map[string]string{
		"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4444 /opt/homebrew/bin/qemu-system-aarch64\n",
		"-o args= -p 4444": "/opt/homebrew/bin/qemu-system-aarch64 -drive file=/Users/x/.lima/other/diffdisk\n",
	})
	inst2 := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), "/default/docker.sock") + "/_lima/colima"
	if err := os.WriteFile(filepath.Join(inst2, "qemu.pid"), []byte("4444\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2.refresh(context.Background())
	rm, _ = d2.runtimeMetrics(proto.NodeMetrics{Time: d2.p.now()})
	if rm.Inside == nil || rm.Inside.VMWhy != `the qemu named by lima instance "colima" does not run that instance` {
		t.Fatalf("inside = %+v", rm.Inside)
	}
}

// The tie is kept while its process lives (lsof runs once), and found
// again when the process is gone (a VM restart).
func TestVMHeldTieKeptWhileItsProcessLives(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, nil)
	for i := 0; i < 3; i++ {
		d.insideGate = newProbeGate(0, 0)
		d.refresh(context.Background())
	}
	if n := fr.count("lsof"); n != 1 {
		t.Errorf("lsof ran %d times for one living process", n)
	}
	fr.mu.Lock()
	fr.out["-A -o pid=,comm="] = "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4555 " + vzPath + "\n"
	inst := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), "/default/docker.sock") + "/_lima/colima"
	fr.out["lsof -n -P -F pn"] = "p4555\nn" + inst + "/disk\n"
	fr.out["footprint -p 4555"] = vzFootprint
	fr.mu.Unlock()
	d.insideGate = newProbeGate(0, 0)
	d.refresh(context.Background())
	if n := fr.count("lsof"); n != 2 || fr.count("footprint -p 4555") != 1 {
		t.Errorf("a new VM process was not tied again: lsof %d, calls %q", n, fr.calls)
	}
}

// A lima instance under krunkit (colima --vm-type krunkit, libkrun) is tied
// to the krunkit process whose arguments name the instance's directory; a
// krunkit of another instance beside it is never read, and nor are two that
// claim the same directory.
func TestVMHeldTiedToTheInstancesKrunkit(t *testing.T) {
	const own = "/opt/krunkit/krunkit --free-page-reporting replace --memory 32768 --cpus 8 --device virtio-blk,path=INST/disk,format=raw --device virtio-vsock,port=2222,socketURL=INST/ga.sock,connect\n"
	const other = "/opt/krunkit/krunkit --memory 8192 --device virtio-blk,path=/Users/x/.colima/_lima/colima-other/disk,format=raw\n"
	for name, c := range map[string]struct {
		extra   map[string]string
		pid     string // footprint is read for this process; "" = refused
		why     string
		pidfile string            // content of <instance>/krunkit.pid, if any
		fail    map[string]string // commands that fail, with their error
	}{
		"own krunkit beside another instance's": {map[string]string{
			"-A -o pid=,comm=":  "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n 4700 /opt/krunkit/krunkit\n",
			"-o args= -p 4600":  own,
			"-o args= -p 4700":  other,
			"footprint -p 4600": vzFootprint,
		}, "4600", "", "", nil},
		"a VZ VM and the instance's krunkit: krunkit is read, lsof never runs": {map[string]string{
			"-A -o pid=,comm=":  "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4242 " + vzPath + "\n 4600 /opt/krunkit/krunkit\n",
			"-o args= -p 4600":  own,
			"footprint -p 4600": vzFootprint,
		}, "4600", "", "", nil},
		"only another instance's krunkit": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4700 /opt/krunkit/krunkit\n",
			"-o args= -p 4700": other,
		}, "", `no hypervisor process runs for lima instance "colima"`, "", nil},
		"two krunkits name the instance": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n 4601 /opt/krunkit/krunkit\n",
			"-o args= -p 4600": own,
			"-o args= -p 4601": own,
		}, "", `2 krunkit processes run lima instance "colima"`, "", nil},
		"ps cannot read one candidate's arguments: refused, not counted out": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n 4700 /opt/krunkit/krunkit\n",
			"-o args= -p 4700": own,
		}, "", "ps could not read the arguments of krunkit process 4600: ps timed out", "", map[string]string{"-o args= -p 4600": "ps timed out"}},
		"krunkit.pid, live, arguments name the instance": {map[string]string{
			"-A -o pid=,comm=":  "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n 4700 /opt/krunkit/krunkit\n",
			"-o args= -p 4600":  own,
			"-o args= -p 4700":  own,
			"footprint -p 4600": vzFootprint,
		}, "4600", "", "4600\n", nil},
		"krunkit.pid, live under another name (a wrapper), arguments name the instance": {map[string]string{
			"-A -o pid=,comm=":  "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit-wrap\n",
			"-o args= -p 4600":  own,
			"footprint -p 4600": vzFootprint,
		}, "4600", "", "4600\n", nil},
		"krunkit.pid, live, arguments do not name the instance": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n",
			"-o args= -p 4600": other,
		}, "", `the krunkit named by lima instance "colima" does not run that instance`, "4600\n", nil},
		"krunkit.pid, stale: the process is gone": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4242 " + vzPath + "\n",
		}, "", `the krunkit of lima instance "colima" does not run`, "4600\n", nil},
		"ps withholds the arguments (exit 0, (krunkit))": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n",
			"-o args= -p 4600": "(krunkit)\n",
		}, "", `no hypervisor process runs for lima instance "colima"`, "", nil},
		"sibling directory with the instance's name as prefix": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n",
			"-o args= -p 4600": "/opt/krunkit/krunkit --device virtio-blk,path=INST-fprproof/disk,format=raw\n",
		}, "", `no hypervisor process runs for lima instance "colima"`, "", nil},
		"the instance named as a bare value without a trailing slash": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n",
			"-o args= -p 4600": "/opt/krunkit/krunkit --name INST --device virtio-blk,path=INST\n",
		}, "", `no hypervisor process runs for lima instance "colima"`, "", nil},
		"a VZ VM beside an unrelated krunkit: the VZ process is tied through lsof": {map[string]string{
			"-A -o pid=,comm=": "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4242 " + vzPath + "\n 4700 /opt/krunkit/krunkit\n",
			"-o args= -p 4700": other,
		}, "4242", "", "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			d, fr, _ := vmHeldProbe(t, c.extra)
			if c.pidfile != "" {
				inst := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), "/default/docker.sock") + "/_lima/colima"
				if err := os.WriteFile(filepath.Join(inst, "krunkit.pid"), []byte(c.pidfile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if len(c.fail) > 0 {
				fr.mu.Lock()
				fr.err = map[string]error{}
				for k, v := range c.fail {
					fr.err[k] = errors.New(v)
				}
				fr.mu.Unlock()
			}
			d.refresh(context.Background())
			rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
			if rm.Inside == nil || rm.Inside.VMWhy != c.why {
				t.Fatalf("inside = %+v, want why %q", rm.Inside, c.why)
			}
			if c.pid == "" {
				if rm.Inside.VMTouched != 0 || fr.count("footprint") != 0 {
					t.Errorf("a VM not tied to the runtime was read: %+v, calls %q", rm.Inside, fr.calls)
				}
				return
			}
			if rm.Inside.VMTouched != 25769803776 || fr.count("footprint -p "+c.pid) != 1 || fr.count("footprint") != 1 || (fr.count("lsof") != 0) != (c.pid == "4242") {
				t.Errorf("inside = %+v; calls %q", rm.Inside, fr.calls)
			}
		})
	}
}
