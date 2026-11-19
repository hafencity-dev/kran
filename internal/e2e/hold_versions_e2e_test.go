//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestE2EHeldRoomAcrossVersions: b holds (when it runs this version) more
// CPUs than it has for jobs labelled class=ci, so no other job fits there;
// c takes anything; a is the origin. Each of a and b is this version or an
// older one (KRAN_E2E_OLD_BIN). A job outside the class never runs on a b
// that holds room back from it and does not loop; a job of the class runs
// on b when its origin says its labels.
func TestE2EHeldRoomAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
	}{
		{"new-origin-new-node", false, false},
		{"old-origin-new-node", true, false},
		{"new-origin-old-node", false, true},
		{"old-origin-old-node", true, true},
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
			} else {
				opts["b"] = nodeOpts{AcceptExtra: "[accept.hold]\ncpus = 1000\nmem = \"1GiB\"\nfor = [\"class=ci\"]"}
			}
			holds := !tc.bOld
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
			for i := 0; i < 3; i++ {
				r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--remote", "--"}, where...)...)
				t.Logf("a: --remote #%d: exit %d on %q (%s) %s", i, r.code, ran(r), r.dur.Round(time.Second), strings.TrimSpace(string(r.stderr)))
				if r.code != 0 {
					t.Fatalf("--remote: %s", r)
				}
				if holds && ran(r) == "b" {
					t.Fatal("a job outside the class ran on b, which holds its room back")
				}
			}
			args := append([]string{"run", "--no-fallback", "-n", "b", "--label", "class=ci", "--"}, where...)
			if !holds || !tc.aOld {
				r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, args...)
				t.Logf("a: class=ci -n b: exit %d on %q (%s) %s", r.code, ran(r), r.dur.Round(time.Second), strings.TrimSpace(string(r.stderr)))
				if r.code != 0 || ran(r) != "b" {
					t.Fatalf("a job of the class on b: %s", r)
				}
			} else {
				// An origin older than §6.11 does not say the job's labels:
				// b judges it as outside the class and refuses it as busy;
				// pinned, it waits for room and says why, as on a full
				// machine. An older origin that already says them (the
				// KRAN_E2E_OLD_BIN of this round does) has its class job
				// admitted, as a newer one does. Either is right; anything
				// else is not.
				p := a.startKran(runOpts{dir: repo, timeout: 90 * time.Second}, args...)
				waited := poll(30*time.Second, func() bool {
					return strings.Contains(p.stderr.String(), "back for jobs with class=ci") || p.exited()
				}) && !p.exited()
				p.cmd.Process.Signal(syscall.SIGINT)
				r := p.wait()
				switch {
				case waited && ran(r) == "":
					t.Logf("a (older, no labels): class=ci -n b: waited and was interrupted: exit %d\n%s", r.code, r.stderr)
				case !waited && r.code == 0 && ran(r) == "b":
					t.Logf("a (older, says labels): class=ci -n b: ran on b as a job of the class\n%s", r.stderr)
				default:
					t.Fatalf("an older origin's pinned job on b: %s", r)
				}
			}
			a.waitIdle(30 * time.Second)
		})
	}
}
