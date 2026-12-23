package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// fakeGit puts a shell script in git's place for the rest of the test. In
// the script, $REAL is the real git.
func fakeGit(t *testing.T, script string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nREAL='"+real+"'\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// noGit leaves nothing named git on PATH.
func noGit(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
}

// noGitDir: GIT_DIR (set inside git hooks) claims a repository by itself.
func noGitDir(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_DIR", "")
	os.Unsetenv("GIT_DIR")
}

const dubious = `echo "fatal: detected dubious ownership in repository at '/w'" >&2; echo "To add an exception for this directory, call:" >&2; exit 128`

func wantNoWorkspace(t *testing.T, ws proto.Workspace, err error, wants ...string) {
	t.Helper()
	var ge *GitError
	if !errors.As(err, &ge) {
		t.Fatalf("workspace %+v, err = %v, want a *GitError", ws, err)
	}
	if ws != (proto.Workspace{}) {
		t.Fatalf("a workspace beside the error: %+v", ws)
	}
	for _, w := range append(wants, "nothing was synced and nothing ran", ge.Dir) {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("message %q lacks %q", err, w)
		}
	}
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("message spans lines: %q", err)
	}
}

// repoWithSub is a work tree whose root .gitignore keeps files below sub/
// off other machines.
func repoWithSub(t *testing.T) (root, sub string) {
	t.Helper()
	root = newRepo(t)
	writeFile(t, root, ".gitignore", "secrets/\n*.apikey\n.overmind.env\nbin/\n")
	for _, f := range []string{"sub/main.go", "sub/secrets/token.txt", "sub/x.apikey", "sub/.overmind.env", "sub/bin/tool"} {
		writeFile(t, root, f, f)
	}
	return root, filepath.Join(root, "sub")
}

// A repository git cannot read is no workspace: a plain directory in its
// place would be walked without the root .gitignore and ship what it
// ignores.
func TestAFailingGitNeverShipsWhatGitIgnores(t *testing.T) {
	noGitDir(t)
	ctx := context.Background()
	root, sub := repoWithSub(t)
	ignored := []string{"secrets/token.txt", "x.apikey", ".overmind.env", "bin/tool"}
	manifest := func(ws proto.Workspace) []string {
		m, err := testScanner(t).Scan(ctx, ws, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return manifestPaths(m)
	}
	good, err := Detect(ctx, sub)
	if err != nil || !good.Git || good.Root != root {
		t.Fatalf("with a working git: %+v, %v", good, err)
	}
	if got := manifest(good); !slices.Equal(got, []string{".gitignore", "sub/main.go"}) {
		t.Fatalf("with a working git the manifest is %v", got)
	}

	fakeGit(t, `case " $* " in *" rev-parse "*) echo "fatal: unable to access the repository" >&2; exit 128;; esac
exec "$REAL" "$@"`)
	ws, err := Detect(ctx, sub)
	if err == nil {
		got := manifest(ws)
		for _, f := range ignored {
			if slices.Contains(got, f) {
				t.Errorf("EXPOSURE: the manifest of %s holds %s, which the root .gitignore ignores", ws.Root, f)
			}
		}
	}
	wantNoWorkspace(t, ws, err, "unable to access the repository", filepath.Join(root, ".git"))
}

func TestDetectFailsWhenGitFailsInsideARepository(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T) (dir string, wants []string)
	}{
		{"dubious ownership", func(t *testing.T) (string, []string) {
			root, sub := repoWithSub(t)
			fakeGit(t, dubious)
			return sub, []string{"dubious ownership", "To add an exception", filepath.Join(root, ".git")}
		}},
		{"no git binary", func(t *testing.T) (string, []string) {
			_, sub := repoWithSub(t)
			noGit(t)
			return sub, []string{"executable file not found"}
		}},
		{"a .git file whose repository is gone", func(t *testing.T) (string, []string) {
			dir := realTempDir(t)
			writeFile(t, dir, ".git", "gitdir: "+filepath.Join(dir, "gone")+"\n")
			writeFile(t, dir, "sub/f", "x")
			// git's own words for it changed after 2.43.
			return filepath.Join(dir, "sub"), []string{"git could not read it: git rev-parse", filepath.Join(dir, ".git")}
		}},
		{"an answer that is no work tree", func(t *testing.T) (string, []string) {
			_, sub := repoWithSub(t)
			fakeGit(t, `echo /somewhere`)
			return sub, []string{"instead of a work tree"}
		}},
		{"GIT_DIR names the repository", func(t *testing.T) (string, []string) {
			dir := realTempDir(t)
			t.Setenv("GIT_DIR", filepath.Join(dir, "gone"))
			return dir, []string{"GIT_DIR", "not a git repository"}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			noGitDir(t)
			dir, wants := c.setup(t)
			ws, err := Detect(context.Background(), dir)
			wantNoWorkspace(t, ws, err, wants...)
		})
	}
}

