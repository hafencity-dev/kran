package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// devmacDisk is the Mac of 2026-11-27 ~10:50Z: its Colima VM's diffdisk 220
// GB apparent and 172 GB allocated, 46 GB free in the guest, and hostFree
// left on the Mac's Data volume.
func devmacDisk(now time.Time, hostFree int64) proto.NodeState {
	n := macbookTemp(now, proto.MemLevelNormal)
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	in := *rm.Inside
	in.DiskFree, in.DiskTotal = 46*gib, 213*gib
	rm.Inside = &in
	rm.VMDisk = &proto.VMHostDisk{Time: now, Instance: "/Users/x/.colima/_lima/colima", Files: []string{"/Users/x/.colima/_lima/colima/diffdisk"},
		HostFree: hostFree, HostTotal: 926 * gib, Apparent: 220 * gib, Allocated: 172 * gib}
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	return n
}

// A VM whose disk file can still grow must not outgrow the host (SPEC
// §6.3): below proto.VMHostDiskFloor on the Mac the VM takes no new job,
// by placement and by the node's own admission, although the guest has 46
// GB free; native jobs on the Mac still may. Above it the job starts there.
func TestHostBoundKeepsJobsOutOfTheVM(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", smallOrigin(t0), devmacDisk(t0, 28*gib))
	pending(t, s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there"))))
	if r := reason(s, "c"); !strings.Contains(r, "Linux VM's disk is bound by the Mac: 28.0 GiB free there, below the 30.0 GiB kran keeps") {
		t.Fatalf("reason %q", r)
	}
	// The node's own admission says the same.
	st := devmacDisk(t0, 28*gib)
	ts := New(Options{Origin: "there", Now: clk.Now, Logf: t.Logf}).(*sched)
	ts.UpdateNode(st)
	if _, err := ts.Admit(newJob("d", "a", 2, 2*gib, 600), proto.RuntimeContainer); err == nil || !strings.Contains(err.Error(), "bound by the Mac") {
		t.Fatalf("admit: %v, want refused for the host under the VM's disk", err)
	}
	// The Mac's own runtime is not bounded by it.
	if pl := placed(t, s.Submit(newJob("n", "a", 2, 2*gib, 600, withReq(func(r *proto.Requirements) { r.Node, r.OS = "there", proto.OSAny })))); pl.Runtime != proto.RuntimeNative {
		t.Fatalf("native: %+v", pl)
	}
	// Room on the Mac above the floor: the job starts in the VM.
	s = schedAt(t, clk, "here", smallOrigin(t0), devmacDisk(t0, 45*gib))
	if pl := placed(t, s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("c: %+v", pl)
	}
}

// The host bounds only a disk file that can still grow, and only a fresh
// reading counts: a fully allocated file cannot take more from the Mac, and
// a reading older than three intervals says nothing (an older node sends
// none at all).
func TestHostBoundNeedsAGrowableFileAndAFreshReading(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(h *proto.VMHostDisk)
	}{
		{"fully allocated", func(h *proto.VMHostDisk) { h.Allocated = h.Apparent - proto.VMDiskGrowMin + 1 }},
		{"stale", func(h *proto.VMHostDisk) { h.Time = t0.Add(-3*proto.RuntimeDiskEvery - time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			n := devmacDisk(t0, 10*gib)
			tc.edit(n.Metrics.Runtimes[proto.RuntimeContainer].VMDisk)
			s := schedAt(t, clk, "here", smallOrigin(t0), n)
			if pl := placed(t, s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there")))); pl.Runtime != proto.RuntimeContainer {
				t.Fatalf("c: %+v", pl)
			}
		})
	}
}
