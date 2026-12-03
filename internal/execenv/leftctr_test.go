package execenv

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// leftEngine is a fake Docker engine holding containers jobs created: it
// answers the list, inspect, stats, stop and delete, records every request,
// and fails the test on any other.
type leftEngine struct {
	t     *testing.T
	mu    sync.Mutex
	calls []string
	ctrs  map[string]*fakeCtr // by ID
	// refuse: stop answers 500 with this for these IDs and the container
	// stays running (the AppArmor shape of 2026-12-02).
	refuse map[string]string
	// slow: inspect answers 500 for these IDs (an engine under load).
	slow map[string]bool
	// events: what GET /events streams before it ends.
	events []dockerEvent
	// ring: the engine's event buffer; when set, a stream replays from it
	// as Docker 29.2.1 does (loadBufferedEvents: the newest run of events
	// not older than since, stopping at the first older one) and then
	// streams live. hold: a stream stays open after its events until the
	// request ends.
	ring []dockerEvent
	live []dockerEvent
	hold bool
	// gate: an inspect of these IDs waits until the channel is closed
	// (an engine under load); arrived is told each such inspect's ID.
	gate    map[string]chan struct{}
	arrived chan string
	// fails: an inspect of these IDs answers 500 this many times.
	fails map[string]int
	// stops: every stop asked, "<id>?<query>".
	stops []string
	// archive: a file in a container the archive API serves, by id then
	// path; attaches: every attach asked, "<ref>?<query>".
	archive  map[string]map[string]string
	attaches []string
	// creates: every create body the engine got, as it got it; created is
	// told each new container's name (non-blocking).
	creates []string
	created chan string
}

type fakeCtr struct {
	id, name      string
	labels        map[string]string
	created       time.Time
	started       time.Time
	running       bool
	restart       string
	netMode       string
	networks      []string
	volumes       []string
	execs         []string
	pid           int
	held          int64
	statsRefusals int
	health        []string // Config.Healthcheck.Test
	shell         []string // Config.Shell
}

func newLeftEngine(t *testing.T) (*leftEngine, *dockerAPI) {
	t.Helper()
	e := &leftEngine{t: t, ctrs: map[string]*fakeCtr{}, refuse: map[string]string{}}
	dir, err := os.MkdirTemp("", "kl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(e.serve)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return e, newDockerAPI(sock)
}

func (e *leftEngine) add(c *fakeCtr) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if c.labels == nil {
		c.labels = map[string]string{}
	}
	e.ctrs[c.id] = c
}

func (e *leftEngine) seen() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *leftEngine) has(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ctrs[id] != nil
}

