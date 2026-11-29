package link

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/version"
)

// TestMain lets the test binary double as a fake `kran`: when it is invoked
// under the name "kran" it behaves like the real subcommands link needs on the
// remote side (internal link-*, setup).
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "kran" {
		os.Exit(fakeKran(os.Args[1:]))
	}
	// Unless a test sets its own bases, the default GitHub hosts answer 404.
	dead := httptest.NewServer(http.NotFoundHandler())
	defaultDownloadBase, defaultAPIBase = dead.URL, dead.URL
	code := m.Run()
	dead.Close()
	os.Exit(code)
}

// The wait for a restarted peer daemon runs on a clock the tests drive:
// a sleep moves it on, nothing waits for real. A test that waits calls
// fakeClockReset first: past ten minutes from there the sleep fails, so a
// wait without a bound ends and its test says so.
var fakeClockReset func()

func init() {
	var mu sync.Mutex
	now := time.Date(2026, 11, 15, 23, 0, 0, 0, time.UTC)
	start := now
	fakeClockReset = func() { mu.Lock(); start = now; mu.Unlock() }
	daemonClock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	daemonSleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		if now.Sub(start) > 10*time.Minute {
			return errors.New("waited ten minutes on the fake clock")
		}
		now = now.Add(d)
		return nil
	}
}

// fakePrepare is `kran internal prepare-runtime [--find V]` of the fake
// kran. Files in the state dir script it: fake-prepare-old lists the
// versions that do not know the command (older than it), fake-prepare-fail
// holds the engine's error for a failed prepare, fake-prepare-state another
// state than "none", fake-images the versions whose runner image is there.
// Every call is noted in events.log (as is a service restart).
func fakePrepare(args []string, sd string) int {
	if b, _ := os.ReadFile(filepath.Join(sd, "fake-prepare-old")); strings.Contains("\n"+string(b)+"\n", "\n"+version.Version+"\n") {
		os.Stderr.WriteString("Error: unknown command \"prepare-runtime\" for \"kran internal\"\n")
		return 1
	}
	fakeEvent(sd, "prepare "+version.Version+" "+strings.Join(args, " "))
	if len(args) == 2 && args[0] == "--find" {
		state := "missing"
		if b, _ := os.ReadFile(filepath.Join(sd, "fake-images")); strings.Contains("\n"+string(b)+"\n", "\n"+args[1]+"\n") {
			state = "exists"
		}
		os.Stdout.WriteString(`{"state":"` + state + `","version":"` + args[1] + `","image":"kran-runner:` + args[1] + `"}` + "\n")
		return 0
	}
	if b, err := os.ReadFile(filepath.Join(sd, "fake-prepare-fail")); err == nil {
		os.Stdout.WriteString(`{"state":"failed","version":"` + version.Version + `","error":` + strconv.Quote(strings.TrimSpace(string(b))) + "}\n")
		os.Stderr.WriteString("kran: " + string(b))
		return 1
	}
	state := "none"
	if b, err := os.ReadFile(filepath.Join(sd, "fake-prepare-state")); err == nil {
		state = strings.TrimSpace(string(b))
	}
	os.Stdout.WriteString(`{"state":"` + state + `","version":"` + version.Version + `","image":"kran-runner:` + version.Version + `","detail":"built in 41s"}` + "\n")
	return 0
}

