package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/estimate"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// RunFlags are the parsed flags of `kran run`.
type RunFlags struct {
	Local, Remote, AnyOS, Stdin, Quiet, JSONEvents, NoFallback, GPU, NoDocker, Firm bool
	// RerunEvicted and NoRerunEvicted override [submit] rerun_evicted;
	// RerunMark is where a restart is marked ("" both streams, "stderr").
	RerunEvicted, NoRerunEvicted bool
	RerunMark                    string
	// PrintSpec prints what kran would run (PrintedSpec) instead of running
	// it; Dir is the directory it is read for (default: the current one).
	PrintSpec               bool
	Dir                     string
	Node, Mem, Priority, Sh string
	// Tmpfs is --tmpfs: the size of the job's own exec tmpfs ("" default,
	// "0" none).
	Tmpfs            string
	CPUs             float64
	Labels, ExtraEnv []string
	// Needs is --needs: what a machine must offer to take the job
	// (proto.KnownNeeds).
	Needs []string
}

// SpecInput is everything BuildSpec needs, injectable for tests.
type SpecInput struct {
	Flags  RunFlags
	Argv   []string // command (empty when Flags.Sh is set)
	Cwd    string
	Env    []string
	Home   string
	TTY    *proto.TTY
	Owner  proto.Owner
	Now    time.Time
	PID    int
	Config *config.Config
	// Detect / project config are indirections so tests do not need git.
	Detect func(ctx context.Context, cwd string) (proto.Workspace, error)
	// CommonDir is the git common dir of a directory's worktree ("" = not
	// git); nil uses workspace.CommonDir.
	CommonDir func(ctx context.Context, dir string) string
	Project   func(root string) (*workspace.ProjectConfig, error)
	// GoVersion reports the local Go toolchain for dir ("1.26.2"); nil
	// uses `go env GOVERSION`.
	GoVersion func(ctx context.Context, dir string, env []string) string
	// Notice receives one-line messages for stderr (nil = dropped).
	Notice func(string)
	// EnvDropped receives the names the environment filter dropped as
	// secrets (names only; nil = not wanted).
	EnvDropped func([]string)
	// RuleMatched receives the .kran.toml rule that matched the command and
	// its place among the rules (nil = not wanted; not called when none
	// matches).
	RuleMatched func(index int, r *workspace.Rule)
}

var localhostRe = regexp.MustCompile(`(?i)(^|[^a-z0-9.-])(localhost|127\.0\.0\.1|0\.0\.0\.0|\[::1\])([^a-z0-9.-]|$)`)