func (e *leftEngine) serve(w http.ResponseWriter, r *http.Request) {
	if m := regexp.MustCompile(`^/v[0-9.]+(/.*)$`).FindStringSubmatch(r.URL.Path); m != nil {
		r.URL.Path = m[1] // the engine's versioned API is the same API
	}
	if r.Method == http.MethodGet && r.URL.Path == "/events" {
		e.serveEvents(w, r)
		return
	}
	if parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/"); r.Method == http.MethodGet && len(parts) == 3 && parts[0] == "containers" && parts[2] == "json" {
		e.mu.Lock()
		g, arrived := e.gate[parts[1]], e.arrived
		e.mu.Unlock()
		if g != nil {
			if arrived != nil {
				arrived <- parts[1]
			}
			<-g
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, r.Method+" "+r.URL.Path)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"message": msg})
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/containers/json":
		var f map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		var out []map[string]any
		for _, c := range e.ctrs {
			ok := true
			for _, l := range f["label"] {
				k, v, eq := strings.Cut(l, "=")
				got, has := c.labels[k]
				if !has || eq && got != v {
					ok = false
				}
			}
			if ok {
				nets := map[string]any{}
				for _, n := range c.networks {
					nets[n] = map[string]string{}
				}
				var mounts []map[string]string
				for _, v := range c.volumes {
					mounts = append(mounts, map[string]string{"Type": "volume", "Name": v})
				}
				out = append(out, map[string]any{"Id": c.id, "Names": []string{"/" + c.name}, "Labels": c.labels, "State": state(c),
					"HostConfig": map[string]string{"NetworkMode": c.netMode}, "NetworkSettings": map[string]any{"Networks": nets}, "Mounts": mounts})
			}
		}
		json.NewEncoder(w).Encode(out)
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodGet && parts[2] == "json":
		c := e.ctrs[parts[1]]
		if c == nil {
			fail(404, "No such container: "+parts[1])
			return
		}
		if e.slow[c.id] {
			fail(500, "context deadline exceeded")
			return
		}
		if e.fails[c.id] > 0 {
			e.fails[c.id]--
			fail(500, "context deadline exceeded")
			return
		}
		nets := map[string]any{}
		for _, n := range c.networks {
			nets[n] = map[string]string{"NetworkID": "net-" + n}
		}
		var mounts []map[string]string
		for _, v := range c.volumes {
			mounts = append(mounts, map[string]string{"Type": "volume", "Name": v})
		}
		started := c.started
		if started.IsZero() {
			started = time.Time{}
		}
		json.NewEncoder(w).Encode(map[string]any{
			"Id": c.id, "Name": "/" + c.name, "Created": c.created,
			// Secrets a container may carry: kran never reads or repeats them.
			"Config": map[string]any{"Labels": c.labels, "Env": []string{"PGPASSWORD=SECRET-VALUE"}, "Cmd": []string{"postgres", "--secret=SECRET-CMD"},
				"Healthcheck": map[string]any{"Test": c.health}, "Shell": c.shell},
			"State":           map[string]any{"Status": state(c), "Running": c.running, "Pid": c.pid, "StartedAt": started},
			"HostConfig":      map[string]any{"RestartPolicy": map[string]string{"Name": c.restart}, "NetworkMode": c.netMode},
			"NetworkSettings": map[string]any{"Networks": nets},
			"Mounts":          mounts,
			"ExecIDs":         c.execs,
		})
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodGet && parts[2] == "stats":
		c := e.ctrs[parts[1]]
		if c == nil || !c.running {
			fail(409, "not running")
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"memory_stats": map[string]any{"usage": c.held + 100<<20,
			"stats": map[string]int64{"active_file": 60 << 20, "inactive_file": 40 << 20}}})
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodPost && parts[2] == "stop":
		c := e.ctrs[parts[1]]
		if c == nil {
			fail(404, "No such container")
			return
		}
		e.stops = append(e.stops, c.id+"?"+r.URL.RawQuery)
		if msg, ok := e.refuse[c.id]; ok {
			fail(500, msg)
			return
		}
		c.running = false
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 2 && parts[0] == "containers" && r.Method == http.MethodDelete:
		c := e.ctrs[parts[1]]
		if c == nil {
			fail(404, "No such container")
			return
		}
		if c.running {
			fail(409, "cannot remove a running container")
			return
		}
		if r.URL.Query().Get("v") == "1" || r.URL.Query().Get("v") == "true" {
			e.t.Errorf("a container was removed with its volumes: %s", r.URL.RequestURI())
		}
		delete(e.ctrs, c.id)
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodGet && parts[2] == "archive":
		content, ok := e.archive[parts[1]][r.URL.Query().Get("path")]
		if !ok {
			fail(404, "Could not find the file in container "+parts[1])
			return
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		tw.WriteHeader(&tar.Header{Name: path.Base(r.URL.Query().Get("path")), Mode: 0o600, Size: int64(len(content)), Typeflag: tar.TypeReg})
		tw.Write([]byte(content))
		tw.Close()
		w.Header().Set("Content-Type", "application/x-tar")
		w.Write(buf.Bytes())
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodPost && parts[2] == "attach":
		e.attaches = append(e.attaches, parts[1]+"?"+r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
	case len(parts) == 3 && parts[0] == "containers" && r.Method == http.MethodGet && parts[2] == "logs":
		w.WriteHeader(http.StatusOK)
	case r.Method == http.MethodPost && r.URL.Path == "/containers/create":
		b, _ := io.ReadAll(r.Body)
		e.creates = append(e.creates, string(b))
		var body struct{ Labels map[string]string }
		json.Unmarshal(b, &body)
		id := fmt.Sprintf("created%09d", len(e.creates))
		e.ctrs[id] = &fakeCtr{id: id, name: r.URL.Query().Get("name"), labels: body.Labels, running: true}
		if e.ctrs[id].labels == nil {
			e.ctrs[id].labels = map[string]string{}
		}
		if e.created != nil {
			select {
			case e.created <- e.ctrs[id].name:
			default:
			}
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	default:
		e.t.Errorf("unexpected engine request %s %s", r.Method, r.URL.RequestURI())
		http.NotFound(w, r)
	}
}

func state(c *fakeCtr) string {
	if c.running {
		return "running"
	}
	return "exited"
}

// leftEnv is a manager with the fake engine and a clock the test sets.
type leftEnv struct {
	m     *manager
	eng   *leftEngine
	clock time.Time
}

func newLeftEnv(t *testing.T) *leftEnv {
	t.Helper()
	te := newTestEnv(t)
	eng, api := newLeftEngine(t)
	e := &leftEnv{m: te.m, eng: eng, clock: time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC)}
	e.m.now = func() time.Time { return e.clock }
	e.m.rtMu.Lock()
	e.m.dk = &dockerEnv{api: api, sock: api.sock}
	e.m.rtMu.Unlock()
	e.listening()
	return e
}

