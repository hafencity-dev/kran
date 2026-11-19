//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2ESlotsFollowTheMachine (SPEC §6.7): five jobs of one repository,
// pinned to b. Each marks that it started and waits until five have
// started (or a release file appears), so they can all end only if b runs
// five at once; no timing is asserted. Each asks for 0.1 CPU, so that on a
// loaded machine the CPUs never bind before the slots do.
//
//   - b of this version with slots_per_repo = 6: the five run at once.
//   - b of this version with slots_per_repo = 4: four run, the fifth waits
//     and says all 4 slots are in use; released, all five end with 0.
//   - b of an older version (KRAN_E2E_OLD_BIN; it keeps four and does not
//     report slots): the fifth loses the race for a slot, waits in the
//     queue instead of failing with 125, and runs once released.
//   - a of an older version, b of this one with four slots: b's admission
//     refuses the fifth as busy, which the older origin treats as a full
//     machine: the pinned job waits and runs once released.
func TestE2ESlotsFollowTheMachine(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name    string
		aOld    bool
		bOld    bool
		extra   string
		atOnce  bool
		waitMsg string
	}{
		{"new-node-six-slots", false, false, "slots_per_repo = 6", true, ""},
		{"new-node-four-slots", false, false, "slots_per_repo = 4", false, "all 4 workspace slots of this repository on b are in use"},
		{"old-node", false, true, "", false, "workspace slot"},
		{"old-origin", true, false, "slots_per_repo = 4", false, "all 4 workspace slots of this repository on b are in use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.aOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{"b": {AcceptExtra: tc.extra}}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old}
			}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
			marks := filepath.Join(c.base, "marks")
			if err := os.MkdirAll(marks, 0o755); err != nil {
				t.Fatal(err)
			}
			release := filepath.Join(c.base, "release")
			script := fmt.Sprintf(`mktemp %s/s.XXXXXX >/dev/null; i=0; while [ "$(ls %s | wc -l)" -lt 5 ] && [ ! -e %s ]; do sleep 0.2; i=$((i+1)); [ $i -gt 1500 ] && exit 3; done; echo "on=${KRAN_NODE:-here}"`, marks, marks, release)
			var procs []*cliProc
			for i := 0; i < 5; i++ {
				procs = append(procs, a.startKran(runOpts{dir: repo, timeout: 5 * time.Minute}, "run", "--remote", "-n", "b", "--cpus", "0.1", "--sh", script))
			}
			if !tc.atOnce {
				ok := poll(3*time.Minute, func() bool {
					ents, _ := os.ReadDir(marks)
					if len(ents) != 4 {
						return false
					}
					for _, p := range procs {
						if strings.Contains(p.stderr.String(), tc.waitMsg) {
							return true
						}
					}
					return false
				})
				ents, _ := os.ReadDir(marks)
				if !ok {
					for i, p := range procs {
						t.Logf("job %d stderr: %s", i, p.stderr.String())
					}
					t.Fatalf("want four running and the fifth waiting with %q; %d started", tc.waitMsg, len(ents))
				}
				if err := os.WriteFile(release, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for i, p := range procs {
				r := p.wait()
				t.Logf("job %d: exit %d (%s) %s", i, r.code, r.dur.Round(time.Second), strings.TrimSpace(string(r.stderr)))
				if r.code != 0 || !strings.Contains(string(r.stdout), "on=b") {
					t.Errorf("job %d: %s", i, r)
				}
			}
			if ents, _ := os.ReadDir(marks); len(ents) != 5 {
				t.Errorf("%d jobs started, want 5", len(ents))
			}
		})
	}
}
