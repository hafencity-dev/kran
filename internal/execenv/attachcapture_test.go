package execenv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureEngine is a permissive fake Docker engine: it answers what the
// docker CLI and Compose ask on the way to creating, attaching and
// starting a container, and records every call. No real engine is used.
type captureEngine struct {
	mu     sync.Mutex
	calls  []string
	n      int
	names  map[string]string            // id -> name
	labels map[string]map[string]string // id -> labels
	order  []string
}

var capVersioned = regexp.MustCompile(`^/v[0-9.]+(/.*)$`)

func (e *captureEngine) serve(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if m := capVersioned.FindStringSubmatch(p); m != nil {
		p = m[1]
	}
	// The body is read before any answer, as dockerd decodes it first: an
	// answer sent before the body was read made the proxy's write of the
	// rest fail (review of 1c278f1, R2-2).
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	e.mu.Lock()
	e.calls = append(e.calls, r.Method+" "+p+"?"+r.URL.RawQuery)
	e.mu.Unlock()
	w.Header().Set("Api-Version", "1.47")
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	js := func(code int, v any) { w.WriteHeader(code); json.NewEncoder(w).Encode(v) }
	switch {
	case p == "/_ping":
		w.Write([]byte("OK"))
	case p == "/version":
		js(200, map[string]string{"ApiVersion": "1.47", "MinAPIVersion": "1.24", "Version": "29.2.1", "Os": "linux", "Arch": "arm64"})
	case p == "/info":
		js(200, map[string]any{"OSType": "linux", "Architecture": "aarch64", "NCPU": 4, "MemTotal": 1 << 33})
	case p == "/containers/create":
		var body struct{ Labels map[string]string }
		json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.n++
		id := fmt.Sprintf("%064d", e.n)
		e.names[id] = r.URL.Query().Get("name")
		e.labels[id] = body.Labels
		e.order = append(e.order, id)
		e.mu.Unlock()
		js(201, map[string]any{"Id": id, "Warnings": []string{}})
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "attach":
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(500)
			return
		}
		c, buf, _ := hj.Hijack()
		buf.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		buf.Flush()
		go func() { time.Sleep(500 * time.Millisecond); c.Close() }()
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "start":
		w.WriteHeader(204)
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "wait":
		js(200, map[string]any{"StatusCode": 0})
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "logs":
		w.Header().Set("Content-Type", "application/vnd.docker.raw-stream")
		w.WriteHeader(200)
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "json":
		e.mu.Lock()
		id := parts[1]
		for i, n := range e.names {
			if n == id {
				id = i
			}
		}
		name, labels := e.names[id], e.labels[id]
		parts[1] = id
		e.mu.Unlock()
		if labels == nil {
			labels = map[string]string{}
		}
		js(200, map[string]any{"Id": parts[1], "Name": "/" + name, "Image": "sha256:" + strings.Repeat("a", 64), "Created": "2026-12-02T00:00:00Z",
			"State":           map[string]any{"Running": false, "Status": "exited", "ExitCode": 0},
			"Config":          map[string]any{"Image": "alpine:3.20", "Tty": false, "OpenStdin": false, "Labels": labels},
			"HostConfig":      map[string]any{"NetworkMode": "default", "RestartPolicy": map[string]any{"Name": "no"}},
			"NetworkSettings": map[string]any{"Networks": map[string]any{}, "Ports": map[string]any{}},
			"Mounts":          []any{}})
	case len(parts) == 2 && parts[0] == "containers" && r.Method == http.MethodDelete:
		w.WriteHeader(204)
	case p == "/containers/json":
		// Compose finds its containers by their labels.
		// Filters come as {"label":["k=v"]} or {"label":{"k=v":true}}.
		var raw map[string]json.RawMessage
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &raw)
		f := map[string][]string{}
		for k, v := range raw {
			var list []string
			if json.Unmarshal(v, &list) != nil {
				var set map[string]bool
				json.Unmarshal(v, &set)
				for x := range set {
					list = append(list, x)
				}
			}
			f[k] = list
		}
		var out []any
		e.mu.Lock()
		for _, id := range e.order {
			ok := true
			for _, l := range f["label"] {
				k, v, eq := strings.Cut(l, "=")
				got, has := e.labels[id][k]
				ok = ok && has && (!eq || got == v)
			}
			if ok {
				out = append(out, map[string]any{"Id": id, "Names": []string{"/" + e.names[id]}, "Labels": e.labels[id], "State": "created", "Image": "alpine:3.20"})
			}
		}
		e.mu.Unlock()
		if out == nil {
			out = []any{}
		}
		js(200, out)
	case len(parts) >= 2 && parts[0] == "images" && parts[len(parts)-1] == "json":
		js(200, map[string]any{"Id": "sha256:" + strings.Repeat("a", 64), "RepoTags": []string{"alpine:3.20"}, "Config": map[string]any{}, "Os": "linux", "Architecture": "arm64"})
	case p == "/images/json":
		js(200, []any{})
	case p == "/networks" || p == "/networks/json":
		js(200, []any{})
	case p == "/networks/create":
		js(201, map[string]string{"Id": strings.Repeat("b", 64)})
	case len(parts) == 2 && parts[0] == "networks":
		js(404, map[string]string{"message": "network " + parts[1] + " not found"})
	case len(parts) == 3 && parts[0] == "networks" && parts[2] == "connect":
		w.WriteHeader(200)
	case p == "/volumes":
		js(200, map[string]any{"Volumes": []any{}})
	case p == "/events":
		// Every container made so far started and died: a foreground
		// `compose up` waits for that before it ends.
		w.WriteHeader(200)
		enc := json.NewEncoder(w)
		e.mu.Lock()
		now := time.Now()
		for _, id := range e.order {
			attrs := map[string]string{"name": e.names[id]}
			for k, v := range e.labels[id] {
				attrs[k] = v
			}
			for _, act := range []string{"start", "die"} {
				enc.Encode(map[string]any{"Type": "container", "Action": act, "status": act, "id": id, "from": "alpine:3.20",
					"Actor": map[string]any{"ID": id, "Attributes": attrs}, "time": now.Unix(), "timeNano": now.UnixNano()})
			}
		}
		e.mu.Unlock()
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	default:
		js(200, map[string]any{})
	}
}

