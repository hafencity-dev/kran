//go:build linux

package daemon

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestSliceMax(t *testing.T) {
	const G = int64(1 << 30)
	cases := []struct{ cur, avail, total, reserve, want int64 }{
		{0, 100 * G, 120 * G, 8 * G, 92 * G},
		{10 * G, 100 * G, 120 * G, 8 * G, 102 * G},
		{50 * G, 100 * G, 120 * G, 8 * G, 112 * G}, // capped at total − reserve
		{0, 4 * G, 120 * G, 8 * G, G},              // floor
	}
	for _, c := range cases {
		if got := sliceMax(c.cur, c.avail, c.total, c.reserve); got != c.want {
			t.Errorf("sliceMax(%d,%d,%d,%d) = %d, want %d", c.cur/G, c.avail/G, c.total/G, c.reserve/G, got/G, c.want/G)
		}
	}
}

func TestSliceRefreshSkipsSmallChanges(t *testing.T) {
	var calls []string
	s := &systemdSlice{reserve: 8 << 30, logf: t.Logf, available: true,
		run: func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "set-property" {
				calls = append(calls, strings.Join(args, " "))
			}
			if args[0] == "show" {
				return "/user.slice/kran.slice", nil
			}
			return "", nil
		},
		readFile: func(string) ([]byte, error) { return []byte("0\n"), nil },
	}
	avail := int64(40 << 30)
	s.meminfo = func() (int64, int64, error) { return 64 << 30, avail, nil }
	s.Refresh()
	avail += 10 << 20 // tiny change: no systemd call
	s.Refresh()
	avail += 1 << 30
	s.Refresh()
	if len(calls) != 2 || !strings.Contains(calls[0], "MemoryMax=34359738368") || !strings.Contains(calls[0], "MemoryHigh=infinity") {
		t.Fatalf("calls %q", calls)
	}
}

func TestParseMeminfo(t *testing.T) {
	total, avail, err := parseMeminfo([]byte("MemTotal:       131072 kB\nMemFree: 1 kB\nMemAvailable:    65536 kB\n"))
	if err != nil || total != 131072*1024 || avail != 65536*1024 {
		t.Fatalf("%d %d %v", total, avail, err)
	}
}

// A reserve set with `kran reserve` (SPEC §6.13) changes the slice's limit
// at the next refresh, however small the change.
func TestSliceFollowsTheReserve(t *testing.T) {
	var calls []string
	s := &systemdSlice{reserve: 8 << 30, logf: t.Logf, available: true,
		run: func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "set-property" {
				calls = append(calls, args[3])
			}
			return "", nil
		},
		readFile: func(string) ([]byte, error) { return []byte("0\n"), nil },
	}
	s.meminfo = func() (int64, int64, error) { return 64 << 30, 40 << 30, nil }
	s.Refresh()
	s.SetReserve(8<<30 + 1<<20)
	s.Refresh()
	if len(calls) != 2 || calls[0] != "MemoryMax=34359738368" || calls[1] != "MemoryMax=34358689792" {
		t.Fatalf("calls %q", calls)
	}
	var _ reserveSlice = s
}

// Review B3 and round 2 R1: a raised reserve never lowers kran.slice's
// MemoryMax under the jobs in it: it stays at the limit in force before the
// rise, so they can still grow (here from 20 to 24 GiB), and falls only as
// they end, to their use plus as much again at most, until the new
// reserve's figure is reached.
func TestSliceRaisedReserveNeverCutsRunningJobs(t *testing.T) {
	var calls []string
	cur, avail := int64(20<<30), int64(16<<30)
	s := &systemdSlice{reserve: 8 << 30, logf: t.Logf, available: true,
		run: func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "set-property" {
				calls = append(calls, args[3])
			}
			if args[0] == "show" {
				return "/user.slice/kran.slice", nil
			}
			return "", nil
		},
		readFile: func(string) ([]byte, error) { return []byte(fmt.Sprintf("%d\n", cur)), nil },
	}
	s.meminfo = func() (int64, int64, error) { return 64 << 30, avail, nil }
	want := func(g int64) string { return fmt.Sprintf("MemoryMax=%d", g) }
	s.Refresh() // 20 + 16 - 8
	s.SetReserve(32 << 30)
	s.Refresh() // 20 + 16 - 32 = 4 GiB, but the jobs use 20: the limit stays 28
	cur, avail = 24<<30, 12<<30
	s.Refresh() // they grow to 24: still 28 (review R1: room to grow)
	cur, avail = 10<<30, 26<<30
	s.Refresh() // they ended down to 10: 10 + its 8 of headroom = 18
	cur, avail = 2<<30, 34<<30
	s.Refresh() // 2 + 2 = 4, the new figure (2 + 34 - 32)
	exp := []string{want(28 << 30), want(28 << 30), want(18 << 30), want(4 << 30)}
	if strings.Join(calls, " ") != strings.Join(exp, " ") {
		t.Fatalf("MemoryMax %q, want %q", calls, exp)
	}
}
