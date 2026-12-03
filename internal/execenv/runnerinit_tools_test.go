package execenv

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runInitWithFakeMise runs kran-init (runner-init.sh of this tree) in a
// present kran runner image with a fake mise (script) in place of the
// image's, as root with the given environment, then prep (as root, before
// kran-init) and check (as the job, after it) under /bin/sh. It skips
// without Docker or a runner image (no build or pull in tests).
func runInitWithFakeMise(t *testing.T, script string, env []string, prep, check string) string {
	t.Helper()
	dockerTests(t)
	cli := dockerCLIForTests()
	out, err := exec.Command(cli, "images", "--format", "{{.Repository}}:{{.Tag}}").Output()
	if err != nil {
		t.Skipf("docker images: %v", err)
	}
	image := ""
	for _, l := range strings.Fields(string(out)) {
		if strings.HasPrefix(l, "kran-runner:") || strings.HasPrefix(l, "kran-e2e-runner:") {
			image = l
			break
		}
	}
	if image == "" {
		t.Skip("no kran runner image present (no build or pull in tests)")
	}
	initPath, err := filepath.Abs("runner-init.sh")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "mise")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--label", "kran.ns=kran-test",
		"--user", "0", "--entrypoint", "/bin/sh", "-v", initPath + ":/kr-init:ro", "-v", fake + ":/usr/local/bin/mise:ro",
		"-e", "KRAN_INIT_UID=1000", "-e", "KRAN_INIT_GID=1000"}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	// The check writes one stream: Docker carries stdout and stderr apart,
	// so their order in one string is not kept (review of f5cd6a5, F-7).
	args = append(args, image, "-c", prep+"\nexec /bin/sh /kr-init /bin/sh -c \"$0\"", "exec 2>&1\n"+check)
	got, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %q: %v: %s", args, err, got)
	}
	return string(got)
}

// The job's mise settings, as kran gives them to every container job.
var initMiseEnv = []string{
	"MISE_GLOBAL_CONFIG_FILE=/usr/local/lib/kran/mise.toml", "MISE_DATA_DIR=/tmp/kt/mise", "MISE_CACHE_DIR=/tmp/kc/mise",
	"PATH=/usr/local/lib/kran/shims:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
}

