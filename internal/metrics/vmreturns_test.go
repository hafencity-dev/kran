package metrics

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A reading says whether the VM takes back what its guest frees: a krunkit
// started with --free-page-reporting does, one without it and a
// Virtualization.framework VM do not. It says so also when the figures of
// the footprint tool are refused (krunkit's phys_footprint runs far above
// its dirty memory once free page reporting replaced pages, live on
// macbook-temp), since the tie, not the figures, tells the process.
func TestVMReturnsFreeOnlyWhereTheHypervisorTakesItBack(t *testing.T) {
	const fpr = "/opt/krunkit/krunkit --free-page-reporting replace --memory 32768 --device virtio-blk,path=INST/disk,format=raw\n"
	const plain = "/opt/krunkit/krunkit --memory 32768 --device virtio-blk,path=INST/disk,format=raw\n"
	disagree := strings.Replace(vzFootprint, "phys_footprint: 25770770432 B", "phys_footprint: 51540000000 B", 1)
	ps := "    1 /sbin/launchd\n 4100 /opt/lima/bin/limactl\n 4600 /opt/krunkit/krunkit\n"
	for name, c := range map[string]struct {
		extra   map[string]string
		pidfile bool
		returns bool
		refused bool
	}{
		"krunkit with free page reporting, through krunkit.pid": {map[string]string{
			"-A -o pid=,comm=": ps, "-o args= -p 4600": fpr, "footprint -p 4600": vzFootprint}, true, true, false},
		"krunkit with free page reporting, found by its arguments": {map[string]string{
			"-A -o pid=,comm=": ps, "-o args= -p 4600": fpr, "footprint -p 4600": vzFootprint}, false, true, false},
		"krunkit with free page reporting, its figures refused": {map[string]string{
			"-A -o pid=,comm=": ps, "-o args= -p 4600": fpr, "footprint -p 4600": disagree}, true, true, true},
		"krunkit without free page reporting": {map[string]string{
			"-A -o pid=,comm=": ps, "-o args= -p 4600": plain, "footprint -p 4600": vzFootprint}, true, false, false},
		"a Virtualization.framework VM": {nil, false, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := vmHeldProbe(t, c.extra)
			if c.pidfile {
				inst := strings.TrimSuffix(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"), "/default/docker.sock") + "/_lima/colima"
				if err := os.WriteFile(filepath.Join(inst, "krunkit.pid"), []byte("4600\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // the second read uses the kept tie
				d.refresh(context.Background())
				rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
				if rm.Inside == nil {
					t.Fatal("no reading")
				}
				if rm.Inside.VMReturnsFree != c.returns || (rm.Inside.VMWhy != "") != c.refused {
					t.Fatalf("inside = %+v, want returns %v, refused %v", rm.Inside, c.returns, c.refused)
				}
			}
		})
	}
}

func TestReturnsFreeArguments(t *testing.T) {
	for _, c := range []struct {
		comm, args string
		want       bool
	}{
		{"krunkit", "krunkit --free-page-reporting replace --memory 1024", true},
		{"krunkit", "krunkit --free-page-reporting=replace --memory 1024", true},
		{"krunkit", "krunkit --memory 1024 --device virtio-blk,path=/x/free-page-reporting/disk", false},
		{"qemu-system-aarch64", "qemu-system-aarch64 -device virtio-balloon-pci,free-page-reporting=on -m 8192", true},
		{"qemu-system-aarch64", "qemu-system-aarch64 -device virtio-balloon-pci -m 8192", false},
		{"qemu-system-aarch64", "qemu-system-aarch64 -device virtio-balloon-pci,free-page-reporting=off", false},
		{vzProcess, "--free-page-reporting", false},
	} {
		if got := returnsFree(c.comm, c.args); got != c.want {
			t.Errorf("returnsFree(%q, %q) = %v, want %v", c.comm, c.args, got, c.want)
		}
	}
}

// The reading carries the guest's file page cache (never its shared
// memory) and its swap.
func TestInsideReadingCarriesFileCacheAndSwap(t *testing.T) {
	mi := vmHeldMeminfo + "Active(file):    2097152 kB\nInactive(file):  6291456 kB\nShmem:           1048576 kB\nSwapTotal:       1048576 kB\n"
	d, _, _ := vmHeldProbe(t, map[string]string{"exec kran-sync cat /proc/meminfo": mi})
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside == nil || rm.Inside.FileCache != 8<<30 || rm.Inside.SwapTotal != 1<<30 {
		t.Fatalf("inside = %+v, want file cache 8 GiB and swap 1 GiB", rm.Inside)
	}
}
