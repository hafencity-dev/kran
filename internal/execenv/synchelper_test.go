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
  sh)
    p="$5"
    case "$3" in
    *sha256sum*)
      [ -f "$d/checkfail" ] && { echo "Error response from daemon: container is restarting" >&2; exit 1; }
      if [ -e "$c$p" ]; then sha256sum "$c$p" | sed "s#$c##"; else echo absent; fi; exit 0 ;;
    *part-*) rm -f "$c$p".part-*; exit 0 ;;
    esac ;;
  cp) [ -f "$c$2" ] || exit 1; echo "$2 $3" >> "$d/inner"; cat "$c$2" > "$c$3"; exit 0 ;;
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
	if left, _ := filepath.Glob(bin + ".part*"); len(left) > 0 {
		t.Fatalf("temporary files left: %v", left)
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
	if _, err := os.Stat(bin); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the helper binary is there after a short copy: %v", err)
	}
	if left, _ := filepath.Glob(bin + ".part*"); len(left) > 0 {
		t.Fatalf("temporary files left after a short copy: %v", left)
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

// TestSyncHelperCheckThatCannotRunCopiesNothing (review S1): when the look
// at the helper's binary cannot run (the helper does not answer), kran
// copies nothing on its word: the start fails saying the check could not
// run, a whole binary stays, and the next start looks again.
func TestSyncHelperCheckThatCannotRunCopiesNothing(t *testing.T) {
	m, dk, dir, sum := syncHelperEnv(t)
	bin := filepath.Join(dir, "ctr", "usr", "local", "bin", "kran-sync-"+sum[:16])
	if err := m.ensureSync(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	dk.syncBin = "" // as after a helper that did not answer
	if err := os.WriteFile(filepath.Join(dir, "checkfail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := m.ensureSync(context.Background(), dk)
	if !errors.Is(err, ErrRuntimeUnavailable) || !strings.Contains(err.Error(), "could not check the sync helper's binary") {
		t.Fatalf("a check that cannot run: %v", err)
	}
	if n := countLines(filepath.Join(dir, "cps")); n != 1 || fileSum(t, bin) != sum {
		t.Fatalf("copies %d, binary %s: copied on the word of a check that did not run", n, fileSum(t, bin))
	}
	os.Remove(filepath.Join(dir, "checkfail"))
	if err := m.ensureSync(context.Background(), dk); err != nil || countLines(filepath.Join(dir, "cps")) != 1 {
		t.Fatalf("the next start: %v, copies %d", err, countLines(filepath.Join(dir, "cps")))
	}
}

// TestSyncHelperCopiesTheImagesOwnBinaryFirst: the runner image carries the
// same Linux binary; the helper copies it inside itself and nothing comes
// from the host. An image whose binary is another (or none) makes kran copy
// the host's.
func TestSyncHelperCopiesTheImagesOwnBinaryFirst(t *testing.T) {
	m, dk, dir, sum := syncHelperEnv(t)
	img := filepath.Join(dir, "ctr", "usr", "local", "lib", "kran", "kran")
	if err := os.MkdirAll(filepath.Dir(img), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(m.opts.LinuxBinary)
	if err := os.WriteFile(img, b, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "ctr", "usr", "local", "bin", "kran-sync-"+sum[:16])
	if err := m.ensureSync(context.Background(), dk); err != nil || fileSum(t, bin) != sum {
		t.Fatalf("%v, binary %s", err, fileSum(t, bin))
	}
	if countLines(filepath.Join(dir, "cps")) != 0 || countLines(filepath.Join(dir, "inner")) != 1 {
		t.Fatalf("host copies %d, copies inside %d: want the image's own", countLines(filepath.Join(dir, "cps")), countLines(filepath.Join(dir, "inner")))
	}

	m2, dk2, dir2, sum2 := syncHelperEnv(t)
	img2 := filepath.Join(dir2, "ctr", "usr", "local", "lib", "kran", "kran")
	os.MkdirAll(filepath.Dir(img2), 0o755)
	os.WriteFile(img2, []byte("an older kran"), 0o755)
	bin2 := filepath.Join(dir2, "ctr", "usr", "local", "bin", "kran-sync-"+sum2[:16])
	if err := m2.ensureSync(context.Background(), dk2); err != nil || fileSum(t, bin2) != sum2 || countLines(filepath.Join(dir2, "cps")) != 1 {
		t.Fatalf("another binary in the image: %v, binary %s, host copies %d", err, fileSum(t, bin2), countLines(filepath.Join(dir2, "cps")))
	}
}
