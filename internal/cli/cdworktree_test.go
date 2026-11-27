package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestCdIntoLinkedWorktreeIsItsWorkspace: a lokalaise agent's shell sits in
// the main clone (~/Development/Git/lokalaise) and its command changes into
// a linked worktree of the same repository first (cd
// <worktrees>/lokalaise/<name>/product/backend && go test …). The
// job's workspace is that worktree (root, rel, branch), so it is synced
// and may run elsewhere; before, the cd out of the clone kept it on the
// origin ("it changes into …, outside the workspace"). A cd into a
// directory outside any worktree, into another repository or a second
// clone of it, still keeps it here, and so do a relative cd into the
// worktree (the slot has no directory it would be relative to), a quoted
// path and a cd the line goes on past when it fails.
func TestCdIntoLinkedWorktreeIsItsWorkspace(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(p, body string) {
		t.Helper()
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	clone := filepath.Join(base, "Development", "Git", "lokalaise")
	write(filepath.Join(clone, "product", "backend", "go.mod"), "module example.com/backend\n\ngo 1.26\n")
	git(clone, "init", "-q", "-b", "main")
	git(clone, "remote", "add", "origin", "git@github.com:example/lokalaise.git")
	git(clone, "add", "-A")
	git(clone, "commit", "-q", "-m", "root")
	wt := filepath.Join(base, "worktrees", "lokalaise", "fix-landing")
	os.MkdirAll(filepath.Dir(wt), 0o755)
	git(clone, "worktree", "add", "-q", "-b", "fix/landing", wt)
	other := filepath.Join(base, "worktrees", "other-repo")
	write(filepath.Join(other, "x.txt"), "x")
	git(other, "init", "-q", "-b", "main")
	git(other, "add", "-A")
	git(other, "commit", "-q", "-m", "other")
	plain := filepath.Join(base, "scratch", "logs")
	os.MkdirAll(plain, 0o755)
	// A second clone of the same repository: the same repo ID, another git
	// common dir. On a target of the same layout a cd into its path would
	// find that target's own checkout, so it stays here.
	second := filepath.Join(base, "Development", "Git", "lokalaise-2")
	git(base, "clone", "-q", clone, second)
	git(second, "remote", "set-url", "origin", "git@github.com:example/lokalaise.git")

	pkg := filepath.Join(wt, "product", "backend")
	for _, tc := range []struct {
		name, shell string
		root, rel   string // "" root: the clone stays the workspace
		branch      string
		originOnly  string // substring of the reason, "" = may leave
	}{
		{name: "linked worktree", shell: "cd " + pkg + " && go test ./internal/land/ -run TestSubmit",
			root: wt, rel: "product/backend", branch: "fix/landing"},
		{name: "linked worktree root", shell: "cd " + wt + "; make lint", root: wt, branch: "fix/landing"},
		{name: "outside any worktree", shell: "cd " + plain + " && go test ./...", originOnly: "outside the workspace"},
		{name: "another repository", shell: "cd " + other + " && go test ./...", originOnly: "outside the workspace"},
		{name: "relative cd", shell: "cd ../../../worktrees/lokalaise/fix-landing && go test ./...", originOnly: "outside the workspace"},
		{name: "not the leading command", shell: "true && cd " + pkg + " && go test ./...", originOnly: "outside the workspace"},
		{name: "inside the clone", shell: "cd " + filepath.Join(clone, "product", "backend") + " && go test ./..."},
		{name: "a second clone", shell: "cd " + second + " && go test ./...", originOnly: "outside the workspace"},
		{name: "a quoted path", shell: "cd '" + pkg + "' && go test ./...", originOnly: "outside the workspace"},
		{name: "a cd the line goes on past", shell: "cd " + pkg + " || exit 1; go test ./...", originOnly: "outside the workspace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput()
			in.Detect = nil // the real detection, over the repositories above
			in.Project = nil
			in.Cwd = clone
			in.Home = filepath.Join(base, "home")
			in.Flags = RunFlags{Sh: tc.shell}
			var goDir string
			in.GoVersion = func(_ context.Context, dir string, _ []string) string { goDir = dir; return "" }
			spec, err := BuildSpec(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			ws := spec.Workspace
			wantRoot := tc.root
			if wantRoot == "" {
				wantRoot = clone
			}
			if ws.Root != wantRoot || (tc.root != "" && (ws.Rel != tc.rel || ws.Branch != tc.branch)) {
				t.Errorf("workspace %+v, want root %s rel %q branch %q", ws, wantRoot, tc.rel, tc.branch)
			}
			if !spec.Req.UnderReserveOK {
				t.Error("this kran run runs a job under the reserve in its own scope: it says so")
			}
			if wantDir := filepath.Join(wt, tc.rel); tc.root != "" && strings.Contains(tc.shell, "go test") && goDir != wantDir {
				t.Errorf("Go pinned from %s, want the worktree's %s", goDir, wantDir)
			}
			if spec.Cwd != clone {
				t.Errorf("cwd %s: the origin's own run starts where the caller is", spec.Cwd)
			}
			r := spec.Req
			if (tc.originOnly == "") == r.OriginOnly || !strings.Contains(r.OriginOnlyReason, tc.originOnly) {
				t.Errorf("origin_only %v (%q), want reason %q", r.OriginOnly, r.OriginOnlyReason, tc.originOnly)
			}
		})
	}
}

// TestCdWorktreeNeedsTheSameRepoID: the same repository is the same repo
// ID (and one git common dir); a detected workspace with another one stays
// out.
func TestCdWorktreeNeedsTheSameRepoID(t *testing.T) {
	dir := t.TempDir()
	ws := proto.Workspace{Root: "/home/u/Development/Git/lokalaise", RepoID: "lok", Git: true}
	spec := proto.JobSpec{Shell: "cd " + dir + " && go test ./...", Argv: []string{"sh", "-c", "cd " + dir + " && go test ./..."}}
	same := func(context.Context, string) string { return "/home/u/Development/Git/lokalaise/.git" }
	for id, want := range map[string]bool{"lok": true, "other": false, "": false} {
		detect := func(context.Context, string) (proto.Workspace, error) {
			return proto.Workspace{Root: dir, RepoID: id, Git: true}, nil
		}
		if _, _, ok := cdWorktree(context.Background(), spec, ws.Root, ws, detect, same); ok != want {
			t.Errorf("repo ID %q: taken %v, want %v", id, ok, want)
		}
	}
}
