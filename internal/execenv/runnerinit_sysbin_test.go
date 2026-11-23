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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	check := `for b in kranfaketool sh; do if [ -L /usr/local/bin/$b ]; then echo "$b linked $(readlink /usr/local/bin/$b)"; else echo "$b not linked"; fi; done`
	args := []string{"run", "--rm", "--pull", "never", "--network", "none", "--label", "kran.ns=kran-test",
		"--user", "0", "--entrypoint", "/bin/sh", "-v", initPath + ":/kr-init:ro",
		"-e", "KRAN_INIT_UID=1000", "-e", "KRAN_INIT_GID=1000", "-e", "KRAN_INIT_SHIMS=kranfaketool sh",
		image, "/kr-init", "/bin/sh", "-c", check}
	got, err := exec.CommandContext(ctx, cli, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %q: %v: %s", args, err, got)
	}
	s := string(got)
	if !strings.Contains(s, "kranfaketool linked /usr/local/lib/kran/shims/kranfaketool") {
		t.Errorf("a shimmed tool the image does not have is not linked into /usr/local/bin:\n%s", s)
	}
	if !strings.Contains(s, "sh not linked") {
		t.Errorf("an image binary (sh) is shadowed in /usr/local/bin:\n%s", s)
	}
}
