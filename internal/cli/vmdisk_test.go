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

// kran status says what holds a Docker disk near its floor and what the
// node's own pass did to Docker's build cache (SPEC §6.2); nothing when
// neither is there, and not a pass of more than a day ago.
func TestStatusSaysWhatHoldsTheDiskAndWhatTheNodeFreed(t *testing.T) {
	const gib = int64(1) << 30
	now := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)
	node := func(bc *proto.BuildCacheTrim, hs []proto.DiskHolder) proto.NodeState {
		return proto.NodeState{Info: proto.NodeInfo{Name: "macbook-main", OS: "darwin", Runtimes: []proto.Runtime{
			{Kind: proto.RuntimeContainer, OS: "linux", BuildCacheTrim: bc, DiskHolders: hs}}}}
	}
	hs := []proto.DiskHolder{{Name: "Docker images", Bytes: 38 * gib, Items: 10}, {Name: "kran-cache", Bytes: 24 * gib}}
	bc := &proto.BuildCacheTrim{At: now.Add(-time.Minute), Entries: 179, Freed: 16 * gib, FreeBefore: 9 * gib, FreeAfter: 26 * gib}
	w := diskTrimWords(node(bc, hs), now)
	for _, want := range []string{"disk held by Docker images 38.0 GiB (10), kran-cache 24.0 GiB",
		"build cache trimmed at ", ": 179 entries, 16.0 GiB freed (9.0 GiB -> 26.0 GiB free)"} {
		if !strings.Contains(w, want) {
			t.Errorf("%q lacks %q", w, want)
		}
	}
	failed := &proto.BuildCacheTrim{At: now.Add(-time.Minute), Error: "docker: no such route (HTTP 404)"}
	if w := diskTrimWords(node(failed, nil), now); !strings.Contains(w, "failed: docker: no such route") {
		t.Errorf("failed: %q", w)
	}
	for name, n := range map[string]proto.NodeState{
		"nothing": node(nil, nil),
		"off":     node(&proto.BuildCacheTrim{Off: true}, nil),
		"a day":   node(&proto.BuildCacheTrim{At: now.Add(-25 * time.Hour), Entries: 3}, nil),
	} {
		if w := diskTrimWords(n, now); w != "" {
			t.Errorf("%s: %q", name, w)
		}
	}
}

// When the disk is near the floor and the step did not run, kran status says
// why and names the setting (SPEC §6.2).
func TestStatusSaysWhyTheBuildCacheStepDidNotRun(t *testing.T) {
	now := time.Date(2026, 12, 2, 5, 0, 0, 0, time.UTC)
	node := func(bc *proto.BuildCacheTrim) proto.NodeState {
		return proto.NodeState{Info: proto.NodeInfo{Name: "gx10", Runtimes: []proto.Runtime{{Kind: proto.RuntimeContainer, BuildCacheTrim: bc}}}}
	}
	w := diskTrimWords(node(&proto.BuildCacheTrim{At: now.Add(-time.Minute), Off: true, Shared: true}), now)
	if !strings.Contains(w, "not kran's own") || !strings.Contains(w, `runtime.container.build_cache_trim = "on"`) {
		t.Errorf("shared: %q", w)
	}
	w = diskTrimWords(node(&proto.BuildCacheTrim{At: now.Add(-time.Minute), Off: true}), now)
	if !strings.Contains(w, `runtime.container.build_cache_trim is "off"`) {
		t.Errorf("off: %q", w)
	}
}