func fakeEvent(sd, line string) {
	os.MkdirAll(sd, 0o700)
	f, _ := os.OpenFile(filepath.Join(sd, "events.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(line + "\n")
	f.Close()
}

func fakeKran(args []string) int {
	if len(args) == 0 {
		return 2
	}
	sd := os.Getenv("KRAN_STATE_DIR")
	// A test may name versions by binary content (sha256, version per line in
	// $KRAN_STATE_DIR/fake-versions): this copy then is that version.
	if b, err := os.ReadFile(filepath.Join(sd, "fake-versions")); err == nil {
		if sum, err := fileSHA256(os.Args[0]); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if f := strings.Fields(l); len(f) == 2 && f[0] == sum {
					version.Version = f[1]
				}
			}
		}
	}
	switch args[0] {
	case "version":
		// A slow daemon (fake-daemon-pending: "<reads left> <version>")
		// answers with the old version that many more times.
		if b, err := os.ReadFile(filepath.Join(sd, "fake-daemon-pending")); err == nil {
			if f := strings.Fields(string(b)); len(f) == 2 {
				if n, _ := strconv.Atoi(f[0]); n > 0 {
					os.WriteFile(filepath.Join(sd, "fake-daemon-pending"), []byte(strconv.Itoa(n-1)+" "+f[1]+"\n"), 0o600)
				} else {
					os.WriteFile(filepath.Join(sd, "daemon-version"), []byte(f[1]+"\n"), 0o600)
					os.Remove(filepath.Join(sd, "fake-daemon-pending"))
				}
			}
		}
		os.Stdout.WriteString("kran " + version.Version + "\n")
		if b, err := os.ReadFile(filepath.Join(sd, "daemon-version")); err == nil {
			os.Stdout.WriteString("daemon: " + strings.TrimSpace(string(b)) + " (running)\n")
		} else {
			os.Stdout.WriteString("daemon: not running (start it: kran service start)\n")
		}
		return 0
	case "internal":
		if len(args) > 1 && args[1] == "prepare-runtime" {
			return fakePrepare(args[2:], sd)
		}
		return InternalMain(args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "service":
		if _, err := os.Stat(filepath.Join(sd, "no-service")); err == nil {
			os.Stderr.WriteString("kran: the service is not installed\n")
			return 1
		}
		if b, err := os.ReadFile(filepath.Join(sd, "fake-unmanaged")); err == nil && len(args) > 1 && args[1] == "restart" {
			// A daemon the machine's own launcher runs: the restart asks it
			// to stop (it is gone for a moment) and then finds no kran
			// service; the launcher starts this binary after that many
			// version reads.
			fakeEvent(sd, "service restart (unmanaged)")
			if _, err := os.Stat(filepath.Join(sd, "daemon-version")); err == nil {
				os.Remove(filepath.Join(sd, "daemon-version"))
				os.WriteFile(filepath.Join(sd, "fake-daemon-pending"), []byte(strings.TrimSpace(string(b))+" "+version.Version+"\n"), 0o600)
			}
			os.Stderr.WriteString("kran: the kran service is not installed; run `kran service install`\n")
			return 1
		}
		os.MkdirAll(sd, 0o700)
		f, _ := os.OpenFile(filepath.Join(sd, "service.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		f.WriteString(strings.Join(args[1:], " ") + "\n")
		f.Close()
		fakeEvent(sd, "service "+strings.Join(args[1:], " "))
		if len(args) > 1 && args[1] == "restart" {
			// The restarted daemon runs this binary, unless the test
			// says it stays on another version.
			dv := version.Version
			if b, err := os.ReadFile(filepath.Join(sd, "fake-daemon-stuck")); err == nil {
				dv = strings.TrimSpace(string(b))
			}
			if b, err := os.ReadFile(filepath.Join(sd, "fake-daemon-slow")); err == nil {
				// Comes up with dv only after that many reads.
				os.WriteFile(filepath.Join(sd, "fake-daemon-pending"), []byte(strings.TrimSpace(string(b))+" "+dv+"\n"), 0o600)
				return 0
			}
			os.WriteFile(filepath.Join(sd, "daemon-version"), []byte(dv+"\n"), 0o600)
		}
		return 0
	case "setup":
		fs := flag.NewFlagSet("setup", flag.ContinueOnError)
		name := fs.String("name", "", "")
		fs.Bool("yes", false, "")
		fs.Bool("quiet", false, "")
		noAgents := fs.Bool("no-agents", false, "")
		fs.Bool("no-link", false, "")
		if fs.Parse(args[1:]) != nil {
			return 2
		}
		if !*noAgents { // link must never touch the remote's coding agents
			os.Stderr.WriteString("setup without --no-agents\n")
			return 2
		}
		if *name != "" {
			c := config.Defaults()
			c.Name = *name
			if err := config.Save("", &c); err != nil {
				os.Stderr.WriteString(err.Error() + "\n")
				return 1
			}
		}
		cfg, _ := config.Load("")
		if _, _, err := config.EnsureNodeID(); err != nil {
			return 1
		}
		if _, _, err := config.EnsureKey(cfg.Name); err != nil {
			return 1
		}
		return 0
	}
	return 2
}

// testSSHD is an in-process ssh server that accepts any user whose public key
// appears as a kran forced-command entry in authFile.
type testSSHD struct {
	Addr    string
	HostPub string // path of the .pub file
	HostKey string // "type base64"
	ln      net.Listener
	wg      sync.WaitGroup
}

func newTestSSHD(t *testing.T, authFile string) *testSSHD {
	t.Helper()
	pk, sk, _ := ed25519.GenerateKey(rand.Reader)
	hsigner, _ := ssh.NewSignerFromKey(sk)
	_ = pk
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			b, err := os.ReadFile(authFile)
			if err != nil {
				return nil, err
			}
			blob := strings.Fields(string(ssh.MarshalAuthorizedKey(key)))[1]
			for _, ln := range strings.Split(string(b), "\n") {
				if al, ok := parseAuthLine(ln); ok && al.blob == blob && al.isKran() && strings.Contains(al.opts, "restrict") {
					return &ssh.Permissions{}, nil
				}
			}
			return nil, errors.New("unknown key")
		},
	}
	cfg.AddHostKey(hsigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &testSSHD{Addr: ln.Addr().String(), ln: ln}
	s.HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hsigner.PublicKey())))
	s.HostPub = filepath.Join(t.TempDir(), "host.pub")
	os.WriteFile(s.HostPub, []byte(s.HostKey+"\n"), 0o644)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer c.Close()
				conn, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				go func() {
					for ch := range chans {
						ch.Reject(ssh.Prohibited, "no")
					}
				}()
				conn.Wait()
			}()
		}
	}()
	t.Cleanup(func() { ln.Close(); s.wg.Wait() })
	return s
}

