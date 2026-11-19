//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2EAcceptRuleAcrossVersions: b refuses jobs labelled lkland=gate
// (when it runs this version; an older b has no rule), c takes anything,
// a is the origin, each of a and b this version or an older one
// (KRAN_E2E_OLD_BIN). A labelled job must never run on a b that refuses
// it, must not loop, and a job pinned to b says why it cannot run there.
func TestE2EAcceptRuleAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name         string
		aOld, bOld   bool
		bRefusesGate bool
	}{
		{"new-origin-new-node", false, false, true},
		{"old-origin-new-node", true, false, true},
		{"new-origin-old-node", false, true, false},
		{"old-origin-old-node", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.aOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{"b": {}}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			bo := nodeOpts{}
			if tc.bOld {
				bo.Bin = old
			} else {
				bo.AcceptExtra = `refuse = ["lkland=gate"]`
			}
			opts["b"] = bo
			c := newCluster(t, []string{"a", "b", "c"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			where := []string{"sh", "-c", `echo "on=${KRAN_NODE:-here}"`}
			ran := func(r result) string {
				for _, l := range strings.Split(string(r.stdout), "\n") {
					if v, ok := strings.CutPrefix(l, "on="); ok {
						return v
					}
				}
				return ""
			}
			// Labelled jobs that must leave a.
			for i := 0; i < 3; i++ {
				r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--remote", "--label", "lkland=gate", "--label", "lkland.side=walls", "--"}, where...)...)
				t.Logf("a: labelled --remote #%d: exit %d on %q (%s) %s", i, r.code, ran(r), r.dur.Round(time.Second), strings.TrimSpace(string(r.stderr)))
				if r.code != 0 {
					t.Fatalf("labelled --remote: %s", r)
				}
				if tc.bRefusesGate && ran(r) == "b" {
					t.Fatalf("a labelled job ran on b, which refuses it")
				}
			}
			// Pinned to b, labelled.
			r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--no-fallback", "-n", "b", "--label", "lkland=gate", "--"}, where...)...)
			t.Logf("a: labelled -n b: exit %d on %q (%s)\n%s", r.code, ran(r), r.dur.Round(time.Second), r.stderr)
			if tc.bRefusesGate {
				if r.code == 0 || ran(r) != "" || !strings.Contains(string(r.stderr), "lkland=gate") {
					t.Fatalf("labelled -n b must fail and name the label: %s", r)
				}
			} else if r.code != 0 || ran(r) != "b" {
				t.Fatalf("an older b takes everything: %s", r)
			}
			// Pinned to b, unlabelled.
			r = a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--no-fallback", "-n", "b", "--"}, where...)...)
			t.Logf("a: unlabelled -n b: exit %d on %q (%s)\n%s", r.code, ran(r), r.dur.Round(time.Second), r.stderr)
			if tc.aOld && tc.bRefusesGate {
				// An older origin does not say the job's labels: b cannot
				// judge and refuses; the job fails at once, no loop.
				if r.code == 0 || !strings.Contains(string(r.stderr), "cannot tell") {
					t.Fatalf("an older origin's job on a ruled b: %s", r)
				}
			} else if r.code != 0 || ran(r) != "b" {
				t.Fatalf("unlabelled -n b: %s", r)
			}
			a.waitIdle(30 * time.Second)
		})
	}
}
