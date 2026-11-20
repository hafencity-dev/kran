package cli

import (
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"sort"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/version"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// PrintedSpecFormat is the version of `kran run --print-spec`'s output. It
// changes only when a field changes meaning or goes away; new fields may be
// added within a version (a reader ignores what it does not know).
const PrintedSpecFormat = 1

// PrintedSpec is what `kran run --print-spec` prints (SPEC §6.1, "what a
// job runs"): exactly what this kran would submit for a command in a
// directory, read from the directory, its .kran.toml, this machine's
// config.toml, the flags and the environment, without placing anything and
// without the daemon. Two trees are compared by comparing their output
// without Where: everything else is relative to the tree. Two things are
// this machine's, not the tree's: Requirements follow this machine's
// config.toml (prefer, rerun_evicted) and its local Go version (a go
// command's toolchain), so compare two trees on one machine. Priority is
// what a run without a terminal gets (a script, an agent); an interactive
// kran run gets high. The job's owner is not detected or printed, although
// owner: terms of accept rules, holds and fresh_home_for judge it.
type PrintedSpec struct {
	Format  int    `json:"format"`
	Kran    string `json:"kran"` // the version that printed it
	Command struct {
		Argv  []string `json:"argv"`
		Shell string   `json:"shell,omitempty"`
		// Dir is the command's directory relative to the tree's root
		// ("" = the root).
		Dir string `json:"dir"`
	} `json:"command"`
	// ProjectConfig is whether the tree has a .kran.toml; Rule the first of
	// its rules that matches the command line (sizes, os, gpu, priority,
	// firm, local; nil when none matches).
	ProjectConfig bool               `json:"project_config"`
	Rule          *PrintedRule       `json:"rule"`
	Requirements  proto.Requirements `json:"requirements"`
	Priority      proto.Priority     `json:"priority"`
	Labels        map[string]string  `json:"labels,omitempty"`
	NoFallback    bool               `json:"no_fallback,omitempty"`
	RerunMark     string             `json:"rerun_mark,omitempty"`
	// Setup is what runs in the job's workspace before the command when
	// its key files change; SetupFrom says where it came from:
	// ".kran.toml", "detected" (kran's own rule for the tree's lock files)
	// or "" (none).
	Setup     *proto.SetupSpec `json:"setup"`
	SetupFrom string           `json:"setup_from"`
	Sync      struct {
		Include []string `json:"include"`
		Exclude []string `json:"exclude"`
	} `json:"sync"`
	// Env: what .kran.toml sets (names and values: the tree's own
	// content), and the names forwarded from the caller's environment and
	// dropped as secrets (names only, never values).
	Env struct {
		Set       map[string]string `json:"set"`
		Forwarded []string          `json:"forwarded"`
		Dropped   []string          `json:"dropped"`
	} `json:"env"`
	// Notices are the lines kran run would print about the spec (a
	// forwarded secret), without the "kran: " prefix.
	Notices []string `json:"notices"`
	// Where names the tree and the machine; it differs between two trees
	// of one repository and is left out of a comparison.
	Where struct {
		Root   string `json:"root"`
		RepoID string `json:"repo_id"`
		Branch string `json:"branch,omitempty"`
		Git    bool   `json:"git"`
	} `json:"where"`
}

// PrintedRule is a .kran.toml rule as matched: its place among the rules
// (from 0) and its fields.
type PrintedRule struct {
	Index        int            `json:"index"`
	Match        string         `json:"match"`
	CPUs         float64        `json:"cpus,omitempty"`
	Mem          string         `json:"mem,omitempty"`
	Local        bool           `json:"local,omitempty"`
	OS           proto.OSPolicy `json:"os,omitempty"`
	GPU          bool           `json:"gpu,omitempty"`
	Priority     proto.Priority `json:"priority,omitempty"`
	Firm         bool           `json:"firm,omitempty"`
	RerunEvicted *bool          `json:"rerun_evicted,omitempty"`
}

// printSpec builds the job spec as `kran run` would (BuildSpec, with the
// same inputs: in.Project and in.Notice are wrapped) and describes it.
func printSpec(ctx context.Context, in SpecInput) (*PrintedSpec, error) {
	var pc *workspace.ProjectConfig
	load := in.Project
	if load == nil {
		load = workspace.LoadProjectConfig
	}
	in.Project = func(root string) (*workspace.ProjectConfig, error) {
		p, err := load(root)
		pc = p
		return p, err
	}
	out := &PrintedSpec{Format: PrintedSpecFormat, Kran: version.Info().Version, Notices: []string{}}
	in.Notice = func(msg string) { out.Notices = append(out.Notices, msg) }
	var dropped []string
	in.EnvDropped = func(names []string) { dropped = names }
	in.RuleMatched = func(i int, r *workspace.Rule) {
		out.Rule = &PrintedRule{Index: i, Match: r.Match, CPUs: r.CPUs, Mem: r.Mem, Local: r.Local, OS: r.OS, GPU: r.GPU,
			Priority: r.Priority, Firm: r.Firm, RerunEvicted: r.RerunEvicted}
	}
	in.TTY = nil
	spec, err := BuildSpec(ctx, in)
	if err != nil {
		return nil, err
	}
	if pc == nil {
		pc = &workspace.ProjectConfig{}
	}
	out.Command.Argv, out.Command.Shell, out.Command.Dir = spec.Argv, spec.Shell, filepath.ToSlash(spec.Workspace.Rel)
	out.ProjectConfig = pc.Path != ""
	out.Requirements, out.Priority, out.Labels = spec.Req, spec.Priority, spec.Labels
	out.NoFallback, out.RerunMark = spec.NoFallback, spec.RerunMark
	out.Setup = spec.Setup
	switch {
	case spec.Setup == nil:
	case pc.Setup != nil && pc.Setup.Run != "":
		out.SetupFrom = ".kran.toml"
	default:
		out.SetupFrom = "detected"
	}
	out.Sync.Include, out.Sync.Exclude = nonNilStrings(spec.SyncInclude), nonNilStrings(spec.SyncExclude)
	out.Env.Set = map[string]string{}
	for k, v := range pc.Env.Set {
		out.Env.Set[k] = v
	}
	out.Env.Forwarded = []string{}
	for k := range spec.Env {
		if _, set := pc.Env.Set[k]; !set {
			out.Env.Forwarded = append(out.Env.Forwarded, k)
		}
	}
	sort.Strings(out.Env.Forwarded)
	out.Env.Dropped = nonNilStrings(dropped)
	sort.Strings(out.Env.Dropped)
	out.Where.Root, out.Where.RepoID, out.Where.Branch, out.Where.Git = spec.Workspace.Root, spec.Workspace.RepoID, spec.Workspace.Branch, spec.Workspace.Git
	return out, nil
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func writePrintedSpec(w io.Writer, p *PrintedSpec) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(p)
}