// fakeSSH implements Runner: "ssh" runs the remote command locally with a
// separate HOME and scrubbed KRAN_* env (a fresh login shell on another
// machine); other tools are scripted.
type fakeSSH struct {
	t          *testing.T
	remoteHome string
	g          string // output of ssh -G
	mu         sync.Mutex
	calls      []Cmd
	other      func(Cmd) (Output, error)
}

func (f *fakeSSH) Run(ctx context.Context, c Cmd) (Output, error) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if c.Name != "ssh" {
		if f.other != nil {
			return f.other(c)
		}
		return Output{}, &ExitError{Code: 127, Stderr: c.Name + ": not found"}
	}
	for _, a := range c.Args {
		if a == "-G" {
			return Output{Stdout: []byte(f.g)}, nil
		}
		if a == "-O" {
			return Output{}, nil
		}
	}
	remote := c.Args[len(c.Args)-1]
	if remote == "true" {
		return Output{}, nil
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", remote)
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "KRAN_") && !strings.HasPrefix(e, "HOME=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "HOME="+f.remoteHome)
	cmd.Stdin = c.Stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	o := Output{Stdout: out.Bytes(), Stderr: errb.Bytes()}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return o, &ExitError{Code: ee.ExitCode(), Stderr: errb.String()}
	}
	return o, err
}

func (f *fakeSSH) sawInstall() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.Contains(c.Args[len(c.Args)-1], `cat > "$t"`) {
			n++
		}
	}
	return n
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	os.MkdirAll(filepath.Dir(dst), 0o755)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	out.Close()
}
