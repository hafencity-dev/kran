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
