// Package workspace is the origin-side view of a job's files: repo root and
// ID detection, the file scan with a persistent hash cache, toolchain
// detection and the optional project config `.kran.toml`. SPEC §5, §6.7.
package workspace

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Detect resolves the workspace for cwd (git toplevel, else cwd).
func Detect(ctx context.Context, cwd string) (proto.Workspace, error) { return detect(ctx, cwd) }

// Scanner builds manifests. It keeps a hash cache (sqlite table in the state
// db, or a file under the state dir) so unchanged files are not rehashed.
type Scanner interface {
	Scan(ctx context.Context, ws proto.Workspace, include, exclude []string) (*proto.Manifest, error)
	// Open returns the content of a blob by hash from the last scan of root.
	Open(hash string) (ReadSeekCloser, int64, error)
	Close() error
}

type ReadSeekCloser interface {
	Read(p []byte) (int, error)
	Seek(offset int64, whence int) (int64, error)
	Close() error
}

// NewScanner returns a Scanner whose cache lives in cacheDir. It runs
// atOnce scans at a time (0: ScanSlots).
func NewScanner(cacheDir string, atOnce ...int) (Scanner, error) {
	s, err := newScanner(cacheDir)
	if err != nil {
		return nil, err
	}
	if len(atOnce) > 0 && atOnce[0] > 0 {
		s.(*scanner).queue.slots = atOnce[0]
	}
	return s, nil
}

// Toolchains detects pinned toolchain versions in the workspace
// (go.mod go/toolchain, .nvmrc, .node-version, package.json engines and
// packageManager, .python-version, .tool-versions, mise.toml, rust-toolchain).
func Toolchains(root string) map[string]string { return toolchains(root) }

// ToolchainsAt is Toolchains for a command run in dir below root: every
// directory from root down to dir is read, and per tool the pin nearest dir
// wins (a monorepo's apps/web/.nvmrc or package.json over the root's).
// A dir outside root reads root alone.
func ToolchainsAt(root, dir string) map[string]string {
	rel, err := filepath.Rel(root, dir)
	if err == nil && strings.HasPrefix(rel, "..") {
		// root may be the resolved path of a symlinked checkout.
		if real, e := filepath.EvalSymlinks(dir); e == nil {
			rel, err = filepath.Rel(root, real)
		}
	}
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return toolchains(root)
	}
	var out map[string]string
	cur := root
	for _, part := range append([]string{""}, strings.Split(rel, string(filepath.Separator))...) {
		cur = filepath.Join(cur, part)
		for k, v := range toolchains(cur) {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// ProjectConfig is `.kran.toml` (all fields optional).
type ProjectConfig struct {
	OS proto.OSPolicy `toml:"os"`
	// Docker = false keeps the Docker socket out of container jobs (it is
	// root-equivalent on rootful Docker). Default: mounted.
	Docker *bool `toml:"docker"`
	Sync   struct {
		Include []string `toml:"include"`
		Exclude []string `toml:"exclude"`
	} `toml:"sync"`
	Env struct {
		Forward []string          `toml:"forward"`
		Set     map[string]string `toml:"set"`
	} `toml:"env"`
	Setup *struct {
		Run string   `toml:"run"`
		Key []string `toml:"key"`
	} `toml:"setup"`
	Rules []Rule `toml:"rule"`
	// RerunEvicted: this repository's commands may be started again when
	// kran's memory lending ends one (SPEC §6.1 step 8), where the origin's
	// [submit] rerun_evicted allows it too; a rule's rerun_evicted decides
	// for the commands it matches.
	RerunEvicted bool   `toml:"rerun_evicted"`
	Path         string `toml:"-"` // file it was loaded from ("" = none)
	// Warnings are notes for the caller to print: settings this kran does
	// not know are ignored (an older kran fails on a setting a newer one
	// added, which must not happen again), not an error.
	Warnings []string `toml:"-"`
}

type Rule struct {
	Match    string         `toml:"match"` // glob on the command line, e.g. "go test*"
	CPUs     float64        `toml:"cpus"`
	Mem      string         `toml:"mem"` // "6GiB"
	Local    bool           `toml:"local"`
	OS       proto.OSPolicy `toml:"os"`
	GPU      bool           `toml:"gpu"`
	Priority proto.Priority `toml:"priority"`
	// Firm: matching jobs are booked at the rule's cpus/mem whatever kran
	// measured for them (SPEC §6.6).
	Firm bool `toml:"firm"`
	// Tmpfs: the size of a container job's own exec tmpfs at KRAN_TMPFS
	// ("512MiB"; "0" for none); absent: the default (SPEC §6.8).
	// A size string or an integer number of bytes (0: none); see TmpfsBytes.
	Tmpfs any `toml:"tmpfs"`
	// RerunEvicted: matching commands may (true) or may not (false) be
	// started again when kran's lending ends one; absent: the
	// repository's rerun_evicted.
	RerunEvicted *bool `toml:"rerun_evicted"`
}

// TmpfsBytes is the rule's tmpfs size: set is false when the rule has none;
// a size string ("512MiB") and an integer (bytes, 0 = none) both work.
func (r Rule) TmpfsBytes() (n int64, set bool, err error) {
	switch v := r.Tmpfs.(type) {
	case nil:
		return 0, false, nil
	case string:
		n, err = config.ParseSize(v)
		return n, err == nil, err
	case int64:
		if v < 0 {
			return 0, false, fmt.Errorf("tmpfs = %d: a size must not be negative", v)
		}
		return v, true, nil
	default:
		return 0, false, fmt.Errorf("tmpfs = %v: use a size such as \"512MiB\" or a number of bytes (0 for none)", v)
	}
}

// LoadProjectConfig reads `.kran.toml` from root (missing file = zero config).
func LoadProjectConfig(root string) (*ProjectConfig, error) { return loadProjectConfig(root) }

// DefaultSetup returns the auto-detected setup for argv in root, or nil.
func DefaultSetup(root string, argv []string) *proto.SetupSpec { return defaultSetup(root, argv) }

// RerunEvictedFor reports whether the repository lets a command (its
// command line) be started again when kran's lending ends it (SPEC §6.1
// step 8). Every rule that matches it counts, not only the first (a general
// first rule for sizes must not hide a later exclusion): a false in any
// matching rule wins, else a true in any matching rule, else the file's
// rerun_evicted. match is the rules' glob matcher.
func (pc *ProjectConfig) RerunEvictedFor(cmdline string, match func(pattern, s string) bool) bool {
	if pc == nil {
		return false
	}
	yes := false
	for _, r := range pc.Rules {
		if r.RerunEvicted == nil || !match(r.Match, cmdline) {
			continue
		}
		if !*r.RerunEvicted {
			return false
		}
		yes = true
	}
	return yes || pc.RerunEvicted
}

// RerunCoverage is RerunEvictedFor in words' terms: whether the file opts
// every command in, and the patterns of the rules that opt commands in
// (yes) or keep them out (no); a command matching a no pattern is never
// started again, whatever else matches it.
func (pc *ProjectConfig) RerunCoverage() (all bool, yes, no []string) {
	if pc == nil {
		return false, nil, nil
	}
	for _, r := range pc.Rules {
		if r.RerunEvicted == nil {
			continue
		}
		if *r.RerunEvicted {
			yes = append(yes, r.Match)
		} else {
			no = append(no, r.Match)
		}
	}
	return pc.RerunEvicted, yes, no
}