// TestRunnerInitShimWorksWithoutTheJobsEnvironment (KRAN_TEST_DOCKER=1): the
// job's shim of a tool runs mise with kran's settings also for a caller that
// gave its child an environment of its own. Found 2026-12-02: a Go test ran
// python3 (found on PATH as the shim) with `cmd.Env = []string{"X=1"}` and
// got "No version is set for shim: python3" from mise; it went red on the
// node where python had been removed by the cache trim (so the go shim did
// not put python's install on the test's PATH) and when the go binary was
// started directly, green elsewhere. The shim was a bare link to mise, which
// knows the job's config only from the environment. A tool the image has
// (python3, /usr/bin/python3) gets the shim too and is still not shadowed in
// /usr/local/bin.
func TestRunnerInitShimWorksWithoutTheJobsEnvironment(t *testing.T) {
	fake := "#!/bin/sh\necho \"ran as $(basename \"$0\") config=${MISE_GLOBAL_CONFIG_FILE:-none} data=${MISE_DATA_DIR:-none}\"\n"
	check := `for b in kranfaketool python3; do
  echo "[$b]"; env -i X=1 /usr/local/lib/kran/shims/$b; echo "rc=$?"
  if [ -f /usr/local/bin/$b ] && grep -q "kran: the job toolchain" /usr/local/bin/$b; then echo "$b in /usr/local/bin"; else echo "$b not in /usr/local/bin"; fi
done
echo "[lookup]"; X=1 sh -c 'command -v python3'`
	s := runInitWithFakeMise(t, fake, append([]string{"KRAN_INIT_SHIMS=kranfaketool python3"}, initMiseEnv...), "", check)
	for _, want := range []string{
		"[kranfaketool]\nran as kranfaketool config=/usr/local/lib/kran/mise.toml data=/tmp/kt/mise\nrc=0\nkranfaketool in /usr/local/bin",
		"[python3]\nran as python3 config=/usr/local/lib/kran/mise.toml data=/tmp/kt/mise\nrc=0\npython3 not in /usr/local/bin",
		"[lookup]\n/usr/local/lib/kran/shims/python3\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
}

// TestRunnerInitShimGoesOnLikeMise (KRAN_TEST_DOCKER=1): when mise has no
// version of a tool for the job (a repo's config says "system", or none is
// set) it runs the next binary of that name on PATH that is not mise itself.
// The job's shim, a wrapper since 2026-12-02, is such a binary and comes
// first: it must go on along PATH as mise would (the image's
// /usr/bin/python3 for python = "system", as with the bare links before),
// also for a caller that cleared the environment (the shell's default PATH),
// and a program there that runs the tool again by PATH in the same process
// ends 127 instead of looping.
func TestRunnerInitShimGoesOnLikeMise(t *testing.T) {
	// The fake mise is mise's fallback: the next NAME on PATH that is not
	// a link to it.
	fake := `#!/bin/sh
n=$(basename "$0")
[ "$n" != mise ] || { echo "No version is set for $2" >&2; exit 1; } # mise which
IFS=:
for d in $PATH; do
  [ -x "$d/$n" ] || continue
  [ "$(readlink -f "$d/$n")" = "$(readlink -f /usr/local/bin/mise)" ] && continue
  exec "$d/$n" "$@"
done
echo "No version is set for shim: $n" >&2; exit 1
`
	prep := `mkdir -p /opt/again && printf '#!/bin/sh\nexec python3 "$@"\n' >/opt/again/python3 && chmod 755 /opt/again/python3`
	check := `echo "[system]"; timeout 10 python3 -c 'print("system python")'; echo "rc=$?"
echo "[cleared]"; env -i timeout 10 /usr/local/lib/kran/shims/python3 -c 'print("cleared")'; echo "rc=$?"
echo "[again]"; PATH=/usr/local/lib/kran/shims:/opt/again:$PATH timeout 10 python3 -c 'print("again")'; echo "rc=$?"
echo "[spelling]"; PATH=/usr/local/lib/kran//shims:/usr/local/lib/kran/shims/.:/usr/bin:/bin timeout 10 python3 -c 'print("system python")'; echo "rc=$?"`
	s := runInitWithFakeMise(t, fake, append([]string{"KRAN_INIT_SHIMS=python3"}, initMiseEnv...), prep, check)
	for _, want := range []string{
		"[system]\nsystem python\nrc=0\n",
		"[cleared]\ncleared\nrc=0\n",
		"[again]\nkran: mise has no python3 for this job\nrc=127\n",
		// kran's shims under another spelling are kran's shims (F-5).
		"[spelling]\nsystem python\nrc=0\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}
}

// TestRunnerInitShimRunsTheJobsToolWhenItRunsItselfAgain
// (KRAN_TEST_DOCKER=1): the real tool, started by mise through the wrapper
// in the same process, runs its own name again by PATH with the shims
// ahead of its install. The wrapper sees itself again in the same process,
// as it does when mise falls back for "system"; it must ask mise which tool
// the job has and run that, not the next one on PATH (review of f5cd6a5,
// F-1: the job's python 3.12 re-exec'ing "python3" got the image's 3.13
// without a word).
func TestRunnerInitShimRunsTheJobsToolWhenItRunsItselfAgain(t *testing.T) {
	fake := `#!/bin/sh
n=$(basename "$0")
if [ "$n" = mise ]; then
  [ "$1 $2" = "which python3" ] && { echo /opt/inst/bin/python3; exit 0; }
  exit 1
fi
exec /opt/inst/bin/$n "$@"
`
	prep := `mkdir -p /opt/inst/bin && cat >/opt/inst/bin/python3 <<'EOF'
#!/bin/sh
if [ -z "${AGAIN:-}" ]; then AGAIN=1 PATH=/usr/local/lib/kran/shims:/usr/bin:/bin exec python3 "$@"; fi
echo "the job's python ($0) after a re-exec"
EOF
chmod 755 /opt/inst/bin/python3`
	check := `echo "[reexec]"; timeout 10 python3 -c 'print("the image python")'; echo "rc=$?"`
	s := runInitWithFakeMise(t, fake, append([]string{"KRAN_INIT_SHIMS=python3"}, initMiseEnv...), prep, check)
	if want := "[reexec]\nthe job's python (/opt/inst/bin/python3) after a re-exec\nrc=0\n"; !strings.Contains(s, want) {
		t.Errorf("output lacks %q:\n%s", want, s)
	}
}

// TestRunnerInitShimRunsAPinNotYetInstalled (KRAN_TEST_DOCKER=1): the
// tool changes into a tree that pins a version this node has not installed
// and runs its own name again by PATH in the same process. `mise which`
// installs nothing and fails there, so the wrapper runs mise once more,
// which installs the pinned version and runs it, as the released 359 did
// (review of 41e93ec, R2-1, probe [k9]: the image's 3.13 ran instead).
func TestRunnerInitShimRunsAPinNotYetInstalled(t *testing.T) {
	// The fake mise resolves the version from ./.pin (else "default"); as
	// a shim it installs that version when it is missing, then runs it;
	// `mise which` names only an installed one.
	fake := `#!/bin/sh
n=$(basename "$0")
v=default; [ -f .pin ] && v=$(cat .pin)
if [ "$n" = mise ]; then
  [ "$1" = which ] && [ -x "/tmp/inst/$v/$2" ] && { echo "/tmp/inst/$v/$2"; exit 0; }
  exit 1
fi
if [ ! -x "/tmp/inst/$v/$n" ]; then
  mkdir -p "/tmp/inst/$v" && printf '#!/bin/sh\necho "python %s"\n' "$v" >"/tmp/inst/$v/$n" && chmod 755 "/tmp/inst/$v/$n"
fi
exec "/tmp/inst/$v/$n" "$@"
`
	prep := `mkdir -p /tmp/inst/default /w && echo 3.10 >/w/.pin && chmod -R 777 /tmp/inst && cat >/tmp/inst/default/python3 <<'EOF'
#!/bin/sh
if [ -z "${AGAIN:-}" ]; then cd /w && AGAIN=1 PATH=/usr/local/lib/kran/shims:/usr/bin:/bin exec python3 -c 'print("the image python")'; fi
echo "python default, again"
EOF
chmod 755 /tmp/inst/default/python3`
	check := `echo "[pin]"; timeout 10 python3; echo "rc=$?"`
	s := runInitWithFakeMise(t, fake, append([]string{"KRAN_INIT_SHIMS=python3"}, initMiseEnv...), prep, check)
	if want := "[pin]\npython 3.10\nrc=0\n"; !strings.Contains(s, want) {
		t.Errorf("output lacks %q:\n%s", want, s)
	}
}

// fakeMiseInstall is a mise whose `install tool@version …` says each tool
// it fetches, makes each install directory
// (MISE_DATA_DIR/installs/<tool>/<version>), fails the tools named in
// FAKE_FAIL like mise does, is silent FAKE_SLOW seconds first, hangs
// ignoring TERM with FAKE_HANG, and logs every call to /tmp/mise-calls.
const fakeMiseInstall = `#!/bin/sh
echo "$*" >>/tmp/mise-calls
[ "$1" = install ] || exit 1
shift
if [ -n "${FAKE_HANG:-}" ]; then trap "" TERM; sleep 120; fi
[ -z "${FAKE_SLOW:-}" ] || sleep "$FAKE_SLOW"
rc=0
for t in "$@"; do
  echo "fetching $t"
  case " ${FAKE_FAIL:-} " in *" ${t%@*} "*) echo "mise ERROR Failed to install core:$t: no download"; rc=1; continue ;; esac
  i="$MISE_DATA_DIR/installs/${t%@*}/${t#*@}"
  mkdir -p "$i" && rm -f "$MISE_CACHE_DIR/${t%@*}/$(basename "$(readlink -f "$i")")/incomplete"
done
exit $rc
`

// TestRunnerInitInstallsTheJobsTools (KRAN_TEST_DOCKER=1): a tool of the
// job's config that this node installed before and the cache trim removed
// (installs/<tool> is there, the version is not) is installed before the
// job's command runs, in one mise call for all such, as the job's user. A
// shim installs only its own tool, and a tool's children get only the
// installed tools on PATH: python removed by the trim was found by a `go
// test` started through the go shim as python's bare shim (2026-12-02). A
// tool never installed on the node is left to its first use (a job that
// needs none of them pays no cold install: review of f5cd6a5, item 1).
// Nothing is called when everything is there or the job names no tools; a
// half install (mise's incomplete marker) counts as missing; a tool that
// cannot be installed is said on one line and the job runs. mise's output is
// passed on as it comes and a silent stretch says itself (F-2); nothing is
// installed when the cache lock was not taken (F-3), and the wait for it
// says itself too; the install is bounded, with a KILL after TERM (F-4).
func TestRunnerInitInstallsTheJobsTools(t *testing.T) {
	check := `echo "cmd: $(cat /tmp/mise-calls 2>/dev/null | tr '\n' ';')"
for d in /tmp/kt/mise/installs/*/*; do [ -d "$d" ] && echo "have ${d#/tmp/kt/mise/installs/} $(stat -c %u "$d")"; done; echo ran`
	tools := "KRAN_INIT_TOOLS=go=1.27.3 python=3.12 node=24.8.0"
	trimmed := "mkdir -p /tmp/kt/mise/installs/go/1.27.3 /tmp/kt/mise/installs/python /tmp/kt/mise/installs/node"
	lockHeld := "mkdir -p /kran/cache && touch /kran/cache/.kran-lock && chmod 644 /kran/cache/.kran-lock && (flock -x /kran/cache/.kran-lock sleep 60 </dev/null >/dev/null 2>&1 &) && sleep 0.5"
	for _, c := range []struct {
		name, prep string
		env        []string
		want, not  []string
		within     time.Duration
	}{
		{name: "trimmed ones in one call", prep: trimmed,
			env: []string{tools},
			want: []string{"cmd: install python@3.12 node@24.8.0;", "have python/3.12 1000", "have node/24.8.0 1000", "have go/1.27.3",
				"kran: installing python@3.12 node@24.8.0 for this job (removed by the cache trim on this node; mise's output follows)",
				"kran: mise: fetching python@3.12\nkran: mise: fetching node@24.8.0\n", "ran"}},
		{name: "never on this node", prep: "mkdir -p /tmp/kt/mise/installs/go/1.27.3 /tmp/kt/mise/installs/python",
			env:  []string{tools},
			want: []string{"cmd: install python@3.12;\n", "have python/3.12 1000", "ran"}, not: []string{"have node", "node@"}},
		{name: "all there", prep: "mkdir -p /tmp/kt/mise/installs/go/1.27.3.4 /tmp/kt/mise/installs/node/24.8.0 && ln -s 1.27.3.4 /tmp/kt/mise/installs/go/1.27.3 && mkdir -p /tmp/kt/mise/installs/python/3.12",
			env:  []string{tools},
			want: []string{"cmd: \n", "ran"}, not: []string{"installing"}},
		{name: "no tools", env: []string{"KRAN_INIT_TOOLS="},
			want: []string{"cmd: \n", "ran"}, not: []string{"installing"}},
		{name: "half install", prep: "mkdir -p /tmp/kt/mise/installs/go/1.27.3 /tmp/kt/mise/installs/python/3.12.16 /tmp/kt/mise/installs/node/24.8.0 /tmp/kc/mise/python/3.12.16 && ln -s 3.12.16 /tmp/kt/mise/installs/python/3.12 && touch /tmp/kc/mise/python/3.12.16/incomplete",
			env:  []string{tools},
			want: []string{"cmd: install python@3.12;", "ran"}, not: []string{"could not install"}},
		{name: "one fails", prep: trimmed,
			env: []string{tools, "FAKE_FAIL=python"},
			want: []string{"cmd: install python@3.12 node@24.8.0;", "have node/24.8.0 1000",
				"kran: could not install python 3.12 for this job; a command that uses it tries again (mise ERROR Failed to install core:python@3.12: no download)\n", "ran"},
			not: []string{"have python", "could not install node"}},
		{name: "silent install says itself", prep: trimmed,
			env:  []string{tools, "FAKE_SLOW=3", "KRAN_INIT_BEAT=1"},
			want: []string{"kran: still installing python@3.12 node@24.8.0 (1 s)", "have python/3.12 1000", "ran"}},
		{name: "lock not taken", prep: trimmed + " && " + lockHeld,
			env: []string{tools, "KRAN_INIT_LOCK_MAX=3", "KRAN_INIT_BEAT=1"},
			want: []string{"kran: waiting for the shared caches (the cache trim holds them; at most 3 s)", "kran: still waiting for the shared caches (1 s)",
				"kran: not installing python@3.12 node@24.8.0 now", "cmd: \n", "ran"},
			not: []string{"have python", "kran: installing"}},
		{name: "bounds read in base 10", prep: trimmed + " && " + lockHeld,
			env:  []string{tools, "KRAN_INIT_LOCK_MAX=08", "KRAN_INIT_BEAT=08"},
			want: []string{"kran: waiting for the shared caches (the cache trim holds them; at most 8 s)", "kran: not installing", "ran"},
			not:  []string{"Illegal number"}},
		{name: "a hung install is cut", prep: trimmed,
			env:  []string{tools, "FAKE_HANG=1", "KRAN_INIT_INSTALL_MAX=2"},
			want: []string{"kran: could not install python 3.12 for this job; a command that uses it tries again (mise did not finish in 2 s)", "ran"},
			// TERM at 2 s, which the fake ignores, the KILL 30 s after.
			within: 60 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			prep := "mkdir -p /tmp/kt/mise /tmp/kc/mise\n" + c.prep + "\nchown -R 1000 /tmp/kt /tmp/kc"
			t0 := time.Now()
			s := runInitWithFakeMise(t, fakeMiseInstall, append(append([]string{"KRAN_INIT_SHIMS=go python3 node"}, initMiseEnv...), c.env...), prep, check)
			if c.within > 0 && time.Since(t0) > c.within {
				t.Errorf("took %s, more than %s", time.Since(t0), c.within)
			}
			for _, w := range c.want {
				if !strings.Contains(s, w) {
					t.Errorf("output lacks %q:\n%s", w, s)
				}
			}
			for _, n := range c.not {
				if strings.Contains(s, n) {
					t.Errorf("output has %q:\n%s", n, s)
				}
			}
		})
	}
}
