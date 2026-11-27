package proto

import "testing"

// The disk free for jobs in a VM is the smaller of the guest's free space
// and the host's free space less VMHostDiskFloor, for a disk file that can
// still grow (SPEC §6.3).
func TestVMDiskRoom(t *testing.T) {
	const gib = int64(1) << 30
	grow := func(free int64) *VMHostDisk {
		return &VMHostDisk{HostFree: free, HostTotal: 926 * gib, Apparent: 220 * gib, Allocated: 172 * gib}
	}
	full := &VMHostDisk{HostFree: 10 * gib, HostTotal: 926 * gib, Apparent: 220 * gib, Allocated: 220 * gib}
	for _, tc := range []struct {
		name                 string
		guest                int64
		guestShort           bool
		host                 *VMHostDisk
		free                 int64
		short, byHost, known bool
	}{
		{"guest only", 46 * gib, false, nil, 46 * gib, false, false, true},
		{"guest short, no host", 3 * gib, true, nil, 3 * gib, true, false, true},
		{"host binds (devmac 2026-11-27)", 46 * gib, false, grow(45 * gib), 15 * gib, false, true, true},
		{"host below its floor", 46 * gib, false, grow(28 * gib), 0, true, true, true},
		{"guest binds", 10 * gib, false, grow(100 * gib), 10 * gib, false, false, true},
		{"fully allocated file: host does not bound", 46 * gib, false, full, 46 * gib, false, false, true},
		{"no guest reading, host read", 0, false, grow(40 * gib), 10 * gib, false, true, true},
		{"nothing read", 0, false, nil, 0, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			free, short, byHost, known := VMDiskRoom(tc.guest, tc.guestShort, tc.host)
			if free != tc.free || short != tc.short || byHost != tc.byHost || known != tc.known {
				t.Fatalf("VMDiskRoom = %d GiB, short %v, by host %v, known %v; want %d GiB, %v, %v, %v",
					free/gib, short, byHost, known, tc.free/gib, tc.short, tc.byHost, tc.known)
			}
		})
	}
}
