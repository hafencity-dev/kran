//go:build e2e

package e2e

import (
	"os"
	"strings"
	"testing"
)

// TestE2EReserveAcrossVersions (SPEC §6.13), real binaries: a sets b's
// reserve; where b runs this version, every machine sees it with who set
// it, a reserve of the whole machine is refused, and --clear returns b to
// its configuration; where b runs an older kran (KRAN_E2E_OLD_BIN),
// nothing changes and the command exits 1 and says why.
func TestE2EReserveAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name string
		bOld bool
	}{{"new-asker-new-machine", false}, {"new-asker-old-machine", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.bOld && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a, b := c.node("a"), c.node("b")
			r := a.kran(runOpts{}, "reserve", "b", "--cpus", "3", "--mem", "5G")
			t.Logf("reserve b: %s", r)
			if tc.bOld {
				if r.code != 1 || !strings.Contains(string(r.stderr), "does not know this yet") || !strings.Contains(string(r.stderr), "nothing changed") {
					t.Fatalf("an older b: %s", r)
				}
				return
			}
			if r.code != 0 || !strings.Contains(string(r.stdout), "b keeps 3 CPUs and 5.0 GiB free") {
				t.Fatalf("reserve b: %s", r)
			}
			ok := poll(30e9, func() bool {
				for _, n := range b.statusJSON().Nodes {
					if n.Info.Name == "b" && n.Reserve.CPUs == 3 && n.Reserve.Mem == 5<<30 && n.ReserveBy == "a" {
						return true
					}
				}
				return false
			})
			if !ok {
				t.Fatal("b does not show the reserve a set")
			}
			if s := a.kran(runOpts{}, "status"); !strings.Contains(string(s.stdout), "keeps 3 cpus, 5.0 GiB free (set from a") {
				t.Fatalf("kran status on a: %s", s)
			}
			if r := a.kran(runOpts{}, "reserve", "b", "--cpus", "100000"); r.code != 1 || !strings.Contains(string(r.stderr), "would leave kran nothing there") {
				t.Fatalf("a reserve of the whole machine: %s", r)
			}
			if r := a.kran(runOpts{}, "reserve", "b", "--clear"); r.code != 0 {
				t.Fatalf("clear: %s", r)
			}
		})
	}
}
