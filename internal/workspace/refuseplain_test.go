package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The origin never walks a directory inside a repository as a plain one,
// whatever the job says: it refuses before anything is listed, with the
// words of the client's refusal.
func TestScanRefusesAPlainDirectoryInsideARepository(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		setup func(t *testing.T) (root, marker string)
		lstat func(string) (os.FileInfo, error)
	}{
		{"the repository's root", func(t *testing.T) (string, string) {
			root, _ := repoWithSub(t)
			return root, filepath.Join(root, ".git")
		}, nil},
		{"a subdirectory", func(t *testing.T) (string, string) {
			root, sub := repoWithSub(t)
			return sub, filepath.Join(root, ".git")
		}, nil},
		{"a .git file", func(t *testing.T) (string, string) {
			dir := realTempDir(t)
			writeFile(t, dir, ".git", "gitdir: /gone\n")
			writeFile(t, dir, "sub/f", "x")
			return filepath.Join(dir, "sub"), filepath.Join(dir, ".git")
		}, nil},
		{"a link into a repository", func(t *testing.T) (string, string) {
			root, sub := repoWithSub(t)
			link := filepath.Join(realTempDir(t), "link")
			if err := os.Symlink(sub, link); err != nil {
				t.Fatal(err)
			}
			return link, filepath.Join(root, ".git")
		}, nil},
		{"a .git that cannot be looked at", func(t *testing.T) (string, string) {
			dir := realTempDir(t)
			writeFile(t, dir, "f", "x")
			return dir, filepath.Join(dir, ".git")
		}, func(p string) (os.FileInfo, error) { return nil, &fs.PathError{Op: "lstat", Path: p, Err: syscall.EIO} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, marker := c.setup(t)
			s := testScanner(t)
			if c.lstat != nil {
				s.lstat = c.lstat
			}
			s.plain = func(ctx context.Context, root string) ([]string, error) {
				t.Errorf("a file list of %s was built", root)
				return plainWalk(ctx, root)
			}
			m, err := s.Scan(ctx, proto.Workspace{Root: root, RepoID: "old", Name: "x"}, []string{"f"}, nil)
			var ge *GitError
			if !errors.As(err, &ge) || m != nil {
				t.Fatalf("manifest %+v, err = %v, want a *GitError and nothing", m, err)
			}
			// The client's refusal, word for word around the cause, and what
			// to do about an older client.
			for _, want := range []string{"workspace " + root + ": " + marker + " says this is a git repository, but git could not read it: ",
				"; nothing was synced and nothing ran (make `git -C " + root + " rev-parse --show-toplevel` work, then run it again)",
				"as a plain directory", "if that kran run is older than this daemon, upgrade it: kran upgrade"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("message %q lacks %q", err, want)
				}
			}
		})
	}
}

// A plain directory with no .git above is scanned as before, also where this
// process has a GIT_DIR of its own.
func TestScanTakesAPlainDirectoryOutsideAnyRepository(t *testing.T) {
	dir := realTempDir(t)
	writeFile(t, dir, "a.txt", "x")
	if m, err := dotGit(dir, os.Lstat); m != "" || err != nil {
		t.Fatalf("this test needs a temp dir outside any repository: %s %v", m, err)
	}
	t.Setenv("GIT_DIR", filepath.Join(dir, "elsewhere"))
	m, err := testScanner(t).Scan(context.Background(), proto.Workspace{Root: dir, RepoID: "p"}, nil, nil)
	if err != nil || !slices.Equal(manifestPaths(m), []string{"a.txt"}) {
		t.Fatalf("%+v, %v", m, err)
	}
}
