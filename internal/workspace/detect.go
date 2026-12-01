package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hafencity-dev/kran/internal/paths"
	"github.com/hafencity-dev/kran/internal/proto"
)

// gitTimeout bounds the git calls that describe a work tree once it is
// found (its branch, its repository ID); a hung git (network filesystem,
// lock contention) must not hang `kran run`. Finding the work tree has the
// listing's bounds instead (listing.go).
const gitTimeout = 10 * time.Second

// GitError: a git repository is claimed where kran was asked to run, and
// git could not say which work tree that is. kran then has no workspace: it
// syncs nothing and runs nothing. A plain directory in its place would send
// another machine files git ignores: the root .gitignore, .git/info/exclude
// and the global excludes are never read by a walk below them (SPEC §6.7).
type GitError struct {
	Dir    string // the directory kran was asked about
	Marker string // what claims a repository: a .git, or GIT_DIR
	Err    error
}

func (e *GitError) Error() string {
	return fmt.Sprintf("workspace %s: %s says this is a git repository, but git could not read it: %s; nothing was synced and nothing ran (make `git -C %s rev-parse --show-toplevel` work, then run it again)",
		e.Dir, e.Marker, oneLine(e.Err.Error()), e.Dir)
}

func (e *GitError) Unwrap() error { return e.Err }

// oneLine joins the lines of a message (git's hints span several).
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// gitMarker names what claims a git repository for dir: GIT_DIR, or the
// first .git (a directory, a file or a link, valid or not) at or above it;
// "" when there is provably none. A .git that cannot be looked at counts as
// one: only a plain "does not exist" rules it out.
func gitMarker(dir string, lstat func(string) (os.FileInfo, error)) (string, error) {
	if os.Getenv("GIT_DIR") != "" {
		return "GIT_DIR", nil
	}
	return dotGit(dir, lstat)
}

// dotGit is gitMarker's walk: the first .git at or above dir.
func dotGit(dir string, lstat func(string) (os.FileInfo, error)) (string, error) {
	for {
		p := filepath.Join(dir, ".git")
		_, err := lstat(p)
		switch {
		case err == nil:
			return p, nil
		case !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR):
			return p, err
		}
		up := filepath.Dir(dir)
		if up == dir {
			return "", nil
		}
		dir = up
	}
}

// refusePlain is the origin's own check of a job that asks for root to be
// synced as a plain directory, whatever kran run submitted it (an older one
// fell back to that on any git failure): a *GitError where a .git is at or
// above root. GIT_DIR is not looked at: it is the submitter's environment,
// never this process's.
func refusePlain(root string, lstat func(string) (os.FileInfo, error)) error {
	dir := root
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	marker, merr := dotGit(dir, lstat)
	if marker == "" {
		return nil
	}
	// The job does not say which kran submitted it, so whether that one is
	// older than this daemon is said as a condition.
	err := errors.New("the kran run that submitted the job asked for it as a plain directory, whose walk skips the repository's ignore rules (if that kran run is older than this daemon, upgrade it: kran upgrade)")
	if merr != nil {
		err = fmt.Errorf("%w (and %s cannot be looked at: %v)", err, marker, merr)
	}
	return &GitError{Dir: root, Marker: marker, Err: err}
}

// detector finds work trees. Its fields are the seams the tests drive it by.
type detector struct {
	git   *listRunner
	lstat func(string) (os.FileInfo, error)
}

func detect(ctx context.Context, cwd string) (proto.Workspace, error) {
	return (&detector{git: newListRunner(), lstat: os.Lstat}).detect(ctx, cwd)
}

func (d *detector) detect(ctx context.Context, cwd string) (proto.Workspace, error) {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return proto.Workspace{}, fmt.Errorf("resolve %s: %w", cwd, err)
	}
	// git reports the toplevel with symlinks resolved; resolve cwd the same
	// way so Rel never starts with "..".
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	if fi, err := os.Stat(abs); err != nil {
		return proto.Workspace{}, fmt.Errorf("workspace %s: %w", abs, err)
	} else if !fi.IsDir() {
		return proto.Workspace{}, fmt.Errorf("workspace %s: not a directory", abs)
	}

	// Bound on no progress like the listing, not on total time: on an
	// overloaded disk git is slow, not broken.
	out, err := d.git.run(ctx, abs, abs, "rev-parse", "--show-toplevel", "--git-common-dir")
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if err == nil && (len(lines) < 2 || lines[0] == "") {
		err = fmt.Errorf("git rev-parse answered %q instead of a work tree and its git directory", out)
	}
	if err != nil {
		// A plain directory only where no repository is claimed at all.
		// Whatever git says otherwise (too slow, "dubious ownership", no
		// git, a .git file whose repository is gone: "not a git
		// repository"), there is no workspace.
		marker, merr := gitMarker(abs, d.lstat)
		if marker == "" {
			return plainWorkspace(abs), nil
		}
		var le *ListError
		if errors.As(err, &le) {
			le.Doing = "git rev-parse in"
		}
		if merr != nil {
			err = fmt.Errorf("%w (and %s cannot be looked at: %v)", err, marker, merr)
		}
		return proto.Workspace{}, &GitError{Dir: abs, Marker: marker, Err: err}
	}
	root := filepath.Clean(lines[0])
	commonDir := lines[1]
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(abs, commonDir)
	}

	ws := proto.Workspace{Root: root, Git: true, Name: filepath.Base(root)}
	ws.Rel = relWithin(root, abs)
	if b, err := git(ctx, root, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
		ws.Branch = strings.TrimSpace(string(b))
	}
	ws.RepoID = gitRepoID(ctx, root, commonDir)
	return ws, nil
}

