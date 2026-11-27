package metrics

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// sparseFile makes a file of size bytes that holds (almost) no blocks.
func sparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
}

// On a Mac the node reads the host side of its lima VM's disk (SPEC §6.3):
// the instance's disk (lima 2; the fixture's is empty) or diffdisk and
// colima's data disk of the same instance, how
// much more they may grow, and the volume under them; another instance's
// data disk is not its own. The reading needs no helper container and
// travels with the container runtime's metrics.
func TestVMDiskReadFromTheInstanceFiles(t *testing.T) {
	d, _, _ := vmHeldProbe(t, nil)
	inst := filepath.Dir(filepath.Dir(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://")))
	inst = filepath.Join(inst, "_lima", "colima")
	sparseFile(t, filepath.Join(inst, "diffdisk"), 3<<30)
	sparseFile(t, filepath.Join(inst, "..", "_disks", "colima", "datadisk"), 2<<30)
	sparseFile(t, filepath.Join(inst, "..", "_disks", "colima-lab", "datadisk"), 5<<30)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	h := rm.VMDisk
	if h == nil {
		t.Fatal("no VM disk reading")
	}
	want := []string{filepath.Join(inst, "disk"), filepath.Join(inst, "diffdisk"), filepath.Join(filepath.Dir(inst), "_disks", "colima", "datadisk")}
	if strings.Join(h.Files, ",") != strings.Join(want, ",") || h.Instance != inst {
		t.Fatalf("files %q of %q, want %q", h.Files, h.Instance, want)
	}
	if h.Apparent != 5<<30 || h.Allocated >= 1<<30 || !h.Bounds() || h.HostTotal <= 0 || h.HostFree <= 0 {
		t.Fatalf("reading %+v", h)
	}
	// Not read for a node that is not a Mac.
	d2, _, _ := vmHeldProbe(t, nil)
	d2.goos = "linux"
	d2.refresh(context.Background())
	if rm, _ := d2.runtimeMetrics(proto.NodeMetrics{Time: d2.p.now()}); rm.VMDisk != nil {
		t.Fatalf("read off macOS: %+v", rm.VMDisk)
	}
}

// Without the helper container (no reading from inside), the host side is
// read all the same: it needs only the instance's files.
func TestVMDiskReadWithoutTheHelper(t *testing.T) {
	d, fr, _ := vmHeldProbe(t, nil)
	delete(fr.out, "exec kran-sync cat /proc/meminfo")
	inst := filepath.Join(filepath.Dir(filepath.Dir(strings.TrimPrefix(os.Getenv("DOCKER_HOST"), "unix://"))), "_lima", "colima")
	sparseFile(t, filepath.Join(inst, "diffdisk"), 3<<30)
	d.refresh(context.Background())
	rm, _ := d.runtimeMetrics(proto.NodeMetrics{Time: d.p.now()})
	if rm.Inside != nil || rm.VMDisk == nil || len(rm.VMDisk.Files) != 2 {
		t.Fatalf("inside %+v, VM disk %+v", rm.Inside, rm.VMDisk)
	}
}

// A qcow2 disk (lima under qemu) may grow to its virtual size, which its
// header names: its own file size follows only what it holds.
func TestVMDiskQcow2GrowsToItsVirtualSize(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "diffdisk")
	hdr := make([]byte, 64<<10)
	copy(hdr, "QFI\xfb")
	binary.BigEndian.PutUint64(hdr[24:32], 100<<30)
	if err := os.WriteFile(f, hdr, 0o600); err != nil {
		t.Fatal(err)
	}
	h, ok := statVMDisk(dir, []string{f}, time.Now())
	if !ok || h.Apparent != 100<<30 || !h.Bounds() {
		t.Fatalf("reading %+v", h)
	}
}