// A .git that cannot be looked at is not proven absent.
func TestDetectFailsWhenItCannotRuleARepositoryOut(t *testing.T) {
	noGitDir(t)
	dir := realTempDir(t)
	fakeGit(t, dubious)
	d := &detector{git: newListRunner(), lstat: func(p string) (os.FileInfo, error) {
		return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.EIO}
	}}
	ws, err := d.detect(context.Background(), dir)
	wantNoWorkspace(t, ws, err, "cannot be looked at", "input/output error")
}

// Where no repository is claimed at or above the directory, a failing git
// leaves a plain directory, as before.
func TestDetectIsPlainOnlyWithoutARepository(t *testing.T) {
	for _, c := range []struct {
		name string
		git  func(t *testing.T)
	}{
		{"git says it is no repository", func(*testing.T) {}},
		{"dubious ownership", func(t *testing.T) { fakeGit(t, dubious) }},
		{"no git binary", noGit},
	} {
		t.Run(c.name, func(t *testing.T) {
			noGitDir(t)
			dir := realTempDir(t)
			if m, err := gitMarker(dir, os.Lstat); m != "" || err != nil {
				t.Fatalf("this test needs a temp dir outside any repository: %s %v", m, err)
			}
			c.git(t)
			ws, err := Detect(context.Background(), dir)
			if err != nil || ws.Git || ws.Root != dir || ws.RepoID == "" {
				t.Fatalf("%+v, %v: want the plain directory", ws, err)
			}
		})
	}
}

// A git too slow to find the work tree: no workspace once it shows no
// progress, and nothing but that question was ever asked: no file list.
func TestDetectGivesNoWorkspaceWhenGitHangs(t *testing.T) {
	noGitDir(t)
	root, sub := repoWithSub(t)
	s := newScripted(t, `read x`)
	var asked []string
	hang := s.l.command
	s.l.command = func(ctx context.Context, dir string, args ...string) *exec.Cmd {
		asked = append(asked, strings.Join(args, " "))
		return hang(ctx, dir, args...)
	}
	var ws proto.Workspace
	done := make(chan error, 1)
	go func() {
		var err error
		ws, err = (&detector{git: s.l, lstat: os.Lstat}).detect(context.Background(), sub)
		done <- err
	}()
	s.result = done
	s.look(0) // git runs: its start is read
	s.look(listIdle - time.Second)
	s.look(time.Second)
	err := s.end()
	wantNoWorkspace(t, ws, err, "git rev-parse in "+sub+": gave up after 5m0s", "no progress for 5m0s", filepath.Join(root, ".git"))
	var le *ListError
	if !errors.As(err, &le) || strings.Contains(err.Error(), "paths listed") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(asked, []string{"rev-parse --show-toplevel --git-common-dir"}) {
		t.Fatalf("git was asked %q, want only for the work tree", asked)
	}
}

// Finding the work tree is bound on no progress too: minutes of a git that
// works are waited for, and its answer counts.
func TestDetectWaitsForASlowGit(t *testing.T) {
	noGitDir(t)
	root, sub := repoWithSub(t)
	s := newScripted(t, `read x; printf '%s\n%s\n' '`+root+`' '`+filepath.Join(root, ".git")+`'`)
	s.busy = 1
	var ws proto.Workspace
	done := make(chan error, 1)
	go func() {
		var err error
		ws, err = (&detector{git: s.l, lstat: os.Lstat}).detect(context.Background(), sub)
		done <- err
	}()
	s.result = done
	s.look(0)
	for range 3 {
		s.look(4 * time.Minute)
	}
	s.step()
	if err := s.end(); err != nil || !ws.Git || ws.Root != root || ws.Rel != "sub" {
		t.Fatalf("%+v, %v", ws, err)
	}
}
