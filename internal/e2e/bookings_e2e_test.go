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

// TestE2EBookingsAcrossVersions (SPEC §6.3): on b, job A asks for all but
// one of the CPUs b has free and uses almost none; job B asks for half of
// them. Without lending B could start beside A only if b's other load fell
// by that much meanwhile.
// Where CPUs are lent (both a and b of this version; the default), A lends
// what it does not use after its two-minute warm-up and B starts beside it
// while A still runs, and b's status says it lends CPUs and books less than
// was asked (and lends memory: accept.real_use_booking, on by default).
// Where b lends no CPUs (lend = []) or either side runs an older
// kran (KRAN_E2E_OLD_BIN), B waits for A, as before. Memory lending is held
// by unit tests: A's memory would already be booked at its measured need
// from its history (SPEC §6.6), so a cell could not tell the two apart.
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
		{"new-node-lends-nothing", false, false, `lend = []`, false},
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
				opts["b"] = nodeOpts{Bin: old, AcceptExtra: ""}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			// What b has free for a native job now, as a sees it.
			var free float64
			for _, n := range c.node("b").statusJSON().Nodes {
				if n.Info.Name == "b" {
					free = n.Free.CPUs
				}
			}
			askA, askB := int(free)-1, (int(free)+1)/2
			if askB < 3 {
				t.Skipf("b has only %.1f CPUs free; the cell needs at least 6", free)
			}
			pa := a.startKran(runOpts{dir: repo, timeout: 10 * time.Minute}, "run", "--remote", "-n", "b", "--cpus", fmt.Sprint(askA), "--mem", "1G", "--sh", "echo a-started; sleep 600")
			defer stop(pa)
			if !pa.waitStdout("a-started", 2*time.Minute) {
				t.Fatalf("A did not start: %s", pa.stderr.String())
			}
			pb := a.startKran(runOpts{dir: repo, timeout: 6 * time.Minute}, "run", "--remote", "-n", "b", "--cpus", fmt.Sprint(askB), "--mem", "1G", "--sh", `echo "on=${KRAN_NODE:-here}"`)
			defer stop(pb)
			started := pb.waitStdout("on=b", 4*time.Minute)
			t.Logf("A on b asks %d of %.1f CPUs free; B (%d CPUs) started beside it: %v; B said: %s", askA, free, askB, started, strings.TrimSpace(pb.stderr.String()))
			if tc.lends {
				if !started {
					t.Fatal("B did not start beside A although A lends the CPUs it does not use")
				}
				for _, n := range a.statusJSON().Nodes {
					if n.Info.Name != "b" {
						continue
					}
					// Memory is lent too: accept.real_use_booking is on by default.
					if !proto.LendsWhat(n.Lends, proto.LendCPUs) || !proto.LendsWhat(n.Lends, proto.LendMem) || n.Booked == nil ||
						n.AskLimit == nil || n.Booked.CPUs >= n.Allocated.CPUs {
						t.Errorf("b's status does not show what A lends: lends %q booked %+v allocated %+v ask_limit %+v", n.Lends, n.Booked, n.Allocated, n.AskLimit)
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
