package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// preflightEnv is a fake tree with two sub-modules and no root module, an
// empty module cache and a fake `go` that behaves like an offline node.
// Per module dir the fake cache has three marks: mod (the .mod files), zip
// (what a build needs: `go mod download` offline checks it) and info (the
// .info and .mod files of the whole graph: `go list -m -json all` offline
// needs it, and an online `go mod download` does NOT write it).
type preflightEnv struct {
	t     *testing.T
	root  string
	cache string
	bin   string
	log   string
	env   []string // extra env of the job
}

func newPreflightEnv(t *testing.T) *preflightEnv {
	root := t.TempDir()
	e := &preflightEnv{t: t, root: root, cache: t.TempDir(), bin: t.TempDir()}
	e.log = filepath.Join(e.bin, "calls.log")
	for _, m := range []string{"a", "deep/b"} {
		writeFile(t, root, m+"/go.mod", "module "+m+"\n")
		writeFile(t, root, m+"/go.sum", "sum-"+m+"\n")
	}
	// Skipped by the walk: vendor, testdata, node_modules.
	for _, m := range []string{"a/vendor/x", "a/testdata/y", "web/node_modules/z"} {
		writeFile(t, root, m+"/go.mod", "module x\n")
		writeFile(t, root, m+"/go.sum", "x\n")
	}
	fake := `#!/bin/sh
echo "$1 $2 $3 GOPROXY=${GOPROXY-unset} GOFLAGS=${GOFLAGS-unset} dir=$(basename "$PWD")" >> ` + e.log + `
k=$(echo "$PWD" | tr / _)
modtag="$GOMODCACHE/mod-$k"; ziptag="$GOMODCACHE/zip-$k"; infotag="$GOMODCACHE/info-$k"
if [ "$1" = env ]; then echo "$GOMODCACHE"; exit 0; fi
case "$1 $2" in
"list -m")
  if [ "$GOPROXY" = off ]; then
    [ -n "$FAKE_HANG_OFFLINE" ] && sleep 30
    if [ ! -e "$infotag" ]; then echo "go: module lookup disabled by GOPROXY=off" >&2; exit 1; fi
  else
    [ -n "$FAKE_FAIL_FILL" ] && exit 1
    : > "$infotag"
  fi ;;
"mod download")
  if [ "$GOPROXY" = off ]; then
    if [ ! -e "$ziptag" ]; then echo '{"Error": "module lookup disabled by GOPROXY=off"}'; exit 1; fi
    exit 0
  fi
  [ -n "$FAKE_FAIL_FILL" ] && { echo "dial tcp: no route to host" >&2; exit 1; }
  [ -n "$FAKE_REWRITE" ] && echo "require rewritten v1" >> go.mod
  : > "$modtag"; : > "$ziptag" ;;
esac
`
	if err := os.WriteFile(filepath.Join(e.bin, "go"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *preflightEnv) tag(kind, rel string) string {
	return filepath.Join(e.cache, kind+"-"+strings.ReplaceAll(filepath.Join(e.root, rel), "/", "_"))
}

func (e *preflightEnv) warm(rel string) {
	for _, k := range []string{"mod", "zip", "info"} {
		os.WriteFile(e.tag(k, rel), nil, 0o644)
	}
}

// run runs the preflight and then `echo job-ran "$@"` through the argv
// wrapper, as a job would; it returns the combined output and the exit code
// of the wrapped command.
func (e *preflightEnv) run(budget int, extra ...string) (string, int) {
	e.t.Helper()
	script := GoPreflightScript(e.root, GoSumsIn(e.root), budget)
	argv := GoPreflightArgv([]string{"/bin/sh", "-c", `echo "job-ran $1"; exit 3`, "x", "two words"}, script)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = e.root
	cmd.Env = append(append(os.Environ(), "PATH="+e.bin+":"+os.Getenv("PATH"), "GOMODCACHE="+e.cache, "GOPROXY=off", "GOFLAGS=-mod=vendor"), append(e.env, extra...)...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		e.t.Fatal(err)
	}
	return string(out), code
}

func (e *preflightEnv) calls() string {
	b, _ := os.ReadFile(e.log)
	return string(b)
}

func fills(calls string) int { return strings.Count(calls, "GOPROXY=unset") }

func TestGoSumsInSkipsAndBounds(t *testing.T) {
	e := newPreflightEnv(t)
	got := GoSumsIn(e.root)
	if strings.Join(got, ",") != "a/go.sum,deep/b/go.sum" {
		t.Fatalf("GoSumsIn = %v", got)
	}
	writeFile(t, e.root, "l1/l2/l3/l4/l5/l6/l7/go.mod", "module d\n")
	writeFile(t, e.root, "l1/l2/l3/l4/l5/l6/l7/go.sum", "d\n")
	writeFile(t, e.root, "orphan/go.sum", "no go.mod\n")
	if got := GoSumsIn(e.root); len(got) != 2 {
		t.Fatalf("too deep or orphan go.sum listed: %v", got)
	}
	from := GoSumsFrom([]string{"a/go.mod", "a/go.sum", "a/vendor/x/go.mod", "a/vendor/x/go.sum", "o/go.sum", "go.mod", "go.sum", "n/node_modules/m/go.mod", "n/node_modules/m/go.sum"})
	if strings.Join(from, ",") != "a/go.sum,go.sum" {
		t.Fatalf("GoSumsFrom = %v", from)
	}
}

// Two sub-modules, empty cache, GOPROXY=off in the job: both get the build
// set and the graph listing filled with the node's own proxy; a second run
// only checks, silently; the job's command always runs with its arguments
// and its exit code.
func TestGoPreflightFillsEmptyCacheThenOnlyChecks(t *testing.T) {
	e := newPreflightEnv(t)
	out, code := e.run(60)
	if code != 3 || !strings.Contains(out, "job-ran two words") {
		t.Fatalf("job did not run through the wrapper (exit %d): %s", code, out)
	}
	calls := e.calls()
	if fills(calls) != 4 || !strings.Contains(out, "filled the cache for 2 module(s)") {
		t.Fatalf("calls:\n%s\nout: %s", calls, out)
	}
	for _, rel := range []string{"a", "deep/b"} {
		for _, k := range []string{"zip", "info"} {
			if _, err := os.Stat(e.tag(k, rel)); err != nil {
				t.Errorf("%s of %s not filled", k, rel)
			}
		}
	}
	os.Remove(e.log)
	out, code = e.run(60)
	if code != 3 || out != "job-ran two words\n" || fills(e.calls()) != 0 || !strings.Contains(e.calls(), "-json") {
		t.Fatalf("second run must check offline, silently, and fill nothing (exit %d): %q\n%s", code, out, e.calls())
	}
}

// The trim between two runs: the cache is emptied after a first run and the
// next run fills it again (no stamp, no key says otherwise).
func TestGoPreflightRefillsAfterTrim(t *testing.T) {
	e := newPreflightEnv(t)
	e.run(60)
	os.RemoveAll(e.cache)
	os.MkdirAll(e.cache, 0o755)
	os.Remove(e.log)
	if out, _ := e.run(60); fills(e.calls()) != 4 {
		t.Fatalf("not refilled after a trim:\n%s\n%s", e.calls(), out)
	}
}

// C2: the build set is there (go mod download offline passes) but the
// listing needs .info/.mod files of modules that provide no package.
func TestGoPreflightFillsGraphListingWhenBuildSetIsComplete(t *testing.T) {
	e := newPreflightEnv(t)
	for _, rel := range []string{"a", "deep/b"} {
		os.WriteFile(e.tag("mod", rel), nil, 0o644)
		os.WriteFile(e.tag("zip", rel), nil, 0o644)
	}
	out, _ := e.run(60)
	if fills(e.calls()) != 4 {
		t.Fatalf("listing not filled:\n%s\n%s", e.calls(), out)
	}
	if _, err := os.Stat(e.tag("info", "a")); err != nil {
		t.Fatal("the listing's files were not filled")
	}
}

// The failure that mattered: .mod present, zip missing.
func TestGoPreflightMissingZipWithModPresentIsFilled(t *testing.T) {
	e := newPreflightEnv(t)
	e.warm("deep/b")
	os.WriteFile(e.tag("mod", "a"), nil, 0o644)
	os.WriteFile(e.tag("info", "a"), nil, 0o644)
	e.run(60)
	c := e.calls()
	if fills(c) != 2 || !strings.Contains(c, "GOPROXY=unset GOFLAGS=unset dir=a") || strings.Contains(c, "GOPROXY=unset GOFLAGS=unset dir=b") {
		t.Fatalf("only a should be filled:\n%s", c)
	}
}

// C3: the job's own proxy is kept; only off (or empty) gives way to the
// node's default.
func TestGoPreflightKeepsJobProxy(t *testing.T) {
	e := newPreflightEnv(t)
	e.run(60, "GOPROXY=https://corp.example/proxy")
	c := e.calls()
	if !strings.Contains(c, "GOPROXY=https://corp.example/proxy GOFLAGS=unset") || strings.Contains(c, "GOPROXY=unset") {
		t.Fatalf("fill must use the job's proxy:\n%s", c)
	}
}

// C4: an offline check that hangs is ended by the bound, the cause is
// named, and the job still runs.
func TestGoPreflightOfflineCheckHangNamed(t *testing.T) {
	e := newPreflightEnv(t)
	e.warm("a")
	e.warm("deep/b")
	t0 := time.Now()
	out, code := e.run(1, "FAKE_HANG_OFFLINE=1")
	if d := time.Since(t0); d > 15*time.Second {
		t.Fatalf("took %v with a 1 s bound", d)
	}
	if code != 3 || !strings.Contains(out, "time bound of 1s") || strings.Contains(out, "another reason") || !strings.Contains(out, "job-ran") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

// C6: the preflight never leaves a changed go.mod or go.sum in the slot.
func TestGoPreflightRestoresGoMod(t *testing.T) {
	e := newPreflightEnv(t)
	before, _ := os.ReadFile(filepath.Join(e.root, "a/go.mod"))
	out, _ := e.run(60, "FAKE_REWRITE=1")
	after, _ := os.ReadFile(filepath.Join(e.root, "a/go.mod"))
	if string(before) != string(after) || !strings.Contains(out, "restored a/go.mod") {
		t.Fatalf("go.mod changed: %q -> %q\n%s", before, after, out)
	}
}

// C7: a vendored module needs nothing from the cache; a failed fill is not
// tried again for a few minutes, so a node without a proxy costs one try.
func TestGoPreflightVendoredSkippedAndFailedFillNotRepeated(t *testing.T) {
	e := newPreflightEnv(t)
	writeFile(t, e.root, "a/vendor/modules.txt", "# x\n")
	out, _ := e.run(60, "FAKE_FAIL_FILL=1")
	c := e.calls()
	if strings.Contains(c, "dir=a") || !strings.Contains(out, "failed") || !strings.Contains(out, "no route") {
		t.Fatalf("vendored a must be skipped, b's fill failure named:\n%s\n%s", c, out)
	}
	first := fills(c)
	os.Remove(e.log)
	out, code := e.run(60, "FAKE_FAIL_FILL=1")
	if code != 3 || fills(e.calls()) != 0 || !strings.Contains(out, "not tried again") || first == 0 {
		t.Fatalf("the failed fill was tried again (exit %d):\n%s\n%s", code, e.calls(), out)
	}
}

func TestGoPreflightOtherErrorsLeftToJob(t *testing.T) {
	e := newPreflightEnv(t)
	os.WriteFile(filepath.Join(e.bin, "go"), []byte("#!/bin/sh\n[ \"$1\" = env ] && { echo \"$GOMODCACHE\"; exit 0; }\necho 'go.mod: syntax error' >&2; exit 1\n"), 0o755)
	out, code := e.run(60)
	if code != 3 || !strings.Contains(out, "left to the job") || strings.Contains(out, "downloading") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

// lkCheckBoot is checkKranBoot's line of lokalaise's lk check (the boot of a
// placed job: unpack the inputs, then run the job's script).
const lkCheckBoot = `d=.lkcheck-in; if [ -e .git ] && [ ! -f .git/lkcheck-copy ]; then printf '\n@@lkcheck-infra %s\n' "refused"; exit 3; fi; rm -rf "$d" && mkdir "$d" && printf %s 'AAAA' | base64 -d | tar -xzf - -C "$d" && exec bash "$d/job.sh"`

func TestNeedsGoPreflight(t *testing.T) {
	cases := []struct {
		argv []string
		env  map[string]string
		want bool
	}{
		{[]string{"go", "test", "./..."}, nil, true},
		{[]string{"sh", "-c", "cd product/backend && go test ./..."}, nil, true},
		{[]string{"go", "mod", "download"}, nil, false},
		{[]string{"pnpm", "test"}, nil, false},
		{[]string{"pnpm", "test"}, map[string]string{"GOPROXY": "off"}, true},
		{[]string{"make", "walls"}, nil, true}, // unknown program in a tree with go.sum files
		{[]string{"echo", "hi"}, nil, false},
		{[]string{"go", "test"}, map[string]string{"KRAN_GO_PREFLIGHT": "0"}, false},
		{[]string{"pnpm", "test"}, map[string]string{"KRAN_GO_PREFLIGHT": "1"}, true},
		{nil, nil, false},
		// Lokalaise's real commands (GOPROXY=off is set inside their scripts).
		{[]string{"bash", "-c", "cd product/backend && GOFLAGS=-trimpath go test ./internal/store/ -run X"}, nil, true},
		{[]string{"make", "walls"}, nil, true},
		{[]string{"/bin/bash", ".lkland-ship/remote-job.sh", "walls"}, nil, true}, // the gate's walls job
		{[]string{"bash", "-c", lkCheckBoot}, nil, true},                          // lk check's placed jobs (check_place.go checkKranBoot)
		{[]string{"pnpm", "vitest", "run", "x"}, nil, false},
		{[]string{"bash", "-c", "cd product/web && pnpm vitest run x"}, nil, false},
		{[]string{"bash", "-lc", "pnpm i && pnpm build"}, nil, false},
		{[]string{"bash"}, nil, false},
		{[]string{"bash", "-c", "if [ -d x ]; then echo y; fi"}, nil, false},
	}
	for _, c := range cases {
		if got := NeedsGoPreflight(c.argv, c.env); got != c.want {
			t.Errorf("NeedsGoPreflight(%v, %v) = %v, want %v", c.argv, c.env, got, c.want)
		}
	}
}
