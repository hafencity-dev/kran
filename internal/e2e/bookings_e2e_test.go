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

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestE2EBookingsAcrossVersions (SPEC §6.3): on b, job A books all but 4
// GiB of what b has free and uses almost nothing; job B needs half of what
// b had free. Without lending B could start beside A only if b's available
// memory grew by that much meanwhile (other programs on the machine move it
// by a few GiB, never by half of it).
// Where bookings follow use (both a and b of this version, b lending), A
// lends what it does not use after its two-minute warm-up and B starts
// beside it while A still runs. Where b keeps every ask (bookings = "ask")
// or either side runs an older kran (KRAN_E2E_OLD_BIN), B waits for A, as
// before: nothing is lent.
// stop ends a kran run the way Ctrl-C does and waits until it exited, so
// nothing outlives the cell.
func stop(p *cliProc) {
	if !p.exited() {
		p.signal(syscall.SIGINT)
	}
	p.wait()
}

func TestE2EBookingsAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
		extra      string
		lends      bool
	}{
		{"new-origin-new-node", false, false, "", true},
		{"new-node-bookings-ask", false, false, `bookings = "ask"`, false},
		{"new-origin-old-node", false, true, "", false},
		{"old-origin-new-node", true, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.aOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{"b": {AcceptExtra: tc.extra}}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			// What b has free for a native job now, as a sees it.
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
			pa := a.startKran(runOpts{dir: repo, timeout: 10 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askA), "--sh", "echo a-started; sleep 600")
			defer stop(pa)
			if !pa.waitStdout("a-started", 2*time.Minute) {
				t.Fatalf("A did not start: %s", pa.stderr.String())
			}
			pb := a.startKran(runOpts{dir: repo, timeout: 6 * time.Minute}, "run", "--remote", "-n", "b", "--mem", fmt.Sprintf("%dG", askB), "--sh", `echo "on=${KRAN_NODE:-here}"`)
			defer stop(pb)
			started := pb.waitStdout("on=b", 4*time.Minute)
			t.Logf("A on b books %d GiB of %d GiB free; B (%d GiB) started beside it: %v; B said: %s", askA, free/gib, askB, started, strings.TrimSpace(pb.stderr.String()))
			if tc.lends {
				if !started {
					t.Fatal("B did not start beside A although A lends what it does not use")
				}
				for _, n := range a.statusJSON().Nodes {
					if n.Info.Name == "b" && (n.Lent == nil || n.Lent.Mem < 10*gib || n.Bookings != proto.BookingsUse) {
						t.Errorf("b's status does not show what A lends: bookings %q lent %+v", n.Bookings, n.Lent)
					}
				}
				return
			}
			if started {
				t.Fatal("B started beside A although nothing may be lent here")
			}
			if pa.exited() {
				t.Fatalf("A ended early: %s", pa.stderr.String())
			}
		})
	}
}
