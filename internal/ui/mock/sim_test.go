package mock

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

type clock struct{ t time.Time }

// lockedClock is a clock another goroutine may move (the HTTP handler
// reads it while the test steps the simulation).
type lockedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *lockedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *lockedClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *clock) now() time.Time { return c.t }

func TestSimInvariants(t *testing.T) {
	c := &clock{time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)}
	s := New(Options{Seed: 9, Now: c.now})
	for i := 0; i < 1200; i++ { // ten simulated minutes
		c.t = c.t.Add(500 * time.Millisecond)
		s.Step()
	}
	st := s.State()
	queued := map[string]bool{}
	for _, j := range st.Jobs {
		if j.State == proto.JobQueued {
			queued[j.Spec.ID] = true
			if !strings.HasPrefix(j.Reason, "waiting") {
				t.Errorf("queued job %s has reason %q", j.Spec.ID, j.Reason)
			}
		}
		if j.State == proto.JobRunning && j.Node == "" {
			t.Errorf("running job %s has no node", j.Spec.ID)
		}
	}
	if len(st.Queue) != len(queued) {
		t.Errorf("queue has %d ids, %d jobs are queued", len(st.Queue), len(queued))
	}
	for _, id := range st.Queue {
		if !queued[id] {
			t.Errorf("queue lists %s which is not queued", id)
		}
	}
	for _, n := range st.Nodes {
		if n.Allocated.CPUs > n.Capacity.CPUs*1.25+16 {
			t.Errorf("%s: %.1f cores allocated of %.0f", n.Info.Name, n.Allocated.CPUs, n.Capacity.CPUs)
		}
		if n.Allocated.Mem > n.Capacity.Mem {
			t.Errorf("%s: memory overcommitted", n.Info.Name)
		}
	}
	if st.Stats.JobsToday == 0 {
		t.Error("no jobs finished")
	}
}

func TestEventsStreamStartsWithState(t *testing.T) {
	s := New(Options{Seed: 1})
	srv := httptest.NewServer(s.Handler(""))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev proto.Event
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type != proto.EventState {
			t.Fatalf("first event %q, want state", ev.Type)
		}
		return
	}
	t.Fatal("no event")
}

func TestTokenRequired(t *testing.T) {
	s := New(Options{Seed: 1})
	h := s.Handler("sekrit")
	job := s.State().Jobs[0].Spec.ID
	cases := []struct {
		method, path, header string
		code                 int
	}{
		{"GET", "/api/v1/state", "", 401},
		{"GET", "/api/v1/state?token=sekrit", "", 200},
		{"GET", "/api/v1/state", "sekrit", 200},
		{"POST", "/api/v1/jobs/" + job + "/cancel?token=sekrit", "", 401}, // mutations need the header
		{"POST", "/api/v1/nodes/devmac/drain", "wrong", 401},
		{"POST", "/api/v1/nodes/devmac/drain", "sekrit", 204},
		{"POST", "/api/v1/nodes/devmac/drain", "sekrit", 409},
		{"POST", "/api/v1/nodes/nope/resume", "sekrit", 404},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		if c.header != "" {
			req.Header.Set("X-Kran-Token", c.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s %s (%q): %d, want %d: %s", c.method, c.path, c.header, rec.Code, c.code, rec.Body)
		}
	}
}

// The mock reports room the way a daemon does: per runtime for a node
// whose container runtime has memory of its own (with a reading taken
// inside it), one figure for every other node.
func TestSimReportsRoomPerRuntime(t *testing.T) {
	c := &clock{time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Seed: 5, Now: c.now})
	for i := 0; i < 120; i++ {
		c.t = c.t.Add(500 * time.Millisecond)
		s.Step()
	}
	own := 0
	for _, n := range s.State().Nodes {
		var ctr *proto.Runtime
		for i := range n.Info.Runtimes {
			if n.Info.Runtimes[i].Kind == proto.RuntimeContainer {
				ctr = &n.Info.Runtimes[i]
			}
		}
		by, ok := n.FreeByRuntime[proto.RuntimeContainer]
		if ctr == nil || !ctr.OwnMemory(n.Info) {
			if len(n.FreeByRuntime) != 0 {
				t.Errorf("%s: room per runtime for a runtime that shares the host: %v", n.Info.Name, n.FreeByRuntime)
			}
			continue
		}
		if n.Status == proto.NodeOffline {
			continue
		}
		own++
		if !ok || by.Mem > ctr.Mem || by.CPUs > float64(ctr.CPUs) || by.Mem < 0 {
			t.Errorf("%s: room for a container job %+v (reported %v) in a %d-CPU %d-byte runtime", n.Info.Name, by, ok, ctr.CPUs, ctr.Mem)
		}
		in := n.Metrics.Runtimes[proto.RuntimeContainer].Inside
		if !in.Good(n.Metrics.Time) || in.MemTotal != ctr.Mem || in.MemFree > in.MemAvailable || in.MemAvailable > in.MemTotal {
			t.Errorf("%s: reading inside the runtime %+v", n.Info.Name, in)
		}
	}
	if own == 0 {
		t.Fatal("the mock fleet has no node with a runtime of its own memory")
	}
}

// TestViewerSeesTheOriginsJobs: the mock as a machine that sent no job
// (-as devmac) carries what the dashboard reads there (SPEC §6.10): every
// job gx10 sent, as another origin's, with gx10 as its origin and the
// machine it runs on, those running on devmac itself among them; devmac
// has no jobs of its own, and the event stream sends mesh.jobs, never a
// job of its own.
func TestViewerSeesTheOriginsJobs(t *testing.T) {
	c := &lockedClock{t: time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)}
	s := New(Options{Seed: 9, Now: c.now, Viewer: "devmac"})
	for i := 0; i < 240; i++ {
		c.add(500 * time.Millisecond)
		s.Step()
	}
	st := s.State()
	if st.Self != "devmac" || len(st.Jobs) != 0 || len(st.Queue) != 0 {
		t.Fatalf("viewer: self %q, %d own jobs, queue %v", st.Self, len(st.Jobs), st.Queue)
	}
	for _, n := range st.Nodes {
		if n.Self != (n.Info.Name == "devmac") {
			t.Fatalf("node %s self=%v", n.Info.Name, n.Self)
		}
	}
	nodes := map[string]bool{}
	for _, j := range st.MeshJobs {
		if j.Origin != "gx10" || j.Stale || j.Via != "" {
			t.Fatalf("mesh job %s: origin %q stale %v via %q", j.Spec.ID, j.Origin, j.Stale, j.Via)
		}
		if j.State == proto.JobRunning {
			nodes[j.Node] = true
		}
	}
	if len(nodes) < 2 {
		t.Fatalf("running jobs on %v; want them on several machines", nodes)
	}

	srv := httptest.NewServer(s.Handler(""))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/v1/events", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	go func() {
		for i := 0; i < 40; i++ {
			c.add(500 * time.Millisecond)
			s.Step()
		}
	}()
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 1<<20), 4<<20)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		var ev proto.Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case proto.EventJob, proto.EventQueue, proto.EventStats:
			t.Fatalf("the viewer streams an event of its own: %s", ev.Type)
		case proto.EventMeshJobs:
			return
		}
	}
	t.Fatal("no mesh.jobs event")
}
