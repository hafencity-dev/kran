package execenv

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// helperDockerRun is a foreground `docker run` as the engine sees it: a
// create, then an attach stream to the container, through DOCKER_HOST;
// then it waits (the CLI waits for its container) until it is killed.
func helperDockerRun(args []string) int {
	sock, ok := strings.CutPrefix(os.Getenv("DOCKER_HOST"), "unix://")
	if !ok {
		fmt.Fprintln(os.Stderr, "no unix DOCKER_HOST:", os.Getenv("DOCKER_HOST"))
		return 3
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	body := `{"Image":"alpine:3.20","AttachStdout":true,"AttachStderr":true}`
	fmt.Fprintf(c, "POST /containers/create?name=%s HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", args[0], len(body), body)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil || resp.StatusCode != http.StatusCreated {
		fmt.Fprintln(os.Stderr, "create:", err, resp)
		return 5
	}
	var made struct{ Id string }
	json.NewDecoder(resp.Body).Decode(&made)
	c.Close()
	a, err := net.Dial("unix", sock)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 6
	}
	fmt.Fprintf(a, "POST /containers/%s/attach?stream=1&stdout=1&stderr=1 HTTP/1.1\r\nHost: docker\r\nContent-Length: 0\r\n\r\n", made.Id)
	if resp, err := http.ReadResponse(bufio.NewReader(a), nil); err != nil || resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "attach:", err, resp)
		return 7
	}
	fmt.Println("created and attached")
	time.Sleep(time.Hour)
	return 0
}

// A native job gets its own socket when kran knows a local engine, and not
// when it names an engine of its own, asks for none, or there is none.
func TestANativeJobGetsItsOwnDockerSocketUnlessItNamesOne(t *testing.T) {
	e := newLeftEnv(t)
	dir := t.TempDir()
	req := func(env map[string]string) *StartRequest {
		return &StartRequest{Spec: proto.JobSpec{ID: "j1", Env: env}}
	}
	nd := e.m.nativeDockerFor(req(nil), []string{"PATH=/bin"}, dir)
	dk, _ := e.m.docker()
	if nd == nil || nd.Listen != filepath.Join(dir, "docker.sock") || nd.Upstream != dk.sock || nd.HostSocket == "" {
		t.Fatalf("clean env: %+v", nd)
	}
	for name, c := range map[string]struct {
		env  map[string]string
		vars []string
	}{
		"DOCKER_HOST":       {nil, []string{"DOCKER_HOST=unix:///run/user/1000/docker.sock"}},
		"DOCKER_CONTEXT":    {nil, []string{"DOCKER_CONTEXT=rootless"}},
		"KRAN_DOCKER_PROXY": {map[string]string{"KRAN_DOCKER_PROXY": "off"}, nil},
	} {
		if nd := e.m.nativeDockerFor(req(c.env), c.vars, dir); nd != nil {
			t.Errorf("%s: %+v, want none", name, nd)
		}
	}
	e.m.rtMu.Lock()
	e.m.dk = nil
	e.m.rtMu.Unlock()
	if nd := e.m.nativeDockerFor(req(nil), nil, dir); nd != nil {
		t.Errorf("no engine: %+v", nd)
	}
}

// The job's environment points docker at its socket, with no context, and
// testcontainers' reaper at the engine's own socket unless the job set one.
func TestANativeJobsEnvironmentPointsAtItsSocket(t *testing.T) {
	nd := &nativeDocker{Listen: "/s/jobs/j1/docker.sock", Upstream: "/var/run/docker.sock", HostSocket: "/var/run/docker.sock"}
	got := strings.Join(nativeDockerEnv([]string{"A=1", "DOCKER_CONTEXT=x", "DOCKER_HOST=unix:///old"}, nd), " ")
	if got != "A=1 DOCKER_HOST=unix:///s/jobs/j1/docker.sock TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock" {
		t.Fatalf("env %q", got)
	}
	got = strings.Join(nativeDockerEnv([]string{"TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/mine"}, nd), " ")
	if got != "TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/mine DOCKER_HOST=unix:///s/jobs/j1/docker.sock" {
		t.Fatalf("env %q", got)
	}
}

