//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stopProc ends a kran run the way Ctrl-C does and waits until it exited.
func stopProc(p *cliProc) {
	if !p.exited() {
		p.signal(syscall.SIGINT)
	}
	p.wait()
}

// TestE2EFlagIsACeilingAcrossVersions (SPEC §6.6), real binaries: job A
// asks with --mem for all but 4 GiB of what b has free; its command ran
// once before and used almost nothing. Job B asks for half of what b had
// free. Where a and b run this version, A is booked at what its command
// was measured to need, so B starts beside A. Where either runs an older
// kran (KRAN_E2E_OLD_BIN), A is booked at its flag and B waits, as before.
func TestE2EFlagIsACeilingAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
		fits       bool
	}{
		{"new-origin-new-node", false, false, true},
		{"new-origin-old-node", false, true, false},
		{"old-origin-new-node", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.aOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			var free int64
			for _, n := range c.node("b").statusJSON().Nodes {
				if n.Info.Name == "b" {
					free = n.Free.Mem
				}
			}
			const gib = int64(1) << 30
			askA, askB := free/gib-4, free/gib/2
			if askB < 8 {
				t.Skipf("b has only %d GiB free; the cell needs at least 16", free/gib)
			}
			hold := filepath.Join(c.base, "hold")
			cmdA := fmt.Sprintf(`echo a-started; while [ -e %s ]; do sleep 0.2; done`, hold)
			// The first run of A's command: it ends at once and teaches
			// kran what it needs.
			if r := a.kran(runOpts{dir: repo, timeout: 2 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askA), "--sh", cmdA); r.code != 0 {
				t.Fatalf("the first run of A: %s", r)
			}
			if err := os.WriteFile(hold, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(hold)
			pa := a.startKran(runOpts{dir: repo, timeout: 6 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askA), "--sh", cmdA)
			defer stopProc(pa)
			if !pa.waitStdout("a-started", 2*time.Minute) {
				t.Fatalf("A did not start: %s", pa.stderr.String())
			}
			pb := a.startKran(runOpts{dir: repo, timeout: 4 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askB), "--sh", `echo "on=${KRAN_NODE:-here}"`)
			defer stopProc(pb)
			started := pb.waitStdout("on=b", 90*time.Second)
			t.Logf("A asks %d GiB of %d GiB free; B (%d GiB) started beside it: %v; B said: %s", askA, free/gib, askB, started, strings.TrimSpace(pb.stderr.String()))
			if started != tc.fits {
				t.Fatalf("B started beside A: %v, want %v", started, tc.fits)
			}
			if tc.fits {
				for _, j := range a.jobsJSON() {
					if j.State == "running" && strings.Contains(j.Spec.Shell, "a-started") {
						if !strings.Contains(j.Estimate.Source, "capped by flag") || j.Alloc.Mem >= askA*gib {
							t.Errorf("A: source %q booked %d GiB, want booked below its %d GiB flag", j.Estimate.Source, j.Alloc.Mem/gib, askA)
						}
					}
				}
			}
		})
	}
}
