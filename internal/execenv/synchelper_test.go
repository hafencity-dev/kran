package execenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The sync helper's binary (ensureSync): live on 2026-11-20 a daemon restart
// cut the `docker cp` of the Linux kran binary into the helper short; the
// third of it that arrived passed `test -x`, was never copied again, and
// every sync on that node failed with "no reply from the sync helper" for
// 24 minutes, until the helper container was recreated.

// fakeSyncDocker is a docker CLI stand-in for one running sync helper whose
// file system is dir/ctr. A file dir/cut makes the next `docker cp` copy only
// the first kilobyte and report success, as a copy cut short by a restart
// leaves it; every cp is logged to dir/cps. The helper's apply never answers.
func fakeSyncDocker(t *testing.T, imageTag string) (*dockerEnv, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "ctr", "usr", "local", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
d="` + dir + `"
c="$d/ctr"
case "$1" in
inspect) echo "true ` + imageTag + `"; exit 0 ;;
cp)
  dst="${3#*:}"
  echo "$2 $dst" >> "$d/cps"
  if [ -f "$d/cut" ]; then rm -f "$d/cut"; head -c 1024 "$2" > "$c$dst"; exit 0; fi
  cat "$2" > "$c$dst"; exit 0 ;;
exec)
  shift
  [ "$1" = --user ] && shift 2
  [ "$1" = --interactive ] && { echo apply >> "$d/applies"; exit 1; }
  shift # the container
  case "$1" in
  sha256sum) [ -f "$c$2" ] || { echo "sha256sum: $2: No such file" >&2; exit 1; }; sha256sum "$c$2" | sed "s#$c##"; exit 0 ;;
  rm) rm -f "$c$3"; exit 0 ;;
  chown) exit 0 ;;
  chmod) chmod "$2" "$c$3"; exit 0 ;;
  mv) mv -f "$c$3" "$c$4"; exit 0 ;;
  esac ;;
esac
echo "unexpected: $*" >&2; exit 1
`
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}, ready: true}, dir
}

// syncHelperEnv is a manager on a volume-slot node (as on macOS) with a
// Linux kran binary of 256 KiB and the fake helper running.
func syncHelperEnv(t *testing.T) (*manager, *dockerEnv, string, string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kran-linux")
	b := make([]byte, 256<<10)
	rand.New(rand.NewSource(1)).Read(b)
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}
	te := newTestEnv(t, func(o *Options, tun *tunables) { o.LinuxBinary = bin; tun.forceVolume = true })
	m := te.m
	dk, dir := fakeSyncDocker(t, m.imageTag())
	m.rtMu.Lock()
	m.dk, m.dkReason = dk, ""
	m.runtimes = []proto.Runtime{{Kind: proto.RuntimeContainer, Available: true}}
	m.rtMu.Unlock()
	sum := sha256.Sum256(b)
	return m, dk, dir, hex.EncodeToString(sum[:])
}

func fileSum(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func countLines(p string) int {
	b, _ := os.ReadFile(p)
	return strings.Count(string(b), "\n")
}

// TestSyncHelperBinaryCutShortIsReplaced: a helper binary a cut copy left
// (the right name, a third of the content) is found by its content and
// replaced by the whole binary; no temporary file is left.
func TestSyncHelperBinaryCutShortIsReplaced(t *testing.T) {
	m, dk, dir, sum := syncHelperEnv(t)
	bin := filepath.Join(dir, "ctr", "usr", "local", "bin", "kran-sync-"+sum[:16])
	if err := os.WriteFile(bin, []byte("the first third of it"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureSync(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	if got := fileSum(t, bin); got != sum {
		t.Fatalf("helper binary %s, want the whole binary %s", got, sum)
	}
	if _, err := os.Stat(bin + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary file left: %v", err)
	}
	if n := countLines(filepath.Join(dir, "cps")); n != 1 {
		t.Fatalf("%d copies, want 1", n)
	}
	// Checked once: the next sync does not copy again.
	if err := m.ensureSync(context.Background(), dk); err != nil || countLines(filepath.Join(dir, "cps")) != 1 {
		t.Fatalf("again: %v, copies %d", err, countLines(filepath.Join(dir, "cps")))
	}
}

// TestSyncHelperCopyCutShortIsNeverTakenForWhole: a copy that arrives short
// (and says nothing) is caught before it gets the helper binary's name: the
// start fails with the reason, nothing is left under either name, and the
// next start copies it whole.
func TestSyncHelperCopyCutShortIsNeverTakenForWhole(t *testing.T) {
	m, dk, dir, sum := syncHelperEnv(t)
	bin := filepath.Join(dir, "ctr", "usr", "local", "bin", "kran-sync-"+sum[:16])
	if err := os.WriteFile(filepath.Join(dir, "cut"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := m.ensureSync(context.Background(), dk)
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "not whole") {
		t.Fatalf("a short copy: %v", err)
	}
	for _, p := range []string{bin, bin + ".part"} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s left after a short copy: %v", filepath.Base(p), err)
		}
	}
	if err := m.ensureSync(context.Background(), dk); err != nil || fileSum(t, bin) != sum {
		t.Fatalf("the next start: %v, binary %s", err, fileSum(t, bin))
	}
}

// TestSyncHelperNoReplyChecksTheBinaryAndRetries: a helper that does not
// answer makes kran check its binary again, not only that it runs: a
// binary found broken then is copied again before the one retry.
func TestSyncHelperNoReplyChecksTheBinaryAndRetries(t *testing.T) {
	m, dk, dir, sum := syncHelperEnv(t)
	bin := filepath.Join(dir, "ctr", "usr", "local", "bin", "kran-sync-"+sum[:16])
	if err := m.ensureSync(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	// Broken behind kran's back after it was checked.
	if err := os.WriteFile(bin, []byte("short"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := m.volumeRun(context.Background(), applyReq{Op: "check", Slot: "r/1"}, nil, nil)
	if !errors.Is(err, errNoReply) {
		t.Fatalf("volumeRun: %v, want no reply (the fake never answers)", err)
	}
	if n := countLines(filepath.Join(dir, "applies")); n != 2 {
		t.Fatalf("%d tries, want the first and one retry", n)
	}
	if n := countLines(filepath.Join(dir, "cps")); n != 2 || fileSum(t, bin) != sum {
		t.Fatalf("copies %d, binary %s: the retry did not check and replace the binary", n, fileSum(t, bin))
	}
}