// proxyCreate posts a create through the socket and returns the status.
func proxyCreate(t *testing.T, sock, body string) int {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "POST /containers/create HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// A native job's socket labels what the job creates, records its attaches
// in the job's record, and never refuses: a create kran cannot read (here
// two Labels, which the container path refuses) or one binding the
// container path's tmpfs goes on unchanged.
func TestANativeJobsSocketLabelsRecordsAndNeverRefuses(t *testing.T) {
	eng, api := newLeftEngine(t)
	sock := filepath.Join(t.TempDir(), "docker.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var mu sync.Mutex
	var unmarked []error
	noted := make(chan struct{}, 4)
	rec := &attachRecord{path: filepath.Join(t.TempDir(), attachFile), onNote: func() { noted <- struct{}{} }}
	go serveDockerProxyNative(ln, api.sock, "j-native", rec, func(err error) { mu.Lock(); unmarked = append(unmarked, err); mu.Unlock() })
	if c := proxyCreate(t, sock, `{"Image":"x","AttachStdout":true,"AttachStderr":true}`); c != http.StatusCreated {
		t.Fatalf("foreground create: %d", c)
	}
	odd := `{"Image":"x","Labels":{"a":"1"},"labels":{"b":"2"}}`
	tmpfs := `{"Image":"x","HostConfig":{"Binds":["/kran/tmp/x:/x"]}}`
	for _, b := range []string{odd, tmpfs} {
		if c := proxyCreate(t, sock, b); c != http.StatusCreated {
			t.Fatalf("create %s: %d, want it passed on", b, c)
		}
	}
	eng.mu.Lock()
	creates := append([]string(nil), eng.creates...)
	eng.mu.Unlock()
	var first struct{ Labels map[string]string }
	json.Unmarshal([]byte(creates[0]), &first)
	if first.Labels[createdByLabel] != "j-native" || first.Labels[foregroundLabel] != "" {
		t.Fatalf("the create reached the engine as %s", creates[0])
	}
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "POST /containers/created000000001/attach?stream=1&stdout=1 HTTP/1.1\r\nHost: docker\r\nContent-Length: 0\r\n\r\n")
	if resp, err := http.ReadResponse(bufio.NewReader(c), nil); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("attach: %v %v", err, resp)
	}
	c.Close()
	for i := 0; i < 2; i++ {
		select {
		case <-noted:
		case <-time.After(10 * time.Second):
			t.Fatal("the attach was not recorded")
		}
	}
	if b, _ := os.ReadFile(rec.path); !parseAttaches(b).attached("created000000001", "") {
		t.Fatalf("record %q", b)
	}
	if creates[1] != odd || creates[2] != tmpfs {
		t.Fatalf("passed on as %q and %q", creates[1], creates[2])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(unmarked) != 2 {
		t.Fatalf("unmarked told %d times", len(unmarked))
	}
}

// A socket that cannot be served leaves the job as it was, with one line.
func TestANativeJobRunsAsBeforeWhenItsSocketCannotBeServed(t *testing.T) {
	s := &supervisor{spec: superSpec{JobID: "j1", Env: []string{"A=1"},
		NativeDocker: &nativeDocker{Listen: filepath.Join(t.TempDir(), "no", "such", "dir", "docker.sock"), Upstream: "/var/run/docker.sock"}},
		logf: t.Logf}
	note := s.startNativeDocker()
	if s.nativeLn != nil || strings.Join(s.spec.Env, " ") != "A=1" ||
		!strings.HasPrefix(note, "kran: the job's own Docker socket could not be served (") || !strings.HasSuffix(note, "do not end with the job\n") {
		t.Fatalf("ln %v env %v note %q", s.nativeLn, s.spec.Env, note)
	}
}

// A native job's end stops its foreground containers through the engine,
// as a container job's does.
func TestANativeJobsEndStopsItsForegroundContainers(t *testing.T) {
	eng, api := jobEndCase(t)
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "docker.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dir := filepath.Join(t.TempDir(), "j-end") // named by the job, as jobs/<id> is
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, attachFile), []byte(fgAttaches), 0o600)
	s := &supervisor{dir: dir, spec: superSpec{JobID: "j-end", KillGrace: time.Second, NativeDocker: &nativeDocker{Upstream: api.sock}}, logf: t.Logf, nativeLn: ln}
	s.endJobContainers()
	if eng.ctrs["fg00000000000001"].running || !eng.ctrs["det0000000000001"].running {
		t.Fatalf("fg running %v, detached running %v", eng.ctrs["fg00000000000001"].running, eng.ctrs["det0000000000001"].running)
	}
}

// End to end: a native job whose foreground `docker run` (a create, an
// attach, then a wait) goes through its own socket is cancelled; its
// container is stopped at the job's end, labelled with the job, and the
// job's record holds the attach.
func TestANativeJobsForegroundContainerEndsWithIt(t *testing.T) {
	e := newLeftEnv(t)
	te := &testEnv{t: t, m: e.m}
	created := make(chan string, 1)
	e.eng.mu.Lock()
	e.eng.created = created
	e.eng.mu.Unlock()
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh(testBinary(t)+" helper dockerrun probe-fg"))
	ended := make(chan proto.Exit, 1)
	go func() { x, _ := p.Wait(context.Background()); ended <- x }()
	select {
	case <-created:
	case x := <-ended:
		out, errOut := output(t, p)
		t.Fatalf("the job ended before its create reached the engine: %+v\n%s\n%s", x, out, errOut)
	}
	p.Signal("TERM")
	exit := <-ended
	e.eng.mu.Lock()
	defer e.eng.mu.Unlock()
	var c *fakeCtr
	for _, x := range e.eng.ctrs {
		if x.name == "probe-fg" {
			c = x
		}
	}
	rec, _ := os.ReadFile(filepath.Join(e.m.l.job(p.JobID()), attachFile))
	if c == nil || c.labels[createdByLabel] != p.JobID() || c.running || !parseAttaches(rec).attached(c.id, c.name) {
		t.Fatalf("exit %+v; container %+v; record %q", exit, c, rec)
	}
}

// End to end: where the job's socket cannot be served, the job runs as
// before (docker would reach the engine directly) and its stderr says so on
// one line.
func TestANativeJobSaysSoWhenItsSocketCannotBeServed(t *testing.T) {
	e := newLeftEnv(t)
	e.m.tun.nativeSockDir = filepath.Join(t.TempDir(), "no", "such", "dir")
	te := &testEnv{t: t, m: e.m}
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh(`echo "host=${DOCKER_HOST:-none}"`))
	exit := waitExit(t, p, 30*time.Second)
	out, errOut := output(t, p)
	if exit.Code != 0 || out != "host=none\n" ||
		!strings.HasPrefix(errOut, "kran: the job's own Docker socket could not be served (") || !strings.Contains(errOut, "do not end with the job\n") {
		t.Fatalf("exit %+v out %q err %q", exit, out, errOut)
	}
}
