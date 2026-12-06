package execenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runnerInitScrub is the part of kran-init that takes the job's
// environment away from its root steps, with the file it keeps the
// environment in moved to dir.
func runnerInitScrub(t *testing.T, dir string) string {
	t.Helper()
	const begin, end = "# kran-init env scrub: begin\n", "# kran-init env scrub: end\n"
	i, j := strings.Index(runnerInit, begin), strings.Index(runnerInit, end)
	if i < 0 || j < i {
		t.Fatal("runner-init.sh lost the markers of its env scrub")
	}
	part := runnerInit[i:j]
	if n := strings.Count(part, "/run/kran-job.env"); n != 4 {
		t.Fatalf("the scrub names its file %d times, want 4 (kept, read, handed over, removed)", n)
	}
	return strings.ReplaceAll(part, "/run/kran-job.env", filepath.Join(dir, "job.env"))
}

// kran-init's root steps run without the job's environment (review F1 of
// da68837): after the scrub only kran's KRAN_INIT_* and LANG=C are
// exported, its working directory is /, the values the steps read are
// there as shell variables nobody inherits, and a value that spans lines
// and looks like another export changes nothing of kran-init's own. The
// job's user gets back exactly the environment the job came with, in its
// own working directory, less what kran-init says to drop.
func TestRunnerInitRootPhaseHasACleanEnvironment(t *testing.T) {
	dir := t.TempDir()
	work := filepath.Join(dir, "work dir")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "set -u\nset -f\nkr_warn() { printf 'kran: %s\\n' \"$*\" >&2; }\n" + runnerInitScrub(t, dir) + `
echo "== root"
/usr/bin/env | LC_ALL=C /usr/bin/sort
echo "cwd=$(pwd) home=$HOME lang=$LANG kr_wrap_ok=$([ "${kr_wrap#kr_e=}" != "$kr_wrap" ] && echo yes)"
echo "== job"
PATH=/usr/bin:/bin
kr_handover
exec /bin/sh -c "$kr_wrap" kran-job "$kr_cwd" "unset KRAN_INIT_X;" /bin/sh -c 'if [ -e "$0" ]; then echo KEPT-ENV-STILL-THERE; fi; exec /usr/bin/env' "` + filepath.Join(dir, "job.env") + `"
`
	env := []string{
		"PATH=/usr/bin:/bin", "HOME=/home/alice", "LANG=de_DE.UTF-8", "FOO=bar baz",
		"LOCPATH=/tmp/evil", "GCONV_PATH=/tmp/evil", "GLIBC_TUNABLES=glibc.malloc.check=3",
		"MULTI=one\nexport kr_wrap=evil\nexport PATH=/evil", "QUOTE=it's", "EMPTY=",
		"kr_cwd=/evil", "KRAN_INIT_X=kran", "KRAN_ORIGIN_ROOT=/work",
	}
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = env
	cmd.Dir = work
	b, err := cmd.CombinedOutput()
	out := string(b)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	root, job, ok := strings.Cut(strings.TrimPrefix(out, "== root\n"), "== job\n")
	if !ok {
		t.Fatalf("output:\n%s", out)
	}
	rootLines := strings.Split(strings.TrimSpace(root), "\n")
	last := rootLines[len(rootLines)-1]
	var rootEnv []string
	for _, l := range rootLines[:len(rootLines)-1] {
		if !strings.HasPrefix(l, "PWD=") && !strings.HasPrefix(l, "SHLVL=") && !strings.HasPrefix(l, "_=") {
			rootEnv = append(rootEnv, l)
		}
	}
	if want := []string{"KRAN_INIT_X=kran", "LANG=C"}; !slices.Equal(rootEnv, want) {
		t.Errorf("root steps' environment %q, want %q", rootEnv, want)
	}
	if want := "cwd=/ home=/home/alice lang=C kr_wrap_ok=yes"; last != want {
		t.Errorf("root steps see %q, want %q", last, want)
	}
	jobEnv := strings.TrimSpace(job)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "KRAN_INIT_X" {
			continue
		}
		if !strings.Contains("\n"+jobEnv+"\n", "\n"+kv+"\n") {
			t.Errorf("the job lost %q:\n%s", kv, jobEnv)
		}
	}
	if strings.Contains(jobEnv, "KEPT-ENV-STILL-THERE") {
		t.Error("the kept environment's file is still there when the job runs")
	}
	if _, err := os.Stat(filepath.Join(dir, "job.env")); !os.IsNotExist(err) {
		t.Errorf("the kept environment's file outlived the handover: %v", err)
	}
	if strings.Contains(jobEnv, "KRAN_INIT_X") || !strings.Contains("\n"+jobEnv+"\n", "\nPWD="+work+"\n") || strings.Contains(jobEnv, "OLDPWD") {
		t.Errorf("the job's environment:\n%s", jobEnv)
	}
}

// kran-init unsets its own variables in its shell and, through kr_fix, on
// the job's side: both lists name the same variables.
func TestRunnerInitUnsetsItsVariablesOnBothSides(t *testing.T) {
	var listed, unset []string
	for _, l := range strings.Split(runnerInit, "\n") {
		if v, ok := strings.CutPrefix(l, "kr_inits='"); ok {
			listed = strings.Fields(strings.TrimSuffix(v, "'"))
		}
		if v, ok := strings.CutPrefix(l, "unset KRAN_INIT_ROOTLESS "); ok {
			unset = append([]string{"KRAN_INIT_ROOTLESS"}, strings.Fields(v)...)
		}
	}
	unset = slices.DeleteFunc(unset, func(s string) bool { return s == "LANG" })
	if len(listed) == 0 || !slices.Equal(listed, unset) {
		t.Fatalf("kr_inits %q, unset %q", listed, unset)
	}
}

// The job's last exec is the only one after the handover, which removes
// the kept environment: kran-init calls it right before that exec (both
// the fsync-off and the plain one), and nothing reads the file after it.
func TestRunnerInitHandsOverBeforeTheLastExec(t *testing.T) {
	i := strings.Index(runnerInit, "\nkr_handover\n")
	if i < 0 {
		t.Fatal("runner-init.sh never calls kr_handover")
	}
	rest := runnerInit[i+len("\nkr_handover\n"):]
	if strings.Contains(rest, "/run/kran-job.env") || strings.Contains(rest, "kr_drop ") {
		t.Fatal("something uses the kept environment after the handover")
	}
	if n := strings.Count(rest, `exec "$kr_setpriv"`); n != 2 {
		t.Fatalf("%d execs of the job after the handover, want 2 (fsync off, plain)", n)
	}
	if strings.Contains(runnerInit[:i], `exec "$kr_setpriv"`) {
		t.Fatal("the job is exec'd before the handover")
	}
}
