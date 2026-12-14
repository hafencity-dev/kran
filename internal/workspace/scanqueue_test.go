package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// queued drives a scanQueue by hand: every scan reports that it started and
// waits to be released; leases end only when the test says so.
type queued struct {
	t       *testing.T
	q       *scanQueue
	joined  chan struct{}
	started chan *held
}

// held is one started scan.
type held struct {
	key     string
	ctx     context.Context
	release chan struct{}
}

type answer struct {
	m   *proto.Manifest
	err error
}

func newQueued(t *testing.T) *queued {
	h := &queued{t: t, q: newScanQueue(), joined: make(chan struct{}, 64), started: make(chan *held, 64)}
	h.q.slots = 2 // deterministic 2-slot fixture for queue unit tests
	h.q.joined = func() { h.joined <- struct{}{} }
	h.q.lease = func() (<-chan time.Time, func()) { return nil, func() {} }
	return h
}

func (h *queued) ask(ctx context.Context, key string) chan answer {
	h.t.Helper()
	out := make(chan answer, 1)
	var n atomic.Int64
	go func() {
		m, err := h.q.scan(ctx, key, func(ctx context.Context) (*proto.Manifest, error) {
			s := &held{key: key, ctx: ctx, release: make(chan struct{})}
			h.started <- s
			select {
			case <-s.release:
				return &proto.Manifest{Root: key, Entries: []proto.ManifestEntry{{Path: key, Size: n.Add(1)}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		out <- answer{m, err}
	}()
	wait(h.t, h.joined, "the request to join")
	return out
}

func wait[T any](t *testing.T, c <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("waited in vain for %s", what)
		panic("unreachable")
	}
}

// next waits for the next scan to start.
func (h *queued) next() *held { h.t.Helper(); return wait(h.t, h.started, "a scan to start") }

// state is what the queue holds: counted scans running and scans waiting.
func (h *queued) state() (busy, waiting int) {
	h.q.mu.Lock()
	defer h.q.mu.Unlock()
	return h.q.busy, len(h.q.queue)
}

func (h *queued) wantState(busy, waiting int) {
	h.t.Helper()
	if b, w := h.state(); b != busy || w != waiting {
		h.t.Fatalf("%d scans counted and %d waiting, want %d and %d", b, w, busy, waiting)
	}
}

func done(t *testing.T, c chan answer) *proto.Manifest {
	t.Helper()
	a := wait(t, c, "an answer")
	if a.err != nil {
		t.Fatal(a.err)
	}
	return a.m
}

func TestScansRunTwoAtATime(t *testing.T) {
	h := newQueued(t)
	ctx := context.Background()
	a, b := h.ask(ctx, "a"), h.ask(ctx, "b")
	c, d := h.ask(ctx, "c"), h.ask(ctx, "d")
	h.wantState(2, 2)
	one, two := h.next(), h.next()
	if one.key+two.key != "ab" && one.key+two.key != "ba" {
		t.Fatalf("started %s and %s, want the two oldest", one.key, two.key)
	}
	close(one.release)
	three := h.next()
	if three.key != "c" {
		t.Fatalf("started %s, want c, the oldest waiting", three.key)
	}
	close(two.release)
	four := h.next()
	close(three.release)
	close(four.release)
	for _, r := range []chan answer{a, b, c, d} {
		done(t, r)
	}
	h.wantState(0, 0)
}

// Requests that arrive while a tree is scanned share one scan after it, never
// the one already running; each caller owns its manifest.
func TestWaitingRequestsShareTheNextScanOfATree(t *testing.T) {
	h := newQueued(t)
	ctx := context.Background()
	first := h.ask(ctx, "a")
	running := h.next()
	var later []chan answer
	for range 3 {
		later = append(later, h.ask(ctx, "a"))
	}
	h.wantState(1, 1) // a slot is free, but one scan of a tree at a time
	close(running.release)
	if m := done(t, first); m.Root != "a" {
		t.Fatalf("%+v", m)
	}
	second := h.next()
	select {
	case a := <-later[0]:
		t.Fatalf("a request made during a scan was answered by it: %+v", a)
	default:
	}
	close(second.release)
	var got []*proto.Manifest
	for _, r := range later {
		got = append(got, done(t, r))
	}
	got[0].Entries[0].Path = "changed by its caller"
	if got[1].Entries[0].Path != "a" || got[2].Entries[0].Path != "a" {
		t.Fatal("callers share one manifest")
	}
	select {
	case s := <-h.started:
		t.Fatalf("a third scan of %s", s.key)
	default:
	}
	h.wantState(0, 0)
}

func TestAScanNobodyWaitsForIsDropped(t *testing.T) {
	h := newQueued(t)
	bg := context.Background()
	actx, acancel := context.WithCancel(bg)
	a := h.ask(actx, "a")
	b := h.ask(bg, "b")
	c1ctx, c1cancel := context.WithCancel(bg)
	c2ctx, c2cancel := context.WithCancel(bg)
	c1, c2 := h.ask(c1ctx, "c"), h.ask(c2ctx, "c")
	one, two := h.next(), h.next()
	if one.key != "a" {
		one, two = two, one
	}
	c1cancel()
	if r := wait(t, c1, "the canceled request"); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("%v", r.err)
	}
	h.wantState(2, 1) // another job still waits for c
	c2cancel()
	wait(t, c2, "the canceled request")
	h.wantState(2, 0)
	d := h.ask(bg, "d")
	// The last waiter of a running scan cancels it: its slot comes free.
	acancel()
	wait(t, a, "the canceled request")
	wait(t, one.ctx.Done(), "the scan to be canceled")
	next := h.next()
	if next.key != "d" {
		t.Fatalf("started %s, want d (c has nobody waiting)", next.key)
	}
	close(two.release)
	close(next.release)
	done(t, b)
	done(t, d)
	h.wantState(0, 0)
}

// A scan that outlasts its lease stops holding a slot and its tree.
func TestAStuckScanDoesNotStopTheOthers(t *testing.T) {
	h := newQueued(t)
	leases := make(chan chan time.Time, 64)
	h.q.lease = func() (<-chan time.Time, func()) {
		c := make(chan time.Time)
		leases <- c
		return c, func() {}
	}
	ctx := context.Background()
	a := h.ask(ctx, "a")
	stuckA, leaseA := h.next(), wait(t, leases, "a lease")
	b := h.ask(ctx, "b")
	stuckB, leaseB := h.next(), wait(t, leases, "a lease")
	c := h.ask(ctx, "c")
	again := h.ask(ctx, "a")
	h.wantState(2, 2)
	leaseA <- time.Time{}
	third := h.next()
	if third.key != "c" {
		t.Fatalf("started %s, want c", third.key)
	}
	leaseB <- time.Time{}
	fourth := h.next()
	if fourth.key != "a" {
		t.Fatalf("started %s, want a again", fourth.key)
	}
	h.wantState(2, 0)
	for _, s := range []*held{stuckA, stuckB, third, fourth} {
		close(s.release)
	}
	for _, r := range []chan answer{a, b, c, again} {
		done(t, r)
	}
	h.wantState(0, 0)
}

func TestAnUrgentScanDoesNotWaitForASlot(t *testing.T) {
	h := newQueued(t)
	bg := context.Background()
	a, b := h.ask(bg, "a"), h.ask(bg, "b")
	one, two := h.next(), h.next()
	c := h.ask(bg, "c")
	h.wantState(2, 1)
	c2 := h.ask(Urgent(bg), "c") // joins c's waiting scan and starts it
	h.wantState(2, 0)
	sc := h.next()
	a2 := h.ask(Urgent(bg), "a") // a is being scanned: a second scan now
	sa := h.next()
	if sc.key != "c" || sa.key != "a" {
		t.Fatalf("started %s and %s", sc.key, sa.key)
	}
	h.wantState(2, 0)
	close(sc.release)
	close(sa.release)
	done(t, c)
	done(t, c2)
	done(t, a2)
	h.wantState(2, 0) // a and b still run: urgent scans held no slot
	close(one.release)
	close(two.release)
	done(t, a)
	done(t, b)
	h.wantState(0, 0)
}

func TestAScanThatPanicsIsAnError(t *testing.T) {
	q := newScanQueue()
	_, err := q.scan(context.Background(), "a", func(context.Context) (*proto.Manifest, error) { panic("boom") })
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if q.busy != 0 || len(q.running) != 0 {
		t.Fatalf("slot kept: %d %v", q.busy, q.running)
	}
}

func TestScanKeyTellsScansApart(t *testing.T) {
	ws := proto.Workspace{Root: "/w", RepoID: "r", Git: true}
	other, id, plain := ws, ws, ws
	other.Root, id.RepoID, plain.Git = "/x", "s", false
	keys := []string{
		scanKey(ws, nil, nil), scanKey(other, nil, nil), scanKey(id, nil, nil), scanKey(plain, nil, nil),
		scanKey(ws, []string{"a"}, nil), scanKey(ws, nil, []string{"a"}), scanKey(ws, []string{"a", "b"}, nil), scanKey(ws, []string{"a b"}, nil),
	}
	slices.Sort(keys)
	if n := len(slices.Compact(keys)); n != 8 {
		t.Fatalf("%d different keys, want 8", n)
	}
}

// Every kind of change made before a job asks is in that job's manifest,
// although a scan of the same tree is running when it asks; the jobs that
// wait share one scan.
func TestAJobNeverGetsAScanOlderThanItsRequest(t *testing.T) {
	type change struct {
		name   string
		do     func(t *testing.T, root string)
		verify func(t *testing.T, em map[string]proto.ManifestEntry)
	}
	has := func(path, content string) func(*testing.T, map[string]proto.ManifestEntry) {
		return func(t *testing.T, em map[string]proto.ManifestEntry) {
			t.Helper()
			if e, ok := em[path]; !ok || e.Hash != sha(content) {
				t.Errorf("%s: %+v (present %v), want the content %q", path, e, ok, content)
			}
		}
	}
	lacks := func(path string) func(*testing.T, map[string]proto.ManifestEntry) {
		return func(t *testing.T, em map[string]proto.ManifestEntry) {
			t.Helper()
			if _, ok := em[path]; ok {
				t.Errorf("%s is still in the manifest", path)
			}
		}
	}
	changes := []change{
		{"modified tracked file", func(t *testing.T, root string) {
			index, head := fileState(t, root, ".git/index"), fileState(t, root, ".git/HEAD")
			writeFile(t, root, "tracked.txt", "a longer second version")
			// Why kran keeps no listing keyed by git's own files: an edit
			// changes neither the index nor HEAD.
			if fileState(t, root, ".git/index") != index || fileState(t, root, ".git/HEAD") != head {
				t.Error("an edit changed git's index or HEAD")
			}
		}, has("tracked.txt", "a longer second version")},
		{"same size, mtime put back", func(t *testing.T, root string) {
			p := filepath.Join(root, "tracked.txt")
			fi, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, root, "tracked.txt", "VERSION 1")
			if err := os.Chtimes(p, fi.ModTime(), fi.ModTime()); err != nil {
				t.Fatal(err)
			}
		}, has("tracked.txt", "VERSION 1")},
		{"new untracked file", func(t *testing.T, root string) { writeFile(t, root, "dir/new.txt", "new") }, has("dir/new.txt", "new")},
		{"deleted file", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, "tracked.txt")); err != nil {
				t.Fatal(err)
			}
		}, lacks("tracked.txt")},
		{"changed .gitignore", func(t *testing.T, root string) { writeFile(t, root, ".gitignore", "dir/\n") }, has("debug.log", "log")},
		{"branch switch", func(t *testing.T, root string) { runGit(t, root, "checkout", "-q", "other") }, func(t *testing.T, em map[string]proto.ManifestEntry) {
			has("tracked.txt", "on the other branch")(t, em)
			has("only-other.txt", "other")(t, em)
		}},
	}
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			root := newRepo(t)
			writeFile(t, root, ".gitignore", "*.log\n")
			writeFile(t, root, "tracked.txt", "version 1")
			runGit(t, root, "add", ".")
			runGit(t, root, "commit", "-qm", "one")
			runGit(t, root, "checkout", "-qb", "other")
			writeFile(t, root, "tracked.txt", "on the other branch")
			writeFile(t, root, "only-other.txt", "other")
			runGit(t, root, "add", ".")
			runGit(t, root, "commit", "-qm", "two")
			runGit(t, root, "checkout", "-q", "main")
			writeFile(t, root, "debug.log", "log")
			ws, err := Detect(ctx, root)
			if err != nil {
				t.Fatal(err)
			}
			s := testScanner(t)
			if _, err := s.Scan(ctx, ws, nil, nil); err != nil { // warms the hash cache
				t.Fatal(err)
			}
			var scans atomic.Int64
			reached, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			old := afterCacheLoad
			defer func() { afterCacheLoad = old }()
			afterCacheLoad = func(string) {
				if scans.Add(1) == 1 { // the first scan is held after its walk
					once.Do(func() { close(reached) })
					<-release
				}
			}
			joined := make(chan struct{}, 8)
			s.queue.joined = func() { joined <- struct{}{} }
			ask := func() chan answer {
				out := make(chan answer, 1)
				go func() {
					m, err := s.Scan(ctx, ws, nil, nil)
					out <- answer{m, err}
				}()
				wait(t, joined, "the request to join")
				return out
			}
			before := ask()
			wait(t, reached, "the first scan")
			c.do(t, root)
			after := []chan answer{ask(), ask(), ask()}
			close(release)
			done(t, before)
			for _, r := range after {
				c.verify(t, entryMap(done(t, r)))
			}
			if n := scans.Load(); n != 2 {
				t.Errorf("%d scans for one running and three waiting requests, want 2", n)
			}
		})
	}
}

// fileState is what a change of a file would show: its stat key and content.
func fileState(t *testing.T, root, rel string) string {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{sha(string(b)), fi.ModTime().String()}, " ")
}