// BuildSpec turns flags, project config and the environment into a JobSpec
// (SPEC §6.1 step 1).
func BuildSpec(ctx context.Context, in SpecInput) (proto.JobSpec, error) {
	f := in.Flags
	spec := proto.JobSpec{
		Cwd:         in.Cwd,
		Owner:       in.Owner,
		SubmittedAt: in.Now.UTC(),
		ClientPID:   in.PID,
		// How long this kran run redials a restarting daemon (a restart
		// need not wait for its queued job).
		ClientReconnect: int(proto.ClientReconnect / time.Second),
		NoFallback:      f.NoFallback || f.Remote,
		Stdin:           f.Stdin,
		TTY:             in.TTY,
	}
	if f.Sh != "" {
		spec.Shell = f.Sh
		spec.Argv = []string{shellName(in.Env), "-c", f.Sh}
	} else {
		spec.Argv = append([]string(nil), in.Argv...)
	}
	if len(spec.Argv) == 0 {
		return spec, usagef("no command given; try `kran run -- go test ./...` or `kran run --sh 'make test'`")
	}

	detect := in.Detect
	if detect == nil {
		detect = workspace.Detect
	}
	ws, wsErr := detect(ctx, in.Cwd)
	var gitErr *workspace.GitError
	if errors.As(wsErr, &gitErr) {
		// A repository git cannot read is no workspace: kran syncs nothing
		// and runs nothing (exit 125), here either.
		return spec, wsErr
	}
	if wsErr != nil {
		ws = proto.Workspace{Root: in.Cwd, Name: filepath.Base(in.Cwd)}
	}
	// The directory the command works in: where its leading cd goes
	// when that is another worktree of the same repository.
	runDir := in.Cwd
	if wsErr == nil {
		commonDir := in.CommonDir
		if commonDir == nil {
			commonDir = workspace.CommonDir
		}
		if t, dir, ok := cdWorktree(ctx, spec, in.Cwd, ws, detect, commonDir); ok {
			ws, runDir = t, dir
		}
	}
	spec.Workspace = ws

	loadProject := in.Project
	if loadProject == nil {
		loadProject = workspace.LoadProjectConfig
	}
	pc, err := loadProject(ws.Root)
	if err != nil {
		return spec, fmt.Errorf("%w (fix .kran.toml or run with --local)", err)
	}
	if pc == nil {
		pc = &workspace.ProjectConfig{}
	}

	cmdline := commandLine(spec)
	ruleIndex, rule := matchRuleIndex(pc.Rules, cmdline)
	if rule != nil && in.RuleMatched != nil {
		in.RuleMatched(ruleIndex, rule)
	}

	req := proto.Requirements{OS: proto.OSSame, Prefer: proto.PreferAuto}
	if in.Config != nil && in.Config.Submit.Prefer != "" {
		req.Prefer = in.Config.PreferMode()
	}
	// May kran start it again when its own memory lending ends it (SPEC
	// §6.1 step 8)? Only where this machine's [submit] rerun_evicted allows
	// it AND the repository's .kran.toml opts in (its rerun_evicted, or the
	// matching rule's): a machine-wide switch alone never makes a deploy
	// restartable. --rerun-evicted is the caller's word for this one job;
	// --no-rerun-evicted forbids it.
	req.RerunEvicted = rerunAllowed(in.Config, pc, cmdline)
	switch {
	case f.RerunEvicted && f.NoRerunEvicted:
		return spec, usagef("give --rerun-evicted or --no-rerun-evicted, not both")
	case f.RerunEvicted:
		req.RerunEvicted = true
	case f.NoRerunEvicted:
		req.RerunEvicted = false
	}
	switch f.RerunMark {
	case "", "both":
	case proto.RerunMarkStderr:
		spec.RerunMark = proto.RerunMarkStderr
	default:
		return spec, usagef("--rerun-mark %q: use both or stderr", f.RerunMark)
	}
	if pc.OS == proto.OSAny {
		req.OS = proto.OSAny
	}
	var memStr string
	var tmpfsAsk *int64
	if rule != nil {
		if n, set, err := rule.TmpfsBytes(); err != nil {
			return spec, usagef(".kran.toml rule: %v", err)
		} else if set {
			tmpfsAsk = &n
		}
		if rule.OS != "" {
			req.OS = rule.OS
		}
		req.CPUs = rule.CPUs
		memStr = rule.Mem
		req.GPU = rule.GPU
		req.Firm = rule.Firm
		if rule.Local {
			req.OriginOnly, req.OriginOnlyReason = true, "a rule in .kran.toml keeps this command local"
		}
	}
	// Explicit flags beat rules.
	if f.AnyOS {
		req.OS = proto.OSAny
	}
	if f.GPU {
		req.GPU = true
	}
	if f.Firm {
		req.Firm = true
	}
	for _, n := range f.Needs {
		if !slices.Contains(proto.KnownNeeds, n) {
			return spec, usagef("--needs %q: kran knows %s", n, strings.Join(proto.KnownNeeds, ", "))
		}
		if !req.Has(n) {
			req.Needs = append(req.Needs, n)
		}
	}
	if f.CPUs > 0 {
		req.CPUs = f.CPUs
	}
	if f.Mem != "" {
		memStr = f.Mem
	}
	if memStr != "" {
		n, err := config.ParseSize(memStr)
		if err != nil {
			return spec, usagef("--mem: %v", err)
		}
		req.Mem = n
	}
	if f.Tmpfs != "" {
		n, err := config.ParseSize(f.Tmpfs)
		if err != nil {
			return spec, usagef("--tmpfs: %v", err)
		}
		tmpfsAsk = &n
	}
	req.Tmpfs = tmpfsAsk
	if in.Notice != nil {
		for _, w := range pc.Warnings {
			in.Notice(w)
		}
		if n := tmpfsAsk; n != nil && *n > 0 {
			switch {
			case f.Local:
				in.Notice("--tmpfs does nothing for a job run with --local: it is not a container")
			case req.Mem > 0 && *n > req.Mem:
				in.Notice("--tmpfs " + config.FormatSize(*n) + " is more than --mem " + config.FormatSize(req.Mem) + ": tmpfs pages count in the job's memory, so the job is ended before it is full")
			}
		}
	}
	switch {
	case f.Local && f.Remote:
		return spec, usagef("--local and --remote cannot be combined")
	case f.Local:
		req.Prefer = proto.PreferLocal
	case f.Remote:
		req.Prefer = proto.PreferRemote
	}
	if f.Node != "" {
		req.Node = f.Node
	}
	req.Toolchains = workspace.ToolchainsAt(ws.Root, runDir)
	if isGoCommand(spec.Argv, spec.Shell) {
		// Pin the exact toolchain this machine uses (go.mod only names a
		// minimum), so a remote run compiles with the identical Go.
		gv := in.GoVersion
		if gv == nil {
			gv = localGoVersion
		}
		if v := gv(ctx, runDir, in.Env); v != "" {
			if req.Toolchains == nil {
				req.Toolchains = map[string]string{}
			}
			req.Toolchains["go"] = v
		}
	}
	// This kran run runs a job placed under its machine's reserve in a
	// scope of its own (SPEC §6.3).
	req.UnderReserveOK = true
	req.NoDocker = f.NoDocker || pc.Docker != nil && !*pc.Docker
	if req.Has(proto.NeedRootlessEngine) {
		// The class runs a rootless engine of its own, never with the
		// node's Docker socket (SPEC §6.15), and only in kran's container
		// on another machine: never here as the caller's process.
		req.NoDocker = true
		if f.Local {
			return spec, usagef("--needs rootless-engine runs the job only in kran's container on another machine that offers it; --local runs it here as your process")
		}
	}
	if reason := originOnlyReason(spec, ws, wsErr, in.Home); reason != "" && !req.OriginOnly {
		req.OriginOnly, req.OriginOnlyReason = true, reason
	}
	if !req.OriginOnly && wsErr == nil && ws.Git {
		if reason := unsyncedProgram(ctx, spec, ws, pc.Sync.Include, in.Home, envValue(in.Env, "PATH")); reason != "" {
			req.OriginOnly, req.OriginOnlyReason = true, reason
		}
	}
	// submit.prefer = "remote" in config.toml is a default, not --remote: a
	// job that can only run here stays here instead of failing with 125.
	if req.OriginOnly && req.Prefer == proto.PreferRemote && !f.Remote {
		req.Prefer = proto.PreferAuto
	}
	spec.Req = req

	// Priority: flag, rule, tty default.
	prio := proto.Priority(f.Priority)
	if prio == "" && rule != nil {
		prio = rule.Priority
	}
	if prio == "" {
		prio = proto.PriorityNormal
		if in.TTY != nil {
			prio = proto.PriorityHigh
		}
	}
	switch prio {
	case proto.PriorityHigh, proto.PriorityNormal, proto.PriorityLow:
	default:
		return spec, usagef("--priority %q: use high, normal or low", prio)
	}
	spec.Priority = prio

	explicit := append(append([]string(nil), pc.Env.Forward...), f.ExtraEnv...)
	var dropped []string
	spec.Env, dropped = FilterEnvDropped(in.Env, explicit)
	if in.EnvDropped != nil {
		in.EnvDropped(dropped)
	}
	if in.Notice != nil {
		for _, name := range forwardedSecrets(in.Env, pc.Env.Forward, f.ExtraEnv) {
			in.Notice(".kran.toml forwards " + name + " to other machines")
		}
	}
	for k, v := range pc.Env.Set {
		spec.Env[k] = v
	}

	if len(f.Labels) > 0 {
		spec.Labels = map[string]string{}
		for _, l := range f.Labels {
			k, v, ok := strings.Cut(l, "=")
			if !ok || k == "" {
				return spec, usagef("--label %q: use key=value", l)
			}
			spec.Labels[k] = v
		}
	}
	if pc.Setup != nil && pc.Setup.Run != "" {
		spec.Setup = &proto.SetupSpec{Run: pc.Setup.Run, Key: pc.Setup.Key}
	} else if s := workspace.DefaultSetup(ws.Root, spec.Argv); s != nil {
		spec.Setup = s
	}
	spec.SyncInclude, spec.SyncExclude = pc.Sync.Include, pc.Sync.Exclude
	return spec, nil
}

