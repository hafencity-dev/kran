package execenv

import (
	"slices"
	"strings"
	"testing"
)

// A step's container reaches the guest through exactly two bind mounts, the
// cgroup2 root and /proc/sys/vm, as root with no capability, no network and
// a read-only root of its own; never --privileged, never a capability
// added, never a pull.
func TestVMReturnContainerHoldsNoPrivilege(t *testing.T) {
	m := newTestEnv(t).m
	args := m.vmReturnArgs(3<<30, true)
	for _, a := range args {
		flag, _, _ := strings.Cut(a, "=")
		if slices.Contains([]string{"--privileged", "--cap-add", "--pid", "--ipc", "--userns", "--volume", "-v", "--device", "--cgroupns"}, flag) ||
			strings.Contains(a, "docker.sock") || strings.Contains(a, "unconfined") {
			t.Errorf("the step's container carries %q: %q", a, args)
		}
	}
	for _, want := range [][]string{
		{"--cap-drop", "ALL"}, {"--security-opt", "no-new-privileges"}, {"--network", "none"}, {"--user", "0:0"},
		{"--label", "kran.role=memreturn"}, {"--label", "kran.ns=" + m.ns}, {"--name", m.vmReturnName()},
	} {
		if !slices.Contains(pairsOf(args, want[0]), want[1]) {
			t.Errorf("missing %s %s in %q", want[0], want[1], args)
		}
	}
	for _, flag := range []string{"--rm", "--read-only", "--pull=never"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing %s in %q", flag, args)
		}
	}
	mounts := pairsOf(args, "--mount")
	wantMounts := []string{"type=bind,src=/sys/fs/cgroup,dst=/kran/host/cgroup", "type=bind,src=/proc/sys/vm,dst=/kran/host/vm"}
	if !slices.Equal(mounts, wantMounts) {
		t.Errorf("mounts = %q, want %q", mounts, wantMounts)
	}
	if n := len(args); args[n-3] != "sh" || args[n-2] != "3221225472" || args[n-1] != "1" {
		t.Errorf("script arguments = %q, want sh 3221225472 1", args[n-3:])
	}
	if got := m.vmReturnArgs(-5, false); got[len(got)-2] != "0" || got[len(got)-1] != "0" {
		t.Errorf("a negative reclaim must ask for none and no compaction: %q", got[len(got)-3:])
	}
}

func pairsOf(args []string, flag string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestParseVMReturn(t *testing.T) {
	for in, want := range map[string]VMReturn{
		"1073741824 9663676416 ok compacted\n": {FreeBefore: 1 << 30, FreeAfter: 9 << 30, Compacted: true},
		"100 200 short no":                     {FreeBefore: 100, FreeAfter: 200, Short: true},
	} {
		got, err := parseVMReturn(in)
		if err != nil || got != want {
			t.Errorf("parseVMReturn(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "1 2 ok", "x 2 ok no", "1 2 maybe no", "1 2 ok yes", "sh: can't create /kran/host/vm/compact_memory: Read-only file system"} {
		if _, err := parseVMReturn(bad); err == nil {
			t.Errorf("parseVMReturn(%q) took it for a result", bad)
		}
	}
}
