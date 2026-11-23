//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2ENodeEnvAllowList: b lets in only the forwarded variables its
// accept.env_allow lists (plus kran's own); c has no list and keeps the
// default. A job from a sees on b only the listed names, the client is told
// which names b dropped (never their values), and on c the job sees them
// all. An older origin (KRAN_E2E_OLD_BIN) gets the same drop on b, without
// the notice.
func TestE2ENodeEnvAllowList(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	const value = "v4lue-that-must-not-show"
	show := `echo "on=${KRAN_NODE:-here} keep=${KEEP_ME:-} pre=${LKX_ONE:-} drop=${PLANE_COOKIE_X:-} goflags=${GOFLAGS:-} owner=${KRAN_OWNER:-} lang=${LANG:-}"`
	env := []string{"KEEP_ME=1", "LKX_ONE=2", "PLANE_COOKIE_X=" + value, "GOFLAGS=-trimpath", "LANG=C.UTF-8"}
	for _, tc := range []struct {
		name string
		aOld bool
	}{{"new-origin", false}, {"old-origin", true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.aOld && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{"b": {AcceptExtra: `env_allow = ["KEEP_ME", "GOFLAGS", "LKX_*", "GORACE"]`}}
			if tc.aOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b", "c"}, opts)
			a := c.node("a")
			repo := makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})

			r := a.kran(runOpts{dir: repo, env: env, clean: true, timeout: 90 * time.Second}, "run", "--no-fallback", "-n", "b", "--", "sh", "-c", show)
			t.Logf("a -> b: %s", r)
			out := string(r.stdout)
			if r.code != 0 || !strings.Contains(out, "on=b ") {
				t.Fatalf("job on b: %s", r)
			}
			for _, want := range []string{"keep=1 ", "pre=2 ", "drop= ", "goflags=-trimpath ", "owner=human:e2e ", "lang=C.UTF-8"} {
				if !strings.Contains(out, want) {
					t.Errorf("on b: missing %q in %q", want, out)
				}
			}
			if strings.Contains(string(r.stderr), value) || strings.Contains(out, value) {
				t.Errorf("the dropped variable's value shows: %s", r)
			}
			notice := "the job runs there without PLANE_COOKIE_X"
			if tc.aOld {
				if strings.Contains(string(r.stderr), notice) {
					t.Errorf("an older origin cannot know the notice: %s", r)
				}
			} else if !strings.Contains(string(r.stderr), notice) || !strings.Contains(string(r.stderr), "accept.env_allow") {
				t.Errorf("the client is not told which names b dropped: %q", r.stderr)
			}
			if !strings.Contains(c.node("b").daemonLog(), "not in accept.env_allow: PLANE_COOKIE_X") {
				t.Errorf("b's log does not name the dropped variable")
			}
			if strings.Contains(c.node("b").daemonLog(), value) {
				t.Errorf("b's log shows the dropped variable's value")
			}

			r = a.kran(runOpts{dir: repo, env: env, clean: true, timeout: 90 * time.Second}, "run", "--no-fallback", "-n", "c", "--", "sh", "-c", show)
			t.Logf("a -> c: %s", r)
			if r.code != 0 || !strings.Contains(string(r.stdout), "on=c ") || !strings.Contains(string(r.stdout), "drop="+value) {
				t.Fatalf("a machine without accept.env_allow keeps the default: %s", r)
			}
			if strings.Contains(string(r.stderr), "accept.env_allow") {
				t.Errorf("a notice for c, which drops nothing: %q", r.stderr)
			}
			a.waitIdle(30 * time.Second)
		})
	}
}
