package oomscore

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// A borrower's score reaches the process and what it starts afterwards.
func TestRaise(t *testing.T) {
	cmd := exec.Command("sh", "-c", "read x; cat /proc/self/oom_score_adj")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := Raise(cmd.Process.Pid, Borrower); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/oom_score_adj")
	if err != nil || strings.TrimSpace(string(b)) != "1000" {
		t.Fatalf("the process's score %q (%v), want 1000", b, err)
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "1000" {
		t.Fatalf("a process it started has %q, want 1000", got)
	}
}

// The order kran sets on native jobs (SPEC §6.3): a borrower, then kran's
// other jobs where memory is lent, then a lender (the last of kran's jobs,
// it gave room away), then the owner's own; where memory is not lent a
// job that neither borrows nor lends keeps the score it inherits.
func TestFor(t *testing.T) {
	for _, tc := range []struct {
		borrower, lender, kept, lending bool
		score                           int
		set                             bool
	}{
		{true, false, false, true, 1000, true}, {true, true, false, true, 1000, true},
		{false, true, false, true, 100, true}, {false, false, false, true, 500, true},
		{false, false, true, true, 50, true}, // firm or hold class where memory is lent (review A, N2)
		{false, false, true, false, 0, false},
		{false, false, false, false, 0, false},
	} {
		if s, ok := For(tc.borrower, tc.lender, tc.kept, tc.lending); s != tc.score || ok != tc.set {
			t.Errorf("borrower %v lender %v kept %v lending %v: %d %v, want %d %v", tc.borrower, tc.lender, tc.kept, tc.lending, s, ok, tc.score, tc.set)
		}
	}
	if !(Borrower > Kran && Kran > Lender && Lender > Kept && Kept > 0) {
		t.Errorf("borrower %d, kran %d, lender %d, kept %d, the owner's own 0: out of order", Borrower, Kran, Lender, Kept)
	}
}

// Raise never lowers a score, also where privilege would allow it: a
// process that has more keeps it.
func TestRaiseNeverLowers(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	if err := Raise(cmd.Process.Pid, Borrower); err != nil {
		t.Fatal(err)
	}
	if err := Raise(cmd.Process.Pid, Lender); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/oom_score_adj")
	if strings.TrimSpace(string(b)) != "1000" {
		t.Fatalf("a borrower raised to 1000 and then asked for 100 has %q", b)
	}
}
