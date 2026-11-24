package daemon_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/cli"
	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/daemon"
)

// A restored job that runs on its target waits for its kran run the whole
// redial window of the client: the real kran run (internal/cli's session)
// redials a daemon that restarted, the daemon's socket is out of its reach
// for longer than CLIReattachWait (a slow restart or a stalled client, as
// on 2026-11-24 when a precheck on mariuspc was canceled 30 s after the
// restore), and the run still ends with the job's own exit code.
func TestRealKranRunReconnectsToARestoredRunningJobAfterTheShortWait(t *testing.T) {
	a, b := daemon.ExtTwoNodes(t)
	_ = b
	home := daemon.ExtShortDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xc"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "xs"))
	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(repo, "f"), []byte("x"), 0o644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "f"}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "x"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	t.Chdir(repo)

	// The CLI reaches the daemon through a link that the test cuts and
	// restores: the client is "slow" without any change to its code.
	link := filepath.Join(home, "k.sock")
	os.Symlink(a.Sock(), link)

	gate := filepath.Join(home, "gate")
	script := "echo going; while [ ! -f " + gate + " ]; do sleep 0.05; done; echo done; exit 7"
	var out, errb safeBuf
	app := cli.NewApp()
	app.In = nil
	app.Out, app.Err = &out, &errb
	app.Dial = func(ctx context.Context) (client.Client, error) { return client.DialSocket(ctx, link) }
	code := make(chan int, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	go func() { code <- app.Execute(ctx, []string{"run", "--no-fallback", "--sh", script}) }()

	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(out.String(), "going") {
		if time.Now().After(deadline) {
			t.Fatalf("job did not start: stdout %q stderr %q", out.String(), errb.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	os.Remove(link)
	a.Stop()
	a.Start()
	// Slower than the daemon's short wait for a client, quicker than its
	// long one.
	tm := a.Timing()
	time.Sleep(tm.CLIReattachWait + (tm.CLIReconnectWait-tm.CLIReattachWait)/2)
	if id, ended, st := a.OnlyJob(); id == "" || ended {
		t.Fatalf("job %q is %q while the client is still redialing", id, st)
	}
	os.Symlink(a.Sock(), link)
	os.WriteFile(gate, nil, 0o600)
	select {
	case c := <-code:
		if c != 7 {
			t.Fatalf("exit %d, want the job's own 7\nstdout %q\nstderr %q", c, out.String(), errb.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("kran run did not end\nstdout %q\nstderr %q", out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "done") {
		t.Fatalf("stdout %q", out.String())
	}
}

// safeBuf is a buffer the CLI writes and the test reads.
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