func commandLine(spec proto.JobSpec) string {
	if spec.Shell != "" {
		return spec.Shell
	}
	return strings.Join(spec.Argv, " ")
}

// shellName picks the shell for --sh strings. Only the base name travels so a
// target with a different layout still finds it on PATH; anything but bash or
// zsh becomes sh because agents write POSIX.
func shellName(env []string) string {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "SHELL="); ok {
			switch filepath.Base(v) {
			case "bash":
				return "bash"
			case "zsh":
				return "zsh"
			}
		}
	}
	return "sh"
}

// rerunAllowed is whether a job may be started again by the origin's and
// the repository's configuration (BuildSpec): the origin's [submit]
// rerun_evicted is the outer bound, the repository's opt-in the inner one
// (ProjectConfig.RerunEvictedFor: a false in any matching rule wins).
func rerunAllowed(cfg *config.Config, pc *workspace.ProjectConfig, cmdline string) bool {
	if cfg == nil || !cfg.Submit.RerunEvicted {
		return false
	}
	return pc.RerunEvictedFor(cmdline, globMatch)
}

// matchRule returns the first rule whose glob matches the command line.
func matchRule(rules []workspace.Rule, cmdline string) *workspace.Rule {
	_, r := matchRuleIndex(rules, cmdline)
	return r
}