// listening puts the node where it has followed the engine's events
// without a break (leftheard.go), as every case but the gap tests assumes.
func (e *leftEnv) listening() {
	e.m.lc.mu.Lock()
	defer e.m.lc.mu.Unlock()
	e.m.lc.touchLoaded = true
	if e.m.lc.touched == nil {
		e.m.lc.touched = map[string]time.Time{}
	}
	e.m.lc.listening, e.m.lc.deafFrom, e.m.lc.gaps = true, time.Time{}, nil
}

// ended makes job id one of this node's that ended at end.
func (e *leftEnv) ended(t *testing.T, id string, end time.Time) {
	t.Helper()
	dir := e.m.l.job(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{fileSpec, fileStatus} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(dir, fileStatus), end, end); err != nil {
		t.Fatal(err)
	}
}

// running makes job id one of this node's whose supervisor still runs (it
// holds the job's lock until the test ends).
func (e *leftEnv) running(t *testing.T, id string) {
	t.Helper()
	dir := e.m.l.job(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, fileSpec), []byte("{}"), 0o600)
	f, err := os.OpenFile(filepath.Join(dir, fileLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Flock(int(f.Fd()), unix.LOCK_UN); f.Close() })
}

const day = 24 * time.Hour

// The node names a container a job created a day after its creator ended,
// with what it holds and whether it is kept on purpose (SPEC §6.8,
// "containers jobs leave behind"); never one whose creator runs or ended
// less than a day ago, never kran's own; names and sizes only.
func TestLeftContainersAreNamedADayAfterTheirCreatorEnded(t *testing.T) {
	e := newLeftEnv(t)
	now := e.clock
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	e.ended(t, "j-net", now.Add(-4*day-7*time.Hour))
	e.ended(t, "j-pg", now.Add(-2*day))
	e.ended(t, "j-keep", now.Add(-3*day))
	e.ended(t, "j-fresh", now.Add(-2*time.Hour))
	e.running(t, "j-live")
	e.eng.add(&fakeCtr{id: "aaaaaaaaaaaaaaaa", name: "ooha-gate-run-build-net", labels: by("j-net"), running: true, held: 12 << 20, created: now.Add(-5 * day), started: now.Add(-5 * day)})
	e.eng.add(&fakeCtr{id: "bbbbbbbbbbbbbbbb", name: "testpg-dev", labels: by("j-pg"), running: true, restart: "unless-stopped", held: 300 << 20, created: now.Add(-3 * day), started: now.Add(-3 * day)})
	e.eng.add(&fakeCtr{id: "cccccccccccccccc", name: "shared-db", labels: map[string]string{createdByLabel: "j-keep", proto.KeepLabel: "the dev db of the e2e lane"}, created: now.Add(-4 * day)})
	e.eng.add(&fakeCtr{id: "dddddddddddddddd", name: "fresh", labels: by("j-fresh"), running: true, created: now.Add(-3 * time.Hour)})
	e.eng.add(&fakeCtr{id: "eeeeeeeeeeeeeeee", name: "live", labels: by("j-live"), running: true, created: now.Add(-3 * day)})
	e.eng.add(&fakeCtr{id: "ffffffffffffffff", name: "loving_mcclintock", labels: by("0hxy7bbxe0"), running: true, created: now.Add(-3*day - 17*time.Hour)})
	e.eng.add(&fakeCtr{id: "gggggggggggggggg", name: "kran-job-x", labels: map[string]string{createdByLabel: "j-net", "kran.ns": "kran-test"}, running: true, created: now.Add(-5 * day)})

	e.m.readLeftContainers(context.Background())
	got := e.m.leftStatus()
	want := []proto.LeftContainer{
		{Name: "ooha-gate-run-build-net", ID: "aaaaaaaaaaaa", CreatedBy: "j-net", EndedS: int64((4*day + 7*time.Hour) / time.Second), State: "running", Held: 12 << 20},
		{Name: "loving_mcclintock", ID: "ffffffffffff", CreatedBy: "0hxy7bbxe0", EndedS: int64((3*day + 17*time.Hour) / time.Second), EndedBound: true, State: "running"},
		{Name: "shared-db", ID: "cccccccccccc", CreatedBy: "j-keep", EndedS: int64(3 * day / time.Second), State: "exited", Kept: "kran.keep=the dev db of the e2e lane"},
		{Name: "testpg-dev", ID: "bbbbbbbbbbbb", CreatedBy: "j-pg", EndedS: int64(2 * day / time.Second), State: "running", Held: 300 << 20, Kept: "restart policy unless-stopped"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "SECRET") {
		t.Fatalf("the node's status carries a container's environment or command: %s", b)
	}
	// The runtime's status carries the list.
	e.m.rtMu.Lock()
	e.m.runtimes = []proto.Runtime{{Kind: proto.RuntimeContainer, Available: true}}
	e.m.rtMu.Unlock()
	for _, rt := range e.m.Runtimes(context.Background()) {
		if rt.Kind == proto.RuntimeContainer && len(rt.LeftContainers) != len(want) {
			t.Fatalf("runtime status: %+v", rt.LeftContainers)
		}
	}
	// Read again only after leftReadEvery.
	n := len(e.eng.seen())
	e.clock = e.clock.Add(time.Minute)
	e.m.readLeftContainers(context.Background())
	if len(e.eng.seen()) != n {
		t.Fatalf("read again within %s", leftReadEvery)
	}
	for _, c := range e.eng.seen() {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("reading them changed something: %s", c)
		}
	}
}

