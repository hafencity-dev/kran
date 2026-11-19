//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestE2EAcceptRuleAcrossVersions: b refuses jobs labelled class=ci
// (when it runs this version; an older b has no rule), c takes anything,
// a is the origin, each of a and b this version or an older one
// (KRAN_E2E_OLD_BIN). A labelled job must never run on a b that refuses
// it, must not loop, and a job pinned to b says why it cannot run there.
func TestE2EAcceptRuleAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
		bRefuses   bool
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
				bo.AcceptExtra = `refuse = ["class=ci"]`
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
				r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--remote", "--label", "class=ci", "--label", "step=lint", "--"}, where...)...)
				t.Logf("a: labelled --remote #%d: exit %d on %q (%s) %s", i, r.code, ran(r), r.dur.Round(time.Second), strings.TrimSpace(string(r.stderr)))
				if r.code != 0 {
					t.Fatalf("labelled --remote: %s", r)
				}
				if tc.bRefuses && ran(r) == "b" {
					t.Fatalf("a labelled job ran on b, which refuses it")
				}
			}
			// Pinned to b, labelled.
			r := a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--no-fallback", "-n", "b", "--label", "class=ci", "--"}, where...)...)
			t.Logf("a: labelled -n b: exit %d on %q (%s)\n%s", r.code, ran(r), r.dur.Round(time.Second), r.stderr)
			if tc.bRefuses {
				if r.code == 0 || ran(r) != "" || !strings.Contains(string(r.stderr), "class=ci") {
					t.Fatalf("labelled -n b must fail and name the label: %s", r)
				}
			} else if r.code != 0 || ran(r) != "b" {
				t.Fatalf("an older b takes everything: %s", r)
			}
			// Pinned to b, unlabelled.
			r = a.kran(runOpts{dir: repo, timeout: 90 * time.Second}, append([]string{"run", "--no-fallback", "-n", "b", "--"}, where...)...)
			t.Logf("a: unlabelled -n b: exit %d on %q (%s)\n%s", r.code, ran(r), r.dur.Round(time.Second), r.stderr)
			if tc.aOld && tc.bRefuses {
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

// TestE2EAcceptRuleForms: take, pinned_only and an owner term on b, with
// c taking anything, and an older kran given the new keys.
func TestE2EAcceptRuleForms(t *testing.T) {
	where := []string{"sh", "-c", `echo "on=${KRAN_NODE:-here}"`}
	ranOn := func(r result) string {
		for _, l := range strings.Split(string(r.stdout), "\n") {
			if v, ok := strings.CutPrefix(l, "on="); ok {
				return v
			}
		}
		return ""
	}
	run := func(t *testing.T, n *knode, repo string, o runOpts, args ...string) result {
		t.Helper()
		o.dir, o.timeout = repo, 90*time.Second
		r := n.kran(o, append(append([]string{"run"}, args...), append([]string{"--"}, where...)...)...)
		t.Logf("a: kran run %s: exit %d on %q\n%s", strings.Join(args, " "), r.code, ranOn(r), r.stderr)
		return r
	}
	cluster := func(t *testing.T, extra string) (*cluster, *knode, string) {
		c := newCluster(t, []string{"a", "b", "c"}, map[string]nodeOpts{"b": {AcceptExtra: extra}})
		return c, c.node("a"), makeRepo(t, filepath.Join(c.base, "repo"), map[string]string{"f": "x"})
	}
	t.Run("take", func(t *testing.T) {
		_, a, repo := cluster(t, `take = ["class=ci"]`)
		if r := run(t, a, repo, runOpts{}, "--no-fallback", "-n", "b"); r.code == 0 || !strings.Contains(string(r.stderr), "b takes only jobs with class=ci (its accept.take)") {
			t.Fatalf("an unlabelled job pinned to b: %s", r)
		}
		if r := run(t, a, repo, runOpts{}, "--no-fallback", "-n", "b", "--label", "class=ci"); r.code != 0 || ranOn(r) != "b" {
			t.Fatalf("a job of the class on b: %s", r)
		}
	})
	t.Run("pinned_only", func(t *testing.T) {
		_, a, repo := cluster(t, `pinned_only = true`)
		for i := 0; i < 2; i++ {
			if r := run(t, a, repo, runOpts{}, "--remote"); r.code != 0 || ranOn(r) != "c" {
				t.Fatalf("a job that names no machine: %s", r)
			}
		}
		if r := run(t, a, repo, runOpts{}, "--no-fallback", "-n", "b"); r.code != 0 || ranOn(r) != "b" {
			t.Fatalf("a job that names b: %s", r)
		}
	})
	t.Run("owner", func(t *testing.T) {
		_, a, repo := cluster(t, `refuse = ["owner:ci"]`)
		if r := run(t, a, repo, runOpts{owner: "ci:build"}, "--no-fallback", "-n", "b"); r.code == 0 || !strings.Contains(string(r.stderr), "b does not take jobs with owner:ci") {
			t.Fatalf("a ci job pinned to b: %s", r)
		}
		if r := run(t, a, repo, runOpts{}, "--no-fallback", "-n", "b"); r.code != 0 || ranOn(r) != "b" {
			t.Fatalf("a human's job on b: %s", r)
		}
	})
	t.Run("older-kran-given-the-new-keys", func(t *testing.T) {
		old := os.Getenv("KRAN_E2E_OLD_BIN")
		if old == "" {
			t.Skip("KRAN_E2E_OLD_BIN is not set")
		}
		dir := t.TempDir()
		for _, d := range []string{"c", "s", "r", "k"} {
			os.MkdirAll(filepath.Join(dir, d), 0o700)
		}
		os.WriteFile(filepath.Join(dir, "c", "config.toml"), []byte("name = \"old\"\n[accept]\nrefuse = [\"class=ci\"]\nstart_drained = true\n"), 0o600)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, old, "daemon")
		cmd.Env = append(os.Environ(), "KRAN_CONFIG_DIR="+filepath.Join(dir, "c"), "KRAN_STATE_DIR="+filepath.Join(dir, "s"),
			"KRAN_RUNTIME_DIR="+filepath.Join(dir, "r"), "KRAN_CACHE_DIR="+filepath.Join(dir, "k"),
			"KRAN_NO_AUTOSTART=1", "KRAN_NAMESPACE=kran-e2e", "KRAN_NO_HOOK=1")
		out, err := cmd.CombinedOutput()
		t.Logf("older kran daemon with the new keys: %v\n%s", err, out)
		if err == nil || ctx.Err() != nil || !strings.Contains(string(out), "unknown field") {
			t.Fatalf("an older kran must refuse to start with the new keys: %v %s", err, out)
		}
	})
}