// matchRuleIndex is the first rule that matches the command line and its
// place among the rules (-1, nil when none does).
func matchRuleIndex(rules []workspace.Rule, cmdline string) (int, *workspace.Rule) {
	for i := range rules {
		if globMatch(rules[i].Match, cmdline) {
			return i, &rules[i]
		}
	}
	return -1, nil
}

// globMatch supports * (any run, including spaces and slashes) and ?.
func globMatch(pattern, s string) bool {
	p, t := []rune(pattern), []rune(s)
	pi, ti, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]) && p[pi] != '*':
			pi++
			ti++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
		case star >= 0:
			pi = star + 1
			mark++
			ti = mark
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// cdWorktree is the workspace a command works in when its leading cd goes
// into another worktree of the same repository (SPEC §6.3): an agent of
// the lokalaise repository whose shell sits in the main clone
// (~/Development/Git/lokalaise) and runs `cd <worktrees>/lokalaise/<name>/
// product/backend && go test ./internal/x/` works in that worktree,
// not in the clone. That worktree is then the job's workspace (root, rel,
// branch): it is synced and runs elsewhere like any workspace job, where
// before the cd out of the clone kept it on the origin. The same
// repository is the same repo ID (root commit and origin URL, SPEC §6.7)
// and one git common dir: a linked worktree of the clone the caller is
// in, never a second clone (on a target of the same layout a cd into
// that clone's path would find the target's own stale checkout). Only an
// absolute target, written plainly at the very start of the command,
// counts: a container mounts the slot at the worktree's own path, so the
// cd as written finds it there, and a native target rewrites exactly that
// leading path to its slot (execenv.leadingCdToSlot); a relative one is
// relative to a directory the slot does not have. Anything else (no
// leading cd, a target in the workspace already, outside any worktree,
// another repository, a quoted path) leaves the workspace as detected,
// and unsyncedProgram judges the cd.
func cdWorktree(ctx context.Context, spec proto.JobSpec, cwd string, ws proto.Workspace,
	detect func(context.Context, string) (proto.Workspace, error), commonDir func(context.Context, string) string) (proto.Workspace, string, bool) {
	if !ws.Git || ws.RepoID == "" || spec.Shell == "" {
		return ws, "", false
	}
	dir, _, _, ok := workspace.LeadingCd(spec.Shell)
	if !ok || !filepath.IsAbs(dir) {
		return ws, "", false
	}
	dir = filepath.Clean(dir)
	if within(ws.Root, dir) {
		return ws, "", false
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return ws, "", false
	}
	t, err := detect(ctx, dir)
	if err != nil || !t.Git || t.RepoID != ws.RepoID || filepath.Clean(t.Root) == filepath.Clean(ws.Root) {
		return ws, "", false
	}
	// The path as written must lie in the worktree as git reports it
	// (symlinks resolved): that is the path the slot is mounted at.
	if !within(t.Root, dir) {
		return ws, "", false
	}
	if c := commonDir(ctx, dir); c == "" || c != commonDir(ctx, cwd) {
		return ws, "", false
	}
	return t, dir, true
}

