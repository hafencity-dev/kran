package metrics

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The host side of kran's VM disk (SPEC §6.3): a lima VM's disk is a file
// in its instance directory (diffdisk; "disk" since lima 2; colima adds a
// data disk under the lima home's _disks/<instance>/datadisk) that grows on the host as the
// guest writes, up to its apparent size. The node reads the volume
// holding the files and how much more they may grow, so that a VM with
// room inside never outgrows the Mac around it (devmac 2026-11-27: 46 GB
// free in the guest, 28 GB on the Mac).

// vmDiskFiles are the disk files of a lima instance that exist.
func vmDiskFiles(inst string) []string {
	cands := []string{
		filepath.Join(inst, "disk"),
		filepath.Join(inst, "diffdisk"),
		filepath.Join(filepath.Dir(inst), "_disks", filepath.Base(inst), "datadisk"),
	}
	var out []string
	for _, f := range cands {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			out = append(out, f)
		}
	}
	return out
}

// statVMDisk reads the files and the host volume under the first one;
// files on another volume than that are left out (each volume would need
// its own bound; lima keeps them together).
func statVMDisk(inst string, files []string, now time.Time) (*proto.VMHostDisk, bool) {
	if len(files) == 0 {
		return nil, false
	}
	var sf unix.Statfs_t
	if err := unix.Statfs(files[0], &sf); err != nil {
		return nil, false
	}
	h := &proto.VMHostDisk{Time: now.UTC(), Instance: inst,
		HostFree: int64(sf.Bavail) * int64(sf.Bsize), HostTotal: int64(sf.Blocks) * int64(sf.Bsize)}
	var dev uint64
	for i, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		if i == 0 {
			dev = uint64(st.Dev)
		} else if uint64(st.Dev) != dev {
			continue
		}
		h.Files = append(h.Files, f)
		h.Apparent += max(fi.Size(), qcow2Size(f))
		h.Allocated += int64(st.Blocks) * 512 // st_blocks counts 512-byte units on Linux and macOS
	}
	return h, len(h.Files) > 0
}

// qcow2Size is the virtual size of a qcow2 image (lima's disk under qemu),
// 0 for any other file: a qcow2 file's own size follows what it holds, so
// what it may still grow to is its virtual size (header magic "QFI\xfb",
// the size a big-endian uint64 at byte 24).
func qcow2Size(path string) int64 {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	var hdr [32]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil || string(hdr[:4]) != "QFI\xfb" {
		return 0
	}
	return int64(min(binary.BigEndian.Uint64(hdr[24:32]), 1<<62))
}

// readVMDisk reads the host side of the VM disk behind the engine socket,
// at most every proto.RuntimeDiskEvery, on macOS. It needs no helper
// container: only the instance's files.
func (d *dockerProbe) readVMDisk(info DockerInfo, now time.Time) {
	if d.goos != "darwin" {
		return
	}
	d.mu.Lock()
	due := now.Sub(d.vmDiskReadAt) >= proto.RuntimeDiskEvery
	if due {
		d.vmDiskReadAt = now
	}
	d.mu.Unlock()
	if !due {
		return
	}
	sock, ok := strings.CutPrefix(info.Endpoint, "unix://")
	if !ok {
		return
	}
	inst, ok := limaInstance(sock)
	if !ok {
		return
	}
	h, ok := statVMDisk(inst, vmDiskFiles(inst), now)
	if !ok {
		d.p.logOnce("vm-disk-none", "metrics: lima instance %s has no disk file kran can read; its host's free space does not bound its jobs", inst)
		return
	}
	d.mu.Lock()
	prev := d.vmDisk
	d.vmDisk = h
	d.mu.Unlock()
	if prev == nil || prev.Short() != h.Short() {
		if h.Short() {
			d.p.logf("metrics: the volume under the container runtime's VM disk (%s) has %d MiB free, below the %d MiB kran keeps there; its VM takes no new job (the files may grow by %d MiB)",
				strings.Join(h.Files, ", "), h.HostFree>>20, proto.VMHostDiskFloor>>20, h.Grow()>>20)
		} else if prev != nil {
			d.p.logf("metrics: the volume under the container runtime's VM disk has %d MiB free again, above the %d MiB kran keeps there", h.HostFree>>20, proto.VMHostDiskFloor>>20)
		}
	}
}

// vmDiskFor is the last reading while it counts for a sample at at
// (callers hold d.mu).
func (d *dockerProbe) vmDiskFor(at time.Time) *proto.VMHostDisk {
	if !d.vmDisk.Fresh(at) {
		return nil
	}
	h := *d.vmDisk
	h.Files = append([]string(nil), h.Files...)
	return &h
}
