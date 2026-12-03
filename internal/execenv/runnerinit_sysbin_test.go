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

// TestRunnerInitLinksToolsIntoSystemBin (KRAN_TEST_DOCKER=1): a job's tool
// that the image has nowhere else is also found in /usr/local/bin, so a
// program that looks tools up only in fixed system directories (the land
// worker's hardened tool lookup of the lokalaise repository: go from
// /usr/bin, /bin, /usr/sbin, /sbin, /usr/local/bin) finds the job's go, as
// it does on the origin; a binary the image has (sh) is never shadowed.
// Measured 2026-11-23: product/backend/cmd/lk skipped on every placed run
// ("no go in a fixed system directory"), so the gate and each precheck
// pinned it to gx10, where prechecks waited 9.8 h in total for a heavy slot.
func TestRunnerInitLinksToolsIntoSystemBin(t *testing.T) {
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
	if _, err := os.Stat(initPath); err != nil {
		t.Fatal(err)
	}
	// A fake mise stands in for the image's: the shims point at it, and it
	// says under which name and with which mise settings it was started.
	dir := t.TempDir()
	fake := filepath.Join(dir, "mise")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"ran as $(basename \"$0\") config=${MISE_GLOBAL_CONFIG_FILE:-none} data=${MISE_DATA_DIR:-none}\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// The caller clears the environment (env -i), as a hardened tool
	// runner does: the wrapper still gives mise kran's settings.
	check := `for b in kranfaketool sh; do if [ -f /usr/local/bin/$b ] && grep -q "kran: the job toolchain" /usr/local/bin/$b; then echo "$b placed"; else echo "$b not placed"; fi; done; env -i /usr/local/bin/kranfaketool`
	args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--label", "kran.ns=kran-test",
		"--user", "0", "--entrypoint", "/bin/sh", "-v", initPath + ":/kr-init:ro", "-v", fake + ":/usr/local/bin/mise:ro",
		"-e", "KRAN_INIT_UID=1000", "-e", "KRAN_INIT_GID=1000", "-e", "KRAN_INIT_SHIMS=kranfaketool sh",
		"-e", "MISE_GLOBAL_CONFIG_FILE=/usr/local/lib/kran/mise.toml", "-e", "MISE_DATA_DIR=/kran/tools/mise",
		image, "/kr-init", "/bin/sh", "-c", check}
	got, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %q: %v: %s", args, err, got)
	}
	s := string(got)
	if !strings.Contains(s, "kranfaketool placed") {
		t.Errorf("a shimmed tool the image does not have is not placed in /usr/local/bin:\n%s", s)
	}
	if !strings.Contains(s, "sh not placed") {
		t.Errorf("an image binary (sh) is shadowed in /usr/local/bin:\n%s", s)
	}
	if !strings.Contains(s, "ran as kranfaketool config=/usr/local/lib/kran/mise.toml data=/kran/tools/mise") {
		t.Errorf("/usr/local/bin/kranfaketool under env -i did not run the shim with kran's mise settings:\n%s", s)
	}
}

// TestRunnerInitWrapperSurvivesMissingHome (KRAN_TEST_DOCKER=1): a job whose
// HOME is not a directory still gets its tool from the wrapper. Measured
// 2026-11-24: with HOME=/nonexistent mise dropped its global config, found no
// version of go and ran the next go it found, the wrapper again, so `go
// version -m` ran wrapper, shim, mise, wrapper until the job's timeout (a
// lokalaise suite hung for 30 minutes on every container node). The fake mise
// here blocks the same way when HOME is not a directory; the wrapper must tell mise a
// config root instead, pass HOME on unchanged, and end a loop (the same process
// running the same wrapper again) with 127; a nested call of another process
// is no loop.
func TestRunnerInitWrapperSurvivesMissingHome(t *testing.T) {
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
	script := `#!/bin/sh
[ "$(basename "$0")" != mise ] || exit 1 # mise which: no version
if [ -n "${FAKE_LOOP:-}" ]; then exec /usr/local/bin/$(basename "$0") "$@"; fi
if [ -n "${FAKE_NEST:-}" ]; then FAKE_NEST= /usr/local/bin/$(basename "$0") nested; echo "outer rc=$?"; exit 0; fi
if [ ! -d "$HOME" ] && [ -z "${MISE_GLOBAL_CONFIG_ROOT:-}" ]; then sleep 60; fi
echo "ran as $(basename "$0") home=$HOME root=${MISE_GLOBAL_CONFIG_ROOT:-none}${1:+ $*}"
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// One stream: Docker carries stdout and stderr apart, so their order
	// in one string is not kept (review of f5cd6a5, F-7).
	check := `exec 2>&1; for h in /nonexistent/x /tmp ""; do echo "[$h]"; env -i HOME="$h" timeout 10 /usr/local/bin/kranfaketool; echo "rc=$?"; done; echo "[unset]"; env -i timeout 10 /usr/local/bin/kranfaketool; echo "rc=$?"; echo "[loop]"; env -i HOME=/tmp FAKE_LOOP=1 timeout 10 /usr/local/bin/kranfaketool; echo "rc=$?"; echo "[nest]"; env -i HOME=/tmp FAKE_NEST=1 timeout 10 /usr/local/bin/kranfaketool; echo "rc=$?"`
	args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--label", "kran.ns=kran-test",
		"--user", "0", "--entrypoint", "/bin/sh", "-v", initPath + ":/kr-init:ro", "-v", fake + ":/usr/local/bin/mise:ro",
		"-e", "KRAN_INIT_UID=1000", "-e", "KRAN_INIT_GID=1000", "-e", "KRAN_INIT_SHIMS=kranfaketool",
		image, "/kr-init", "/bin/sh", "-c", check}
	got, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %q: %v: %s", args, err, got)
	}
	s := string(got)
	for _, want := range []string{
		"[/nonexistent/x]\nran as kranfaketool home=/nonexistent/x root=/\nrc=0",
		"[/tmp]\nran as kranfaketool home=/tmp root=none\nrc=0",
		"[]\nran as kranfaketool home= root=/\nrc=0",
		"[unset]\nran as kranfaketool home= root=/\nrc=0",
		"[loop]\nkran: mise has no kranfaketool for this job\nrc=127",
		"[nest]\nran as kranfaketool home=/tmp root=none nested\nouter rc=0\nrc=0",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("wrapper output lacks %q:\n%s", want, s)
		}
	}
}