// plainWorkspace is the non-git fallback: the cwd itself, identified by
// path and host so two machines never share an ID by accident.
func plainWorkspace(abs string) proto.Workspace {
	host, _ := os.Hostname()
	return proto.Workspace{
		Root:   abs,
		RepoID: hashID("path", abs, strings.ToLower(host)),
		Name:   filepath.Base(abs),
	}
}

// gitRepoID follows SPEC §6.7: root commit + normalized origin URL, so every
// worktree and clone of the same project shares slots and blobs on targets.
func gitRepoID(ctx context.Context, root, commonDir string) string {
	rootCommit := rootCommitOf(ctx, root, commonDir)
	var remote string
	if b, err := git(ctx, root, "config", "--get", "remote.origin.url"); err == nil {
		remote = NormalizeRemote(strings.TrimSpace(string(b)))
	}
	if rootCommit == "" && remote == "" {
		// Empty repository without remote: the common dir is shared by all
		// linked worktrees, so it still identifies the repo on this host.
		host, _ := os.Hostname()
		if real, err := filepath.EvalSymlinks(commonDir); err == nil {
			commonDir = real
		}
		return hashID("gitdir", filepath.Clean(commonDir), strings.ToLower(host))
	}
	return hashID("git", rootCommit, remote)
}

// rootCommitOf finds the repository's original root commit. Walking the
// whole history costs tens of milliseconds on big repos (seconds on huge
// ones) and runs on every `kran run`, so the answer is cached per git common
// dir: a repository's root commit never changes.
func rootCommitOf(ctx context.Context, root, commonDir string) string {
	if real, err := filepath.EvalSymlinks(commonDir); err == nil {
		commonDir = real
	}
	cache := filepath.Join(paths.CacheDir(), "rootcommit", hashID(filepath.Clean(commonDir))[:24])
	if b, err := os.ReadFile(cache); err == nil {
		if c := strings.TrimSpace(string(b)); len(c) >= 40 {
			return c
		}
	}
	b, err := git(ctx, root, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		return ""
	}
	// Several roots happen after merging unrelated histories; the last line
	// is the oldest (rev-list sorts newest first), which is the project's
	// original root and is shared by every branch.
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return ""
	}
	c := fields[len(fields)-1]
	if os.MkdirAll(filepath.Dir(cache), 0o700) == nil {
		if f, err := os.CreateTemp(filepath.Dir(cache), ".tmp-*"); err == nil {
			_, werr := f.WriteString(c + "\n")
			if f.Close() == nil && werr == nil {
				os.Rename(f.Name(), cache)
			}
			os.Remove(f.Name())
		}
	}
	return c
}

func hashID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// NormalizeRemote maps the many spellings of a remote URL to one form:
// "git@github.com:Org/Repo.git", "https://user@github.com/org/repo/" and
// "ssh://git@github.com:22/org/repo" all become "github.com/org/repo".
func NormalizeRemote(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	if i := strings.Index(u, "://"); i >= 0 {
		scheme := strings.ToLower(u[:i])
		u = u[i+3:]
		if scheme == "file" {
			return filepath.Clean(strings.TrimSuffix(u, ".git"))
		}
	} else if strings.HasPrefix(u, "/") || strings.HasPrefix(u, ".") {
		return filepath.Clean(strings.TrimSuffix(strings.TrimSuffix(u, "/"), ".git"))
	} else if i := strings.Index(u, ":"); i >= 0 && !strings.Contains(u[:i], "/") {
		// scp-like syntax user@host:path
		u = u[:i] + "/" + strings.TrimPrefix(u[i+1:], "/")
	}
	if i := strings.Index(u, "@"); i >= 0 && i < strings.Index(u+"/", "/") {
		u = u[i+1:]
	}
	host, path, _ := strings.Cut(u, "/")
	if h, port, ok := strings.Cut(host, ":"); ok && isDigits(port) {
		host = h
	}
	path = strings.Trim(path, "/")
	path = strings.TrimSuffix(path, ".git")
	path = strings.Trim(path, "/")
	return strings.ToLower(host + "/" + path)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// relWithin returns p relative to root in slash form, "" for root itself.
// Paths outside root yield "" as well; callers that care check for that
// separately (the CLI marks such jobs origin-only).
func relWithin(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	return filepath.ToSlash(rel)
}

// git runs a git command in dir with optional locks disabled, so scanning
// never contends with the user's own git operations for index.lock.
func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	return gitWithin(ctx, gitTimeout, dir, args...)
}

// gitCommand is every git call's command: optional locks disabled, messages
// in English.
func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	return cmd
}

// gitWithin is git with its own time limit (the listing of a work tree has
// bounds of its own, listing.go).
func gitWithin(ctx context.Context, limit time.Duration, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := gitCommand(ctx, dir, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// Killed at the limit: its stderr is empty, so say what
			// happened (a loaded machine's disk, seen on 2026-11-20).
			return out, fmt.Errorf("git %s: timed out after %s (the machine may be overloaded)", strings.Join(args, " "), limit)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
		}
		return out, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// CommonDir is the git common directory of the worktree dir lies in, with
// symlinks resolved ("" outside git): every linked worktree of one
// repository shares it, a second clone does not.
func CommonDir(ctx context.Context, dir string) string {
	out, err := git(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return ""
	}
	c := strings.TrimSpace(string(out))
	if c == "" {
		return ""
	}
	if !filepath.IsAbs(c) {
		c = filepath.Join(dir, c)
	}
	if real, err := filepath.EvalSymlinks(c); err == nil {
		c = real
	}
	return filepath.Clean(c)
}