// The real docker CLI and Compose, through kran's proxy, against a fake
// engine: what each shape asks is recorded, and the attach record says
// which shapes are the job's foreground work. A CLI or Compose that moves
// its attach shows here (review of 15dcf46 F-1).
func TestTheRealCLIsAttachesAreWhatMarksForeground(t *testing.T) {
	cli, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("no docker CLI")
	}
	dir := t.TempDir()
	eng := &captureEngine{names: map[string]string{}, labels: map[string]map[string]string{}}
	engSock := filepath.Join(dir, "engine.sock")
	eln, err := net.Listen("unix", engSock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(eng.serve), ErrorLog: log.New(testLogWriter{t}, "fake engine: ", 0)}
	go srv.Serve(eln)
	defer srv.Close()
	sock := filepath.Join(dir, "proxy.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	rec := &attachRecord{path: filepath.Join(dir, "attached")}
	go serveDockerProxyRec(ln, engSock, nil, 0, "j-cap", "", "", rec)
	os.MkdirAll(filepath.Join(dir, "config"), 0o700)
	os.WriteFile(filepath.Join(dir, "compose.yml"), []byte("services:\n  web:\n    image: alpine:3.20\n    command: [\"true\"]\n"), 0o600)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command(cli, args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "DOCKER_HOST=unix://" + sock, "DOCKER_CONFIG=" + filepath.Join(dir, "config"), "DOCKER_CLI_HINTS=false", "COMPOSE_PROJECT_NAME=cap"}
		out, err := cmd.CombinedOutput()
		return fmt.Sprintf("%v %s", err, strings.TrimSpace(string(out)))
	}
	compose := run("compose", "version") != "" && !strings.Contains(run("compose", "version"), "is not a docker command")
	type shape struct {
		name       string
		args       [][]string
		foreground bool
		compose    bool
	}
	shapes := []shape{
		{"docker run", [][]string{{"run", "--name", "s-run", "alpine:3.20", "true"}}, true, false},
		{"docker create + start", [][]string{{"create", "--name", "s-cs", "alpine:3.20", "true"}, {"start", "s-cs"}}, false, false},
		{"docker create + start -a", [][]string{{"create", "--name", "s-csa", "alpine:3.20", "true"}, {"start", "-a", "s-csa"}}, true, false},
		{"docker run -d + logs -f", [][]string{{"run", "-d", "--name", "s-logs", "alpine:3.20", "true"}, {"logs", "-f", "s-logs"}}, false, false},
		{"compose up -d", [][]string{{"compose", "-p", "cupd", "up", "-d"}}, false, true},
		{"compose up", [][]string{{"compose", "-p", "cup", "up"}}, true, true},
		{"compose run", [][]string{{"compose", "-p", "crun", "run", "--rm", "web"}}, true, true},
	}
	for _, s := range shapes {
		if s.compose && !compose {
			t.Logf("%s: no compose plugin, not captured", s.name)
			continue
		}
		before := len(eng.snapshot())
		var outs []string
		for _, a := range s.args {
			outs = append(outs, run(a...))
		}
		calls := eng.snapshot()[before:]
		var created []string
		for _, c := range calls {
			if strings.HasPrefix(c, "POST /containers/create") || strings.Contains(c, "/attach?") || strings.Contains(c, "/start?") || strings.Contains(c, "/logs?") {
				created = append(created, c)
			}
		}
		b, _ := os.ReadFile(rec.path)
		a := parseAttaches(b)
		fg := false
		eng.mu.Lock()
		for id, name := range eng.names {
			made := false
			for _, c := range calls {
				made = made || strings.HasPrefix(c, "POST /containers/create?name="+name+"&") || c == "POST /containers/create?name="+name
			}
			if made && a.attached(id, name) {
				fg = true
			}
		}
		eng.mu.Unlock()
		t.Logf("%s: calls %v; foreground %v; cli: %q", s.name, created, fg, outs)
		if fg != s.foreground {
			t.Errorf("%s: foreground %v, want %v (calls %v, cli %q)", s.name, fg, s.foreground, created, outs)
		}
	}
}

func (e *captureEngine) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

var _ = bufio.NewReader

type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}
