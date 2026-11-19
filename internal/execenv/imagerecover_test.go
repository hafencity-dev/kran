package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// brokenCacheOutput is what a legacy builder prints when a cached layer's
// parent image is gone: every step up to the failing one is a cache hit.
const brokenCacheOutput = `Sending build context to Docker daemon  18.3MB
Step 1/4 : FROM debian:stable-slim
 ---> 0a1b2c3d4e5f
Step 2/4 : RUN true
 ---> Using cache
 ---> 111111111111
Step 3/4 : LABEL kran.runner="1"
 ---> Using cache
 ---> 222222222222
Step 4/4 : COPY kran /usr/local/lib/kran/kran
failed to export image: failed to set parent sha256:2222: unknown parent image ID sha256:2222
`

// stepFailedOutput: a step that ran and failed after an earlier step ran
// too. The cache is not what failed.
const stepFailedOutput = `Step 1/3 : FROM debian:stable-slim
 ---> 0a1b2c3d4e5f
Step 2/3 : RUN apt-get update
 ---> Running in 333333333333
 ---> 444444444444
Step 3/3 : RUN curl -fsSL https://example.invalid/x
 ---> Running in 555555555555
curl: (6) Could not resolve host: example.invalid
The command '/bin/sh -c curl -fsSL https://example.invalid/x' returned a non-zero code: 6
`

// scriptedDocker is a docker CLI stand-in whose builds follow a script:
// build number n prints the file fail<n> to stderr and fails when that
// file exists, else records the image. Every build's arguments are kept.
func scriptedDocker(t *testing.T) (dk *dockerEnv, dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
d="` + dir + `"
case "$1 $2" in
"image inspect")
  for a in "$@"; do last="$a"; done
  for a in "$@"; do case "$a" in
    *.Id*) grep -qxF "$last" "$d/tags" 2>/dev/null && { echo "sha256:feed"; exit 0; }; echo "No such image: $last" >&2; exit 1 ;;
  esac; done
  [ -f "$d/built" ] && { cat "$d/built"; exit 0; }; echo "No such image" >&2; exit 1 ;;
"image ls") cat "$d/images" 2>/dev/null; exit 0 ;;
"image rm") echo "$3" >> "$d/removed"; exit 0 ;;
"image prune") echo "$*" >> "$d/pruned"; echo "Total reclaimed space: 0B"; exit 0 ;;
esac
if [ "$1" = build ]; then
  n=$(( $(cat "$d/n" 2>/dev/null || echo 0) + 1 )); echo "$n" > "$d/n"
  echo "$*" >> "$d/builds"
  cat > /dev/null
  if [ -f "$d/fail$n" ]; then cat "$d/fail$n" >&2; exit 1; fi
  label=""
  for a in "$@"; do case "$a" in kran.dockerfile=*) label="${a#kran.dockerfile=}" ;; esac; done
  echo "$label" > "$d/built"
  exit 0
