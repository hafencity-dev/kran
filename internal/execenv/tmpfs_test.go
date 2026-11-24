package execenv

import (
	"strings"
	"testing"
	"time"
)

func ptr(n int64) *int64 { return &n }

func TestCtrTmpfsSize(t *testing.T) {
	cases := []struct {
		name string
		mem  int64
		ask  *int64
		want int64
	}{
		{"16 GiB job: capped at 2 GiB", 16 * gib, nil, 2 * gib},
		{"4 GiB job: a quarter", 4 * gib, nil, gib},
		{"8 GiB job: exactly the cap", 8 * gib, nil, 2 * gib},
		{"no memory cap: 2 GiB", 0, nil, 2 * gib},
		{"tiny cap: floor of 4 MiB", 8 << 20, nil, 4 << 20},
		{"override beats the rule", 4 * gib, ptr(3 * gib), 3 * gib},
		{"override may be small", 16 * gib, ptr(64 << 20), 64 << 20},
		{"0 = none", 16 * gib, ptr(0), 0},
		{"0 = none without a cap", 0, ptr(0), 0},
	}
	for _, c := range cases {
		if got := ctrTmpfsSize(c.mem, c.ask); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestCtrTmpfsArg(t *testing.T) {
	got := ctrTmpfsArg(gib)
	for _, want := range []string{"/kran/tmp:", "exec", "mode=1777", "size=1073741824"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "noexec") {
		t.Errorf("%q is noexec", got)
	}
}

func TestParseTmpfsStat(t *testing.T) {
	used, size, err := parseTmpfsStat("4096 2048 512\n")
	if err != nil || size != 4096*2048 || used != 4096*1536 {
		t.Fatalf("%d %d %v", used, size, err)
	}
	for _, bad := range []string{"", "1 2", "a b c", "1 2 -3"} {
		if _, _, err := parseTmpfsStat(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// With an ENOSPC mark, a tmpfs at its cap is "tmpfs full" (and no rerun
// advice); a tmpfs with room leaves the disk to explain; without a mark
// or a tmpfs there is no tmpfs reason.
func TestTmpfsFullReason(t *testing.T) {
	mk := func(enospc bool, tmpfs int64, r tmpfsReading) *supervisor {
		s := &supervisor{spec: superSpec{Node: "n", Tmpfs: tmpfs}, tmpfs: r}
		s.enospc.Store(enospc)
		return s
	}
	full := tmpfsReading{seen: true, used: 1<<30 - 1<<20, size: 1 << 30, at: time.Now()}
	if r := mk(true, 1<<30, full).tmpfsFullReason(); !strings.HasPrefix(r, "tmpfs full: KRAN_TMPFS hit its 1 GiB cap") || strings.Contains(r, "rerun it") {
		t.Errorf("full tmpfs: %q", r)
	}
	roomy := tmpfsReading{seen: true, used: 100 << 20, size: 1 << 30}
	for name, s := range map[string]*supervisor{
		"room left":  mk(true, 1<<30, roomy),
		"no mark":    mk(false, 1<<30, full),
		"no tmpfs":   mk(true, 0, full),
		"never read": mk(true, 1<<30, tmpfsReading{}),
	} {
		if r := s.tmpfsFullReason(); r != "" {
			t.Errorf("%s: %q", name, r)
		}
	}
	// The disk's own reason stays the old one (a rerun may pass).
	s := mk(true, 1<<30, roomy)
	if r := s.diskShortReason(); !strings.HasPrefix(r, "disk short: ") || !strings.Contains(r, "rerun it") {
		t.Errorf("disk short with a roomy tmpfs: %q", r)
	}
}

func TestTmpfsHeldNote(t *testing.T) {
	s := &supervisor{spec: superSpec{Tmpfs: 2 * gib}, tmpfs: tmpfsReading{seen: true, used: gib + gib/2, size: 2 * gib}}
	if n := s.tmpfsHeldNote(); !strings.Contains(n, "held 1.5 GiB of 2 GiB") {
		t.Errorf("note %q", n)
	}
	if n := (&supervisor{spec: superSpec{Tmpfs: gib}}).tmpfsHeldNote(); n != "" {
		t.Errorf("unread: %q", n)
	}
	if n := (&supervisor{tmpfs: tmpfsReading{seen: true, size: 1}}).tmpfsHeldNote(); n != "" {
		t.Errorf("no tmpfs: %q", n)
	}
}

// An OOM-killed job's reason says what its tmpfs held.
func TestMainExitOOMNamesTmpfs(t *testing.T) {
	s := &supervisor{spec: superSpec{Node: "n", MemMax: 4 * gib, Tmpfs: gib}, tmpfs: tmpfsReading{seen: true, used: 900 << 20, size: gib}}
	exit := s.mainExit(stepResult{code: 137, oom: true})
	if !strings.Contains(exit.Reason, "memory cap") || !strings.Contains(exit.Reason, "its tmpfs KRAN_TMPFS held 900 MiB of 1 GiB") {
		t.Errorf("reason %q", exit.Reason)
	}
}