// within reports whether path is root or below it.
func within(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// originOnlyReason reports why a job cannot leave the origin ("" = it can).
func originOnlyReason(spec proto.JobSpec, ws proto.Workspace, wsErr error, home string) string {
	if wsErr != nil {
		return "could not detect the workspace (" + wsErr.Error() + ")"
	}
	root := filepath.Clean(ws.Root)
	switch {
	case root == "/" || (home != "" && root == filepath.Clean(home)):
		return "not inside a project (no git repository here)"
	case !ws.Git && (root == "/tmp" || root == "/var/tmp" || root == os.TempDir()):
		return "not inside a project (shared temp directory)"
	case strings.HasPrefix(ws.Rel, ".."):
		return "the working directory is outside the workspace"
	case home != "" && !ws.Git && strings.HasPrefix(filepath.Clean(home), root+string(filepath.Separator)):
		return "not inside a project (directory contains your home)"
	}
	text := spec.Shell
	if text == "" {
		text = strings.Join(spec.Argv, " ")
	}
	if localhostRe.MatchString(text) {
		return "the command refers to localhost, which only exists on this machine"
	}
	return ""
}

// unsyncedProgram names a workspace file the command runs that would not
// reach another node (ignored by git, like a locally built bin/tool), or "".
// Run there, the job would fail with "No such file". Programs after a
// build step (make, go build, a package script, …) are not checked: the
// command may build them where it runs. Directories the target maintains
// itself (node_modules, .venv, target) count as present.
func unsyncedProgram(ctx context.Context, spec proto.JobSpec, ws proto.Workspace, include []string, home, pathEnv string) string {
	dir := spec.Cwd
	for _, w := range estimate.Commands(&spec) {
		base := filepath.Base(w[0])
		if base == "cd" {
			if len(w) > 1 && !strings.ContainsAny(w[1], "$~`") {
				if filepath.IsAbs(w[1]) {
					dir = w[1]
				} else {
					dir = filepath.Join(dir, w[1])
				}
				if rel, err := filepath.Rel(ws.Root, dir); err == nil && strings.HasPrefix(rel, "..") {
					if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
						return "it changes into " + w[1] + ", outside the workspace, which other nodes do not have"
					}
				}
			}
			continue
		}
		if mayBuild(w) {
			return ""
		}
		if p := homeTool(w[0], home, pathEnv); p != "" {
			return fmt.Sprintf("it runs %s from %s, which other nodes do not have", w[0], p)
		}
		progs := []string{w[0]}
		if scriptRunners[base] || strings.HasPrefix(base, "python") {
			for _, a := range w[1:] {
				if !strings.HasPrefix(a, "-") {
					progs = append(progs, a)
					break
				}
			}
		}
		for _, p := range progs {
			if !strings.Contains(p, "/") || strings.ContainsAny(p, "$~`*?") {
				continue
			}
			abs := p
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(dir, p)
			}
			rel, err := filepath.Rel(ws.Root, abs)
			if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
				continue // outside the workspace: not ours to judge
			}
			if fi, err := os.Stat(abs); err != nil || fi.IsDir() {
				continue
			}
			if !workspace.Synced(ctx, ws.Root, filepath.ToSlash(rel), include) {
				return fmt.Sprintf("it runs %s, which git ignores, so it would not be on another node (build it in the command, or list it in sync.include in .kran.toml)", p)
			}
		}
	}
	return ""
}