fi
echo "unexpected: $*" >&2; exit 1
`
	cli := filepath.Join(dir, "docker")
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}, dir
}

func builds(t *testing.T, dir string) []string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "builds"))
	if len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// A build that fails on cached layers (every step before the failing one a
// cache hit) is built once more without the cache, and that is all.
func TestRunnerImageBuildRecoversFromABrokenCache(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	os.WriteFile(filepath.Join(dir, "fail1"), []byte(brokenCacheOutput), 0o600)
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatalf("the build did not recover: %v", err)
	}
	bs := builds(t, dir)
	if len(bs) != 2 || strings.Contains(bs[0], "--no-cache") || !strings.Contains(bs[1], "--no-cache") {
		t.Fatalf("builds: %q, want a plain one and one with --no-cache", bs)
	}
	if !m.imageExists(context.Background(), dk) {
		t.Fatal("no image after the retry")
	}
	if log := te.log.String(); !strings.Contains(log, "once more without the build cache") || !strings.Contains(log, "unknown parent image ID") {
		t.Errorf("the log does not say what happened:\n%s", log)
	}
}

// When the build without the cache fails too, the error is one bounded
// line that names both, and no third build runs; the next no-cache build
// waits for the normal backoff.
func TestRunnerImageBuildFailsOnceWithoutTheCache(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	now := time.Now()
	m.now = func() time.Time { return now }
	for _, n := range []string{"fail1", "fail3", "fail4"} {
		os.WriteFile(filepath.Join(dir, n), []byte(brokenCacheOutput), 0o600)
	}
	os.WriteFile(filepath.Join(dir, "fail2"), []byte(strings.Repeat("Get \"https://registry.invalid/v2/\": dial tcp: lookup registry.invalid: no such host\n", 40)), 0o600)
	err := m.buildImageLocked(context.Background(), dk)
	if err == nil {
		t.Fatal("two failed builds, no error")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") || len(msg) > 700 {
		t.Errorf("not one bounded line (%d bytes): %q", len(msg), msg)
	}
	for _, want := range []string{"building the runner image failed", "unknown parent image ID", "also without the build cache", "no such host"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q: %q", want, msg)
		}
	}
	if bs := builds(t, dir); len(bs) != 2 {
		t.Fatalf("%d builds, want 2 (one retry, never a loop)", len(bs))
	}
	// A build a minute later (a job starts one at once) fails on the same
	// cache: it is not built without the cache again before the backoff.
	now = now.Add(time.Minute)
	if err := m.buildImageLocked(context.Background(), dk); err == nil || !strings.Contains(err.Error(), "without the build cache again at") {
		t.Fatalf("second build within the backoff: %v", err)
	}
	if bs := builds(t, dir); len(bs) != 3 || strings.Contains(bs[2], "--no-cache") {
		t.Fatalf("builds after a second try within the backoff: %q", bs)
	}
	// After the backoff the retry is due again.
	now = now.Add(prepareBackoff)
	os.Remove(filepath.Join(dir, "fail4"))
	os.WriteFile(filepath.Join(dir, "fail4"), []byte(brokenCacheOutput), 0o600)
	os.Remove(filepath.Join(dir, "fail5"))
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatalf("after the backoff: %v", err)
	}
	if bs := builds(t, dir); len(bs) != 5 || !strings.Contains(bs[4], "--no-cache") {
		t.Fatalf("builds after the backoff: %q", bs)
	}
}

// A build that fails in a step that ran is not a cache failure: no retry.
func TestRunnerImageBuildDoesNotRetryAFailedStep(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	os.WriteFile(filepath.Join(dir, "fail1"), []byte(stepFailedOutput), 0o600)
	err := m.buildImageLocked(context.Background(), dk)
	if err == nil || !strings.Contains(err.Error(), "Could not resolve host") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("error %v", err)
	}
	if bs := builds(t, dir); len(bs) != 1 {
		t.Fatalf("%d builds, want 1", len(bs))
	}
	// Nor a step whose command ran on top of cached layers and failed.
	os.WriteFile(filepath.Join(dir, "fail2"), []byte(ranThenFailedOutput), 0o600)
	if err := m.buildImageLocked(context.Background(), dk); err == nil || !strings.Contains(err.Error(), "returned a non-zero code: 1") {
		t.Fatalf("error %v", err)
	}
	if bs := builds(t, dir); len(bs) != 2 || strings.Contains(bs[1], "--no-cache") {
		t.Fatalf("builds %q, want no build without the cache", bs)
	}
}

// ranThenFailedOutput is a real legacy builder's output (Docker 29, this
// project's probe of 19.11.2026): every earlier step a cache hit, then a
// RUN whose command ran and failed. The cached chain carried a container,
// so it is not what failed.
const ranThenFailedOutput = `Sending build context to Docker daemon  10.24kB
Step 1/4 : FROM alpine:3.20
 ---> ab3fe4defd29
