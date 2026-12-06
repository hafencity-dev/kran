package workspace

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Go module preflight (SPEC §6.7): before a Go job's command, inside the
// job's own container or process, the node checks that its module cache
// holds what the tree's modules need, offline, and fills only what is
// missing. It is the check a node-side setup cannot be: a setup is keyed per
// slot and replaced by the project's own, and the cache it prepared is
// trimmed by kran between two jobs.

const (
	// goSumMaxDepth bounds how deep below the root a go.sum is looked for.
	goSumMaxDepth = 6
	// GoPreflightBudget is the time, in seconds, the whole preflight may take.
	GoPreflightBudget = 120
	// goPreflightRetryMinutes is how long a failed fill keeps the node from
	// trying again (a node without a usable proxy path).
	goPreflightRetryMinutes = 5
)

var goSumSkipDirs = setOf("vendor", "testdata", "node_modules", ".git")

// GoSumsIn lists the go.sum files below root (slash paths relative to it),
// at most goSumMaxDepth directories deep, skipping vendor, testdata,
// node_modules and .git. A go.sum next to no go.mod is left out.
func GoSumsIn(root string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && (goSumSkipDirs[d.Name()] || strings.Count(rel, "/") >= goSumMaxDepth) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.sum" {
			if _, err := os.Lstat(filepath.Join(filepath.Dir(p), "go.mod")); err == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// GoSumsFrom filters a list of slash paths (a manifest) the same way
// GoSumsIn does; a go.sum counts when its go.mod is in the list.
func GoSumsFrom(paths []string) []string {
	have := make(map[string]bool, len(paths))
	for _, p := range paths {
		have[p] = true
	}
	var out []string
	for _, p := range paths {
		if path.Base(p) != "go.sum" {
			continue
		}
		dir := path.Dir(p)
		if dir != "." {
			parts := strings.Split(dir, "/")
			if len(parts) > goSumMaxDepth {
				continue
			}
			skip := false
			for _, c := range parts {
				skip = skip || goSumSkipDirs[c]
			}
			if skip {
				continue
			}
		}
		if have[path.Join(dir, "go.mod")] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// goPreflightTools are the programs that need the modules of the tree.
var goPreflightTools = setOf("go", "gotestsum", "golangci-lint", "staticcheck", "govulncheck")

// preflightSkip are programs that never need the module cache: the other
// ecosystems' tools and a few trivial commands. Any other program of a
// tree with go.sum files may run Go inside (a repo's own scripts do), so it
// gets the check.
var preflightSkip = setOf("cd", "echo", "ls", "cat", "git", "true", "false", "test", "[", "sleep", "printf", "pwd", "export", "set", "uv")

// shellWords are the keywords of a shell script that split into "commands".
var shellWords = setOf("if", "then", "else", "elif", "fi", "do", "done", "while", "until", "for", "case", "esac", "{", "}", "!", "[[", "function")

// NeedsGoPreflight reports whether a job with argv and env gets the Go
// module preflight, assuming its tree has go.sum files. KRAN_GO_PREFLIGHT=0
// in the job's env opts out, =1 opts in. GOPROXY=off in the job's env is a
// sign, but not the rule: a repo's own scripts set it inside the job
// (lokalaise's wall-check.sh), so the job's argv says "Go" only as a Go
// tool or as a program or script that may run one. A job that installs modules itself
// (`go mod download`) needs none.
func NeedsGoPreflight(argv []string, env map[string]string) bool {
	switch env["KRAN_GO_PREFLIGHT"] {
	case "0":
		return false
	case "1":
		return true
	}
	cmds := commandWords(argv)
	if len(cmds) == 0 {
		return false
	}
	need := env["GOPROXY"] == "off"
	for _, words := range cmds {
		prog := words[0]
		sub := ""
		if len(words) > 1 {
			sub = words[1]
		}
		switch {
		case isInstall(prog, sub, words) && prog == "go":
			return false
		case goPreflightTools[prog]:
			need = true
		case shells[prog]:
			// A shell given a script file (`bash .lkland-ship/remote-job.sh`,
			// the tail of a placed job's boot line) runs what it cannot be
			// read for: a repo's scripts run Go offline inside. A shell
			// alone or with flags only reads a command line (split above).
			if len(words) > 1 && !strings.HasPrefix(words[1], "-") {
				need = true
			}
		case jsTools[prog] || pyTools[prog] || preflightSkip[prog] || shellWords[prog]:
		default:
			need = true
		}
	}
	return need
}

// GoPreflightArgv puts script in front of argv inside one shell, which then
// replaces itself with argv: same arguments, exit code, stdin and tty. The
// script must not change the shell's positional parameters (GoPreflightScript
// runs in a subshell).
func GoPreflightArgv(argv []string, script string) []string {
	out := []string{"/bin/sh", "-c", script + "\nexec \"$@\"", "kran-go-preflight"}
	return append(out, argv...)
}

// GoPreflightScript is the shell script of the preflight for the go.sum
// files sums (slash paths relative to root), bounded by budgetSecs as a
// whole. It is silent when the cache holds everything, says what it does and
// why it gave up in `kran:` lines on stderr, never fails and never changes
// the caller's shell.
func GoPreflightScript(root string, sums []string, budgetSecs int) string {
	var b strings.Builder
	b.WriteString("( cd " + shQuote(root) + " 2>/dev/null || exit 0\nset --")
	for _, s := range sums {
		b.WriteString(" " + shQuote(s))
	}
	fmt.Fprintf(&b, "\nbudget=%d retry=%d\n", budgetSecs, goPreflightRetryMinutes)
	b.WriteString(goPreflightBody)
	b.WriteString("\n) || :")
	return b.String()
}

const goPreflightBody = `command -v go >/dev/null 2>&1 || exit 0
GOMEMLIMIT=${GOMEMLIMIT:-512MiB}; export GOMEMLIMIT
say() { echo "kran: go module preflight: $*" >&2; }
bounded() {
  s=$1; shift
  if command -v timeout >/dev/null 2>&1; then timeout "$s" "$@"; return $?; fi
  "$@" & p=$!
  ( sleep "$s"; kill "$p" ) >/dev/null 2>&1 & w=$!
  wait "$p"; r=$?
  kill "$w" >/dev/null 2>&1
  return $r
}
timed_out() { [ "$1" = 124 ] || [ "$1" = 137 ] || [ "$1" = 143 ]; }
tmp=$(mktemp -d 2>/dev/null) || exit 0
trap 'rm -rf "$tmp"' EXIT
cache=${GOMODCACHE:-$(go env GOMODCACHE 2>/dev/null)}
neg="$cache/.kran-preflight-failed"
# Offline, a pass of both commands means a build and the module graph
# listing find everything they read in the cache: go mod download reads the
# .zip, .info and .mod of the modules a build needs, go list -m the .info
# and .mod of every module of the graph. Neither writes go.mod (readonly).
offline() {
  ( cd "$1" || exit 2
    bounded "$rem" env GOPROXY=off GOFLAGS=-mod=readonly go mod download -json >"$tmp/o" 2>&1 || exit $?
    bounded "$rem" env GOPROXY=off GOFLAGS=-mod=readonly go list -m -json all >"$tmp/o" 2>&1 )
}
# The fill keeps the job's proxy; only off (or none) gives way to the node's
# own default. The job's GOFLAGS (-mod=vendor, say) do not apply to it.
fill() {
  ( cd "$1" || exit 2
    if [ -z "${GOPROXY:-}" ] || [ "$GOPROXY" = off ]; then unset GOPROXY; fi
    unset GOFLAGS
    bounded "$rem" go mod download >"$tmp/f" 2>&1 || exit $?
    bounded "$rem" env GOFLAGS=-mod=readonly go list -m -json all >/dev/null 2>>"$tmp/f"
    exit 0 )
}
# go mod download always runs in -mod=mod and may rewrite go.mod and go.sum:
# the slot's files stay what the origin sent.
restore() {
  for f in go.mod go.sum; do
    if [ -f "$tmp/snap/$f" ] && ! cmp -s "$1/$f" "$tmp/snap/$f"; then cp "$tmp/snap/$f" "$1/$f" && say "restored $1/$f"; fi
  done
}
end=$(( $(date +%s) + budget ))
filled=0
skipfill=0
if [ -e "$neg" ] && [ -n "$(find "$neg" -mmin -"$retry" 2>/dev/null)" ]; then skipfill=1; fi
for sum in "$@"; do
  dir=$(dirname "$sum")
  [ -f "$dir/vendor/modules.txt" ] && continue
  rem=$(( end - $(date +%s) ))
  if [ "$rem" -le 0 ]; then say "time bound of ${budget}s reached before $dir"; break; fi
  rm -rf "$tmp/snap"; mkdir "$tmp/snap" && cp "$dir/go.mod" "$dir/go.sum" "$tmp/snap/" 2>/dev/null
  offline "$dir"; st=$?
  restore "$dir"
  [ "$st" = 0 ] && continue
  if timed_out "$st"; then say "offline check of $dir hit the time bound of ${budget}s"; break; fi
  case "$(cat "$tmp/o" 2>/dev/null)" in
    *"lookup disabled"*|*"GOPROXY=off"*) ;;
    *) say "$dir: offline check failed for another reason, left to the job: $(head -n 1 "$tmp/o" | cut -c1-200)"; continue ;;
  esac
  if [ "$skipfill" = 1 ]; then say "$dir: modules missing from this node's cache; a fill failed less than ${retry} minutes ago, not tried again"; continue; fi
  say "$dir: modules missing from this node's cache, downloading"
  fill "$dir"; st=$?
  restore "$dir"
  if [ "$st" = 0 ]; then
    filled=$((filled + 1)); rm -f "$neg"
  else
    if timed_out "$st"; then say "download for $dir hit the time bound of ${budget}s"; else say "download for $dir failed: $(tail -n 3 "$tmp/f" | tr '\n' ' ' | cut -c1-300)"; fi
    : > "$neg" 2>/dev/null
    skipfill=1
  fi
done
[ "$filled" -gt 0 ] && say "filled the cache for $filled module(s)"
exit 0`
