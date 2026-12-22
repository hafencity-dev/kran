package execenv

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// The VM's disk is given back only where it holds much more than the guest
// uses, at an idle moment, or at once where the host is short of room; a run
// that gave nothing back is not repeated all day.
func TestDiscardDue(t *testing.T) {
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name        string
		d           discardState
		held, used  int64
		short, idle bool
		want        bool
	}{
		{"much held for little, idle", discardState{}, 109 * gib, 42 * gib, false, true, true},
		{"little to gain", discardState{}, 205 * gib, 197 * gib, false, true, false},
		{"the guest's use is not read", discardState{}, 109 * gib, 0, false, true, false},
		{"a job runs, room on the host", discardState{}, 109 * gib, 42 * gib, false, false, false},
		{"a job runs, the host is short", discardState{}, 109 * gib, 42 * gib, true, false, true},
		{"jobs all day", discardState{wanted: ago(13 * time.Hour)}, 109 * gib, 42 * gib, false, false, true},
		{"ran an hour ago", discardState{at: ago(time.Hour), returned: 60 * gib}, 109 * gib, 42 * gib, false, true, false},
		{"ran an hour ago, the host is short", discardState{at: ago(time.Hour), returned: 60 * gib}, 109 * gib, 42 * gib, true, false, true},
		{"gave nothing back, the host is short", discardState{at: ago(time.Hour)}, 109 * gib, 42 * gib, true, false, false},
		{"gave nothing back yesterday", discardState{at: ago(25 * time.Hour)}, 109 * gib, 42 * gib, false, true, true},
	} {
		if got := discardDue(&tc.d, tc.held, tc.used, tc.short, tc.idle, now); got != tc.want {
			t.Errorf("%s: due %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The container has the one capability the kernel asks for and nothing to
// use it on.
func TestDiscardContainerReachesNothingElse(t *testing.T) {
	m := newTestEnv(t).m
	args := m.vmDiscardArgs()
	for _, a := range args {
		flag, _, _ := strings.Cut(a, "=")
		if slices.Contains([]string{"--privileged", "--pid", "--ipc", "--userns", "--volume", "-v", "--device", "--cgroupns"}, flag) ||
			strings.Contains(a, "docker.sock") || strings.Contains(a, "unconfined") || strings.Contains(a, "type=bind") {
			t.Errorf("the container carries %q: %q", a, args)
		}
	}
	if got := pairsOf(args, "--cap-add"); !slices.Equal(got, []string{"SYS_ADMIN"}) {
		t.Errorf("capabilities %q", got)
	}
	if got := pairsOf(args, "--mount"); !slices.Equal(got, []string{"type=volume,src=" + m.ns + "-slots,dst=/kran/slots,readonly"}) {
		t.Errorf("mounts %q", got)
	}
	for _, want := range [][]string{{"--cap-drop", "ALL"}, {"--security-opt", "no-new-privileges"}, {"--network", "none"}, {"--name", m.vmDiscardName()}} {
		if !slices.Contains(pairsOf(args, want[0]), want[1]) {
			t.Errorf("missing %s %s in %q", want[0], want[1], args)
		}
	}
	for _, flag := range []string{"--rm", "--read-only", "--pull=never"} {
		if !slices.Contains(args, flag) {
			t.Errorf("missing %s in %q", flag, args)
		}
	}
}

// A Mac below its floor gets its disk back before kran deletes anything of
// its own there, and nothing is deleted when that was enough.
func TestShortHostGetsTheVMsDiskBackFirst(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	clock := time.Now()
	m.now = func() time.Time { return clock }
	free := 24 * gib
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), free) // 172 GiB held on the Mac
	m.tun.hostFree = func(string) (int64, error) { return free, nil }
	m.tun.dockerDisk = func() (int64, int64, error) { return 120 * gib, 220 * gib, nil } // 100 GiB used
	runs := 0
	m.tun.vmDiscard = func(context.Context) error { runs++; free += 65 * gib; return nil }
	writeJobDir(t, m, "old", clock.Add(-48*time.Hour), 1<<20)

	m.returnVMDisk(context.Background())
	m.trimForHost(context.Background())
	if runs != 1 {
		t.Fatalf("%d runs", runs)
	}
	r := m.hostTrimStatus()
	if r == nil || r.Returned != 65*gib || r.ReturnedAt.IsZero() || !r.At.IsZero() || r.JobDirs != 0 {
		t.Fatalf("status %+v", r)
	}
	if !strings.Contains(te.log.String(), "gave 65 GiB back") {
		t.Errorf("not logged:\n%s", te.log.String())
	}
	m.returnVMDisk(context.Background())
	if runs != 1 {
		t.Error("ran again at once")
	}
	// The owner's measurement window keeps it off as it does the trim.
	clock = clock.Add(48 * time.Hour)
	m.opts.HostTrimOffUntil = clock.Add(time.Hour)
	m.returnVMDisk(context.Background())
	if runs != 1 {
		t.Error("ran in a measurement window")
	}
}

// A run that could not run (the runner image of a kran just upgraded is not
// built yet) says nothing about the hypervisor: it is tried again soon, not
// the next day.
func TestDiscardThatFailedIsTriedAgainSoon(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	clock := time.Now()
	m.now = func() time.Time { return clock }
	free := 40 * gib
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), free)
	m.tun.hostFree = func(string) (int64, error) { return free, nil }
	m.tun.dockerDisk = func() (int64, int64, error) { return 120 * gib, 220 * gib, nil }
	runs, fail := 0, true
	m.tun.vmDiscard = func(context.Context) error {
		runs++
		if fail {
			return errors.New("No such image: kran-runner")
		}
		free += 60 * gib
		return nil
	}
	m.returnVMDisk(context.Background())
	if r := m.hostTrimStatus(); runs != 1 || r != nil {
		t.Fatalf("%d runs, status %+v: a failed run gave nothing back", runs, r)
	}
	clock = clock.Add(time.Minute)
	m.returnVMDisk(context.Background())
	if runs != 1 {
		t.Fatal("tried again at once")
	}
	fail = false
	clock = clock.Add(discardRetry)
	m.returnVMDisk(context.Background())
	if r := m.hostTrimStatus(); runs != 2 || r == nil || r.Returned != 60*gib {
		t.Fatalf("%d runs, status %+v", runs, r)
	}
}
