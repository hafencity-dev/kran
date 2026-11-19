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

// The order kran sets on native jobs: a borrower, then a lender, then
// everything else at the score it inherits (SPEC §6.3).
func TestFor(t *testing.T) {
	for _, tc := range []struct {
		borrower, lender bool
		score            int
		set              bool
	}{{true, false, 1000, true}, {true, true, 1000, true}, {false, true, 100, true}, {false, false, 0, false}} {
		if s, ok := For(tc.borrower, tc.lender); s != tc.score || ok != tc.set {
			t.Errorf("borrower %v lender %v: %d %v, want %d %v", tc.borrower, tc.lender, s, ok, tc.score, tc.set)
		}
	}
	if !(Borrower > Lender && Lender > 0) {
		t.Errorf("borrower %d, lender %d, the owner's own 0: out of order", Borrower, Lender)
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
