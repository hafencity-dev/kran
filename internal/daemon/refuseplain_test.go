package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// oldClientSpec is what an older kran run submitted when git failed in a
// subdirectory of a repository: the subdirectory as a plain workspace.
func oldClientSpec(root, script string) proto.JobSpec {
	return shSpec(proto.Workspace{Root: root, RepoID: "old-" + filepath.Base(root), Name: filepath.Base(root)}, script)
}

// twoWithScanner is a's real scanner (wrapped by wrap) and a placement on b.
func twoWithScanner(t *testing.T, wrap func(workspace.Scanner) workspace.Scanner) (*testNode, *testNode) {
	t.Helper()
	s, err := workspace.NewScanner(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	a.realScan = s
	if wrap != nil {
		a.realScan = wrap(s)
	}
	b.start()
	a.start()
	c.waitOnline("a", "b")
	return a, b
}

func wantRefused(t *testing.T, res *cliResult, err error, b *testNode, marker string) {
	t.Helper()
	if err != nil || res.exit == nil || res.exit.Code != proto.ExitInfra || res.exit.State != proto.JobInfraErr || res.exit.Fallback {
		t.Fatalf("%v %+v, want the job ended with 125", err, res.exit)
	}
	for _, want := range []string{marker + " says this is a git repository, but git could not read it: ", "nothing was synced and nothing ran",
		"if that kran run is older than this daemon, upgrade it", "this start never asked b to run the command"} {
		if !strings.Contains(res.exit.Reason, want) {
			t.Errorf("reason %q lacks %q", res.exit.Reason, want)
		}
	}
	b.exec.mu.Lock()
	started := len(b.exec.started)
	b.exec.mu.Unlock()
	if started != 0 {
		t.Errorf("%d commands started on b", started)
	}
	waitFor(t, 10*time.Second, "nothing held on b", func() bool { return b.exec.heldSlots() == 0 })
}

// The daemon refuses a plain job inside a repository: it ends, goes to no
// other place and sends nothing. A plain directory outside any runs.
func TestTheOriginRefusesAPlainJobInsideARepository(t *testing.T) {
	a, b := twoWithScanner(t, nil)
	repo := t.TempDir()
	sub := filepath.Join(repo, "sub")
	for _, d := range []string{filepath.Join(repo, ".git"), sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sub, "token"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), oldClientSpec(sub, "touch ran"), cliOpts{})
	real, _ := filepath.EvalSymlinks(repo)
	wantRefused(t, res, err, b, filepath.Join(real, ".git"))
	if _, err := os.Stat(filepath.Join(sub, "ran")); err == nil {
		t.Error("the command ran on the origin")
	}

	plain := workspaceDir(t, map[string]string{"f": "plain\n"})
	res, err = runCLI(ctx, a.sock(), shSpec(plain, "cat f"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "plain\n" {
		t.Fatalf("a plain directory outside any repository: %v %+v %q", err, res.exit, res.out())
	}
}

// gitAppears makes a repository of root while the first scan's files are
// being sent: the sync scans again.
type gitAppears struct {
	workspace.Scanner
	root string
	once sync.Once
}

func (g *gitAppears) Open(hash string) (workspace.ReadSeekCloser, int64, error) {
	first := false
	g.once.Do(func() {
		first = true
		os.Mkdir(filepath.Join(g.root, ".git"), 0o755)
	})
	if first {
		return nil, 0, fmt.Errorf("blob %s: %w", hash, workspace.ErrBlobChanged)
	}
	return g.Scanner.Open(hash)
}

func TestTheOriginRefusesAPlainJobAtTheRescanDuringSync(t *testing.T) {
	ws := workspaceDir(t, map[string]string{"in.txt": "payload\n"})
	a, b := twoWithScanner(t, func(s workspace.Scanner) workspace.Scanner { return &gitAppears{Scanner: s, root: ws.Root} })
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "cat in.txt"), cliOpts{})
	real, _ := filepath.EvalSymlinks(ws.Root)
	wantRefused(t, res, err, b, filepath.Join(real, ".git"))
}
