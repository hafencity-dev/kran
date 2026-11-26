//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestE2EBookByUseAcrossVersions (SPEC §6.3, R4), real binaries; b lends
// CPUs and memory. Job A asks with --mem for all but 4 GiB of what b has
// free, has no learned need and uses almost nothing; once it has been
// measured for its warm-up, this version books it at what it shows. Job B
// asks for half of what b had free: beside A's ask it would run on lent
// memory, so it starts only where both sides book by use and its caller
// lets kran start it again (--rerun-evicted). Without that, against an
// older node (KRAN_E2E_OLD_BIN: it does not say mem_by_use, so this origin
// counts A's memory at its ask) and from an older origin (it sends no
// rerun, so this node never places its jobs on lent memory), B waits
// beside A while A runs.
func TestE2EBookByUseAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
		rerun      bool
		starts     bool
	}{
		{"new-new-rerun", false, false, true, true},
		{"new-new-no-rerun", false, false, false, false},
		{"new-origin-old-node", false, true, true, false},
		{"old-origin-new-node", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.aOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			// mem_asks 4: the ask bound stays out of the way; what decides
			// is whether B may run on lent memory.
			lend := "lend = [\"cpus\", \"mem\"]\nmem_asks = 4.0"
			opts := map[string]nodeOpts{"b": {AcceptExtra: lend}}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old, AcceptExtra: lend}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			var free, capacity int64
			for _, n := range c.node("b").statusJSON().Nodes {
				if n.Info.Name == "b" {
					free, capacity = n.Free.Mem, n.Capacity.Mem
				}
			}
			const gib = int64(1) << 30
			// A fits b's live memory; B fits it beside what A shows, and A's
			// and B's asks together exceed what kran may book on b: B would
			// run on lent memory.
			freeG, capG := free/gib, capacity/gib
			askA, askB := freeG-3, freeG-3
			if askA+askB <= capG || askB < 2 {
				t.Skipf("b has %d of %d GiB free; the cell needs more than half of it free", freeG, capG)
			}
			hold := filepath.Join(c.base, "hold")
			if err := os.WriteFile(hold, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(hold)
			// A works (a shell loop, about one CPU): a job that reads idle
			// keeps its memory ask (SPEC §6.3, an idle reading is no
			// measurement).
			cmdA := fmt.Sprintf(`echo a-started; i=0; while [ -e %s ]; do i=$((i+1)); done`, hold)
			pa := a.startKran(runOpts{dir: repo, timeout: 8 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askA), "--sh", cmdA)
			defer stopProc(pa)
			if !pa.waitStdout("a-started", 2*time.Minute) {
				t.Fatalf("A did not start: %s", pa.stderr.String())
			}
			// A's warm-up (two minutes of readings): on a node of this
			// version its booking falls to what it shows; on an older one
			// it stays (no learned need), and then the deadline ends the
			// wait.
			var bAtA proto.NodeState
			shrunk := false
			deadline := time.Now().Add(3 * time.Minute)
			for time.Now().Before(deadline) && !shrunk {
				time.Sleep(2 * time.Second)
				for _, n := range a.statusJSON().Nodes {
					if n.Info.Name == "b" {
						bAtA = n
					}
				}
				shrunk = bAtA.Booked != nil && bAtA.Booked.Mem < bAtA.Allocated.Mem/2
			}
			t.Logf("b as a sees it: allocated %+v booked %+v mem_by_use %v (A asked %d GiB of %d free)", bAtA.Allocated, bAtA.Booked, bAtA.MemByUse, askA, free/gib)
			if !tc.bOld && !shrunk {
				t.Fatalf("A's memory booking did not follow its use on b: %+v", bAtA.Booked)
			}
			args := []string{"run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askB)}
			if tc.rerun {
				args = append(args, "--rerun-evicted")
			}
			args = append(args, "--sh", `echo "on=${KRAN_NODE:-here}"`)
			pb := a.startKran(runOpts{dir: repo, timeout: 4 * time.Minute}, args...)
			defer stopProc(pb)
			started := pb.waitStdout("on=b", time.Minute)
			t.Logf("B (%d GiB) beside A, --rerun-evicted %v: started %v; B said: %s", askB, tc.rerun, started, strings.TrimSpace(pb.stderr.String()))
			if started != tc.starts {
				t.Fatalf("B started beside A: %v, want %v", started, tc.starts)
			}
			if !tc.starts {
				// It waits, and says so (review A, N6), not merely "not
				// started yet".
				if !strings.Contains(pb.stderr.String(), "waiting:") {
					t.Fatalf("B did not start, yet says no wait: %s", pb.stderr.String())
				}
				if pa.exited() {
					t.Fatalf("A ended early: %s", pa.stderr.String())
				}
				if tc.name == "new-new-no-rerun" && !strings.Contains(pb.stderr.String(), "rerun-evicted") {
					t.Fatalf("B's waiting line does not say why: %s", pb.stderr.String())
				}
			}
		})
	}
}