// homeTool returns the directory a bare command name resolves to when that
// is a personal bin directory in home (~/.local/bin/tool, ~/go/bin/x): such
// tools exist only on this machine. Toolchains kran provides on a target
// (mise installs, go, node, python, …) are not.
func homeTool(name, home, pathEnv string) string {
	if home == "" || strings.Contains(name, "/") || providedTools[name] || strings.HasPrefix(name, "python") {
		return ""
	}
	personal := []string{filepath.Join(home, ".local", "bin"), filepath.Join(home, "bin"), filepath.Join(home, "go", "bin")}
	for _, d := range filepath.SplitList(pathEnv) {
		if d == "" {
			continue
		}
		fi, err := os.Stat(filepath.Join(d, name))
		if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
			continue
		}
		for _, p := range personal {
			if filepath.Clean(d) == p {
				return strings.Replace(p, home, "~", 1)
			}
		}
		return "" // the first match decides, as for the shell
	}
	return ""
}

// providedTools are commands a target has or kran installs there.
var providedTools = map[string]bool{
	"go": true, "gofmt": true, "node": true, "npm": true, "npx": true, "pnpm": true, "pnpx": true, "yarn": true,
	"corepack": true, "bun": true, "deno": true, "pip": true, "pip3": true, "uv": true, "uvx": true, "cargo": true,
	"rustc": true, "rustup": true, "java": true, "mise": true, "git": true, "make": true, "docker": true,
}

var scriptRunners = map[string]bool{"sh": true, "bash": true, "zsh": true, "node": true, "bun": true, "deno": true, "ruby": true, "perl": true}

// mayBuild reports whether a command may produce programs a later part of
// the same command line runs.
func mayBuild(w []string) bool {
	base := filepath.Base(w[0])
	switch base {
	case "make", "gmake", "ninja", "cmake", "bazel", "just", "task", "npm", "pnpm", "yarn", "bun", "npx", "pnpx", "cp", "mv", "ln", "install", "tar", "unzip", "curl", "wget":
		return true
	case "go", "cargo":
		for _, a := range w[1:] {
			if a == "build" || a == "install" || a == "generate" {
				return true
			}
		}
	}
	return false
}

// forwardedSecrets lists the variables that a repo's env.forward sends
// although the filter would drop them as secrets (and the user did not ask
// with --env): the repo's own file decides that, so the user hears of it.
func forwardedSecrets(environ, forward, extra []string) []string {
	byName := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			byName[k] = v
		}
	}
	var out []string
	for _, name := range forward {
		v, set := byName[name]
		if !set || slices.Contains(extra, name) || slices.Contains(out, name) {
			continue
		}
		if isSecretEnv(name) || urlCredRe.MatchString(v) {
			out = append(out, name)
		}
	}
	return out
}

// envValue is name's value in an environment list ("" when unset).
func envValue(env []string, name string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(env[i], name+"="); ok {
			return v
		}
	}
	return ""
}
