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

// raisedSlice is kran.slice with jobs whose use (cur), the machine's
// available memory (avail) and the slice's jobs (jobs) the test sets.
func raisedSlice(t *testing.T, cur, avail *int64, jobs *[]string, calls *[]string) *systemdSlice {
	s := &systemdSlice{reserve: 8 << 30, logf: t.Logf, available: true,
		run: func(ctx context.Context, args ...string) (string, error) {
			if args[0] == "set-property" {
				*calls = append(*calls, args[3])
			}
			if args[0] == "show" {
				return "/user.slice/kran.slice", nil
			}
			return "", nil
		},
		readFile: func(string) ([]byte, error) { return []byte(fmt.Sprintf("%d\n", *cur)), nil },
		jobs:     func(string) []string { return *jobs },
	}
	s.meminfo = func() (int64, int64, error) { return 64 << 30, *avail, nil }
	return s
}

func maxes(gs ...int64) string {
	var out []string
	for _, g := range gs {
		out = append(out, fmt.Sprintf("MemoryMax=%d", g))
	}
	return strings.Join(out, " ")
}

// Review B3, rounds 2 and 3 R1: a raised reserve never lowers kran.slice's
// MemoryMax under the jobs in it: it stays at the limit in force before the
// rise, so they can still grow (here from 20 to 24 GiB). It falls only as
// their use falls, to their use plus the whole room the old limit left
// them (8 GiB), and goes once none of the jobs that ran at the rise is
// left: then new jobs meet the reserve's figure.
func TestSliceRaisedReserveNeverCutsRunningJobs(t *testing.T) {
	var calls []string
	cur, avail, jobs := int64(20<<30), int64(16<<30), []string{"kran-local-a.scope"}
	s := raisedSlice(t, &cur, &avail, &jobs, &calls)
	s.Refresh() // 20 + 16 - 8
	s.SetReserve(32 << 30)
	s.Refresh() // 20 + 16 - 32 = 4 GiB, but the jobs use 20: the limit stays 28
	cur, avail = 24<<30, 12<<30
	s.Refresh() // they grow to 24: still 28
	cur, avail = 10<<30, 26<<30
	s.Refresh() // their use falls to 10: 10 + 8 of headroom = 18
	cur, avail, jobs = 2<<30, 34<<30, nil
	s.Refresh() // they ended: 2 + 34 - 32 = 4, the new figure
	if got, want := strings.Join(calls, " "), maxes(28<<30, 28<<30, 18<<30, 4<<30); got != want {
		t.Fatalf("MemoryMax %q, want %q", got, want)
	}
}

// Review round 3 R1: a job that more than doubles after the rise keeps
// growing. It used 2 GiB under a limit of 20 GiB when the reserve rose: a
// compile, then a link that needs 12 GiB. The limit stays 20 GiB while it
// runs (as much again as it used, 4 GiB, would have ended the link), and
// goes to the reserve's figure once it ended.
func TestSliceRaisedReserveLetsAJobMoreThanDouble(t *testing.T) {
	var calls []string
	cur, avail, jobs := int64(2<<30), int64(26<<30), []string{"kran-local-link.scope"}
	s := raisedSlice(t, &cur, &avail, &jobs, &calls)
	s.Refresh() // 2 + 26 - 8 = 20
	s.SetReserve(32 << 30)
	s.Refresh() // 2 + 26 - 32 < 1 GiB, but the job keeps 20
	cur, avail = 6<<30, 22<<30
	s.Refresh() // the compile at 6: still 20
	cur, avail = 12<<30, 16<<30
	s.Refresh() // the link at 12: still 20
	cur, avail, jobs = 0, 28<<30, nil
	s.Refresh() // it ended: 0 + 28 - 32: the floor of 1 GiB
	if got, want := strings.Join(calls, " "), maxes(20<<30, 20<<30, 1<<30); got != want {
		t.Fatalf("MemoryMax %q, want %q", got, want)
	}
}