func TestTheKeepRule(t *testing.T) {
	for _, c := range []struct {
		policy string
		labels map[string]string
		want   string
	}{
		{"unless-stopped", nil, "restart policy unless-stopped"},
		{"always", nil, "restart policy always"},
		{"on-failure", nil, "restart policy on-failure"},
		{"no", nil, ""},
		{"", nil, ""},
		{"no", map[string]string{proto.KeepLabel: "shared"}, "kran.keep=shared"},
		{"no", map[string]string{proto.KeepLabel: " "}, ""},
		{"always", map[string]string{proto.KeepLabel: "x"}, "kran.keep=x"},
	} {
		if got := proto.KeptOnPurpose(c.policy, c.labels); got != c.want {
			t.Errorf("%q %v: %q, want %q", c.policy, c.labels, got, c.want)
		}
	}
}

// serveEvents is GET /events: with a ring, Docker's replay from since and
// then the live events; without, the events as they are.
func (e *leftEngine) serveEvents(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.calls = append(e.calls, r.Method+" "+r.URL.Path)
	q := r.URL.Query()
	var out []dockerEvent
	if e.ring != nil {
		since := eventNano(e.t, q.Get("since"))
		var replay []dockerEvent
		for i := len(e.ring) - 1; i >= 0; i-- {
			if e.ring[i].TimeNano < since {
				break
			}
			replay = append([]dockerEvent{e.ring[i]}, replay...)
		}
		out = append(replay, e.live...)
	} else {
		out = append(out, e.events...)
	}
	hold := e.hold
	e.mu.Unlock()
	for _, ev := range out {
		json.NewEncoder(w).Encode(ev)
	}
	w.(http.Flusher).Flush()
	if hold {
		<-r.Context().Done()
	}
}

// eventNano reads the engine's "seconds.nanoseconds".
func eventNano(t *testing.T, v string) int64 {
	sec, ns, _ := strings.Cut(v, ".")
	a, err := strconv.ParseInt(sec, 10, 64)
	if err != nil {
		t.Errorf("since/until %q", v)
	}
	b, _ := strconv.ParseInt(ns, 10, 64)
	return a*1e9 + b
}
