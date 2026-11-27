package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status says when the host under a Mac's VM disk bounds the disk for
// jobs in it (SPEC §6.3), below the floor that the VM takes no new job, and
// what kran's last trim for it did (SPEC §6.2); nothing while the guest's
// own free space is the smaller figure.
func TestStatusSaysTheDiskIsBoundByTheHost(t *testing.T) {
	const gib = int64(1) << 30
	now := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	node := func(hostFree, guestFree int64, trim *proto.VMHostTrim) proto.NodeState {
		return proto.NodeState{
			Info: proto.NodeInfo{Name: "devmac", OS: "darwin", Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeContainer, OS: "linux", HostTrim: trim}}},
			Metrics: proto.NodeMetrics{Time: now, Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {
				Inside: &proto.RuntimeInside{Time: now, MemTotal: 32 * gib, DiskFree: guestFree, DiskTotal: 213 * gib},
				VMDisk: &proto.VMHostDisk{Time: now, Files: []string{"/x/diffdisk"}, HostFree: hostFree, HostTotal: 926 * gib, Apparent: 220 * gib, Allocated: 172 * gib},
			}}},
		}
	}
	if w := vmDiskWords(node(45*gib, 46*gib, nil), now); w != "disk bound by the host: 45.0 GiB free on the Mac (15.0 GiB above the 30.0 GiB kran keeps there; 46.0 GiB free in the VM)" {
		t.Errorf("bound: %q", w)
	}
	trim := &proto.VMHostTrim{At: now.Add(-time.Minute), HostFreeBefore: 28 * gib, HostFreeAfter: 33 * gib, Slots: 2, SlotsFreed: 6 * gib, JobDirs: 40, JobDirsFreed: 5 * gib}
	w := vmDiskWords(node(28*gib, 46*gib, trim), now)
	for _, want := range []string{"disk bound by the host: 28.0 GiB free on the Mac, below the 30.0 GiB kran keeps there: no new jobs in its Linux VM",
		"2 idle workspaces in the VM (6.0 GiB), 40 job dirs (5.0 GiB), 0 blobs (0 B), host 28.0 GiB -> 33.0 GiB"} {
		if !strings.Contains(w, want) {
			t.Errorf("short: %q lacks %q", w, want)
		}
	}
	off := &proto.VMHostTrim{OffUntil: time.Date(2026, 11, 27, 15, 15, 0, 0, time.UTC)}
	if w := vmDiskWords(node(28*gib, 46*gib, off), now); !strings.HasSuffix(w, "; kran's trim for it is off until 15:15 UTC") || strings.Contains(w, "trimmed at") {
		t.Errorf("off: %q", w)
	}
	if w := vmDiskWords(node(200*gib, 46*gib, nil), now); w != "" {
		t.Errorf("guest binds: %q", w)
	}
}