Step 2/4 : RUN echo one > /one
 ---> Using cache
 ---> 30107df2daed
Step 3/4 : LABEL probe="1"
 ---> Using cache
 ---> e3aa1e498da1
Step 4/4 : RUN echo ran-then-failed; false
 ---> Running in ebdfb73195dc
ran-then-failed
The command '/bin/sh -c echo ran-then-failed; false' returned a non-zero code: 1
`

func TestCacheSuspect(t *testing.T) {
	for name, c := range map[string]struct {
		out  string
		want bool
	}{
		"every step before the failing one cached":      {brokenCacheOutput, true},
		"a step ran before the failure":                 {stepFailedOutput, false},
		"the failing step ran its command":              {ranThenFailedOutput, false},
		"no step was cached":                            {"Step 1/2 : FROM x\n ---> aaaa\nStep 2/2 : RUN false\n ---> Running in bbbb\nThe command returned a non-zero code: 1\n", false},
		"no output":                                     {"", false},
		"the engine not reachable":                      {"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\n", false},
		"another builder's output with cached steps":    {"#5 [2/9] RUN apt-get update\n#5 CACHED\n#6 [3/9] COPY kran /x\n#6 ERROR: failed to compute cache key\n", true},
		"another builder's output without cached steps": {"#5 [2/9] RUN apt-get update\n#5 ERROR: exit code 100\n", false},
	} {
		if got := cacheSuspect(c.out); got != c.want {
			t.Errorf("%s: cacheSuspect = %v, want %v", name, got, c.want)
		}
	}
}

// The reaper removes nothing while this version's image is not built: the
// build may be reusing the layers of the image it would remove (a legacy
// builder then fails with "unknown parent image ID"), and the previous
// version's image is the way back.
func TestPruneImagesWaitsForThisVersionsImage(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	cur := m.imageTag()
	os.WriteFile(filepath.Join(dir, "images"), []byte("kran-test-runner:0.0.1\nkran-test-runner:0.0.2\nkran-test-runner:0.0.3\n"), 0o600)
	// When this node last used each (its own record): 0.0.2 last, then 0.0.3.
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.setImageUse("kran-test-runner:0.0.1", day, nil)
	m.setImageUse("kran-test-runner:0.0.2", day.Add(48*time.Hour), nil)
	m.setImageUse("kran-test-runner:0.0.3", day.Add(24*time.Hour), nil)
	if err := m.pruneImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "removed")); err == nil {
		t.Fatalf("removed %q while this version's image is not built", b)
	}
	if _, err := os.Stat(filepath.Join(dir, "pruned")); err == nil {
		t.Fatal("dangling images pruned while this version's image is not built")
	}
	// It looks again soon, not in an hour: the image is being built.
	m.img.mu.Lock()
	wait := imagePruneEvery - m.now().Sub(m.img.lastPruned)
	m.img.mu.Unlock()
	if wait > imageRetryAfter+time.Second {
		t.Fatalf("next look in %s, want about %s", wait, imageRetryAfter)
	}

	// Built: of the other versions' images the two this node used last
	// stay (the way back, and one prepared for a next version); older go.
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "images"), []byte(cur+"\nkran-test-runner:0.0.1\nkran-test-runner:0.0.2\nkran-test-runner:0.0.3\n"), 0o600)
	m.img.mu.Lock()
	m.img.lastPruned = time.Time{}
	m.img.mu.Unlock()
	if err := m.pruneImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "removed")); string(b) != "kran-test-runner:0.0.1\n" {
		t.Fatalf("removed %q, want only the oldest of three other versions", b)
	}
	// The record now knows this version's image as the one in use, and
	// has forgotten nothing that is still listed.
	uses := m.imageUses()
	if uses[cur].IsZero() || uses["kran-test-runner:0.0.2"].IsZero() {
		t.Fatalf("record %v", uses)
	}
}
