package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// scripted is a listing driven by hand: a shell script in git's place that
// waits for step() where it reads a line, a clock the test moves and looks
// the test sends.
type scripted struct {
	t      *testing.T
	l      *listRunner
	mu     sync.Mutex
	clock  time.Time
	ticks  chan time.Time
	looked chan struct{}
	heard  chan int64
	stdin  *os.File
	busy   uint64 // added to the process's activity at every look
	act    uint64
	result chan error
	output []byte
}

func newScripted(t *testing.T, script string) *scripted {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(); r.Close() })
	s := &scripted{t: t, clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), ticks: make(chan time.Time),
		looked: make(chan struct{}, 1), heard: make(chan int64, 64), stdin: w, result: make(chan error, 1)}
	s.l = newListRunner()
	s.l.now = func() time.Time { s.mu.Lock(); defer s.mu.Unlock(); return s.clock }
	s.l.ticks = func() (<-chan time.Time, func()) { return s.ticks, func() {} }
	s.l.activity = func(int) (uint64, bool) {
		s.act += s.busy
		v := s.act
		s.looked <- struct{}{}
		return v, true
	}
	s.l.heard = func(n int64) { s.heard <- n }
	s.l.command = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, "sh", "-c", script)
		c.Stdin = r
		return c
	}
	return s
}

func (s *scripted) start(ctx context.Context) {
	go func() {
		out, err := s.l.run(ctx, "/w/tree", "/w/tree", "ls-files")
		s.output = out
		s.result <- err
	}()
}

// paths waits until git printed n paths in all.
func (s *scripted) paths(n int64) {
	s.t.Helper()
	for {
		select {
		case got := <-s.heard:
			if got >= n {
				return
			}
		case err := <-s.result:
			s.t.Fatalf("the listing ended before it printed %d paths: %v", n, err)
		case <-time.After(30 * time.Second):
			s.t.Fatalf("no %d paths", n)
		}
	}
}

// look moves the clock by d and lets the runner look at the listing.
func (s *scripted) look(d time.Duration) {
	s.t.Helper()
	s.mu.Lock()
	s.clock = s.clock.Add(d)
	s.mu.Unlock()
	select {
	case s.ticks <- time.Time{}:
	case err := <-s.result:
		s.t.Fatalf("the listing ended instead of being looked at: %v", err)
	case <-time.After(30 * time.Second):
		s.t.Fatal("the listing takes no look")
	}
	<-s.looked
}

func (s *scripted) step() {
	s.t.Helper()
	if _, err := s.stdin.WriteString("\n"); err != nil {
		s.t.Fatal(err)
	}
}

func (s *scripted) end() error {
	s.t.Helper()
	select {
	case err := <-s.result:
		return err
	case <-time.After(30 * time.Second):
		s.t.Fatal("the listing did not end")
		return nil
	}
}

// A listing that keeps printing is waited for, far beyond the old 60 s and
// beyond the bound on silence: output resets that bound.
func TestListingThatKeepsPrintingIsNotGivenUp(t *testing.T) {
	s := newScripted(t, `printf 'a\0'; read x; printf 'b\0'; read x; printf 'c\0'; read x; printf 'd\0'`)
	s.start(context.Background())
	for n := int64(1); n <= 3; n++ {
		s.paths(n)
		s.look(0)
		s.look(4 * time.Minute)
		s.step()
	}
	if err := s.end(); err != nil {
		t.Fatalf("12 minutes of a listing that keeps printing: %v", err)
	}
	if got := string(s.output); got != "a\x00b\x00c\x00d\x00" {
		t.Fatalf("output %q", got)
	}
}

// A listing with no sign of progress is given up at the bound on silence,
// not before, and says which workspace, how long, how many paths.
func TestListingWithoutProgressIsGivenUp(t *testing.T) {
	s := newScripted(t, `printf 'a\0b\0c\0'; read x`)
	s.start(context.Background())
	s.paths(3)
	s.look(time.Second) // the output is seen: silence starts here
	s.look(listIdle - time.Second)
	s.look(time.Second)
	err := s.end()
	var le *ListError
	if !errors.As(err, &le) {
		t.Fatalf("err = %v, want a *ListError", err)
	}
	if le.Ceiling || le.Paths != 3 || le.Silent != listIdle || le.Waited != listIdle+time.Second || le.Root != "/w/tree" {
		t.Fatalf("%+v", *le)
	}
	for _, want := range []string{"workspace /w/tree", "gave up after 5m1s", "3 paths listed so far", "no progress for 5m0s"} {
		if !strings.Contains(le.Error(), want) {
			t.Errorf("message %q lacks %q", le.Error(), want)
		}
	}
}

// git's walk for untracked files prints nothing: a process that works (CPU,
// context switches) is progress too, until the ceiling.
func TestSilentListingThatWorksRunsUntilTheCeiling(t *testing.T) {
	s := newScripted(t, `read x`)
	s.busy = 1
	s.start(context.Background())
	s.look(0) // the listing runs: its start is read
	for i := 0; i < 4; i++ {
		s.look(4 * time.Minute) // 16 minutes without a byte
	}
	s.look(4 * time.Minute)
	var le *ListError
	if err := s.end(); !errors.As(err, &le) {
		t.Fatalf("err = %v, want a *ListError", err)
	}
	if !le.Ceiling || le.Waited != listCeiling || le.Paths != 0 || !strings.Contains(le.Error(), "ceiling of 20m0s") {
		t.Fatalf("%+v: %v", *le, le)
	}
}

// A canceled job ends its listing as canceled, not as an overloaded disk.
func TestListingCanceled(t *testing.T) {
	s := newScripted(t, `printf 'a\0'; read x`)
	ctx, cancel := context.WithCancel(context.Background())
	s.start(ctx)
	s.paths(1)
	cancel()
	if err := s.end(); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

// git's own failure keeps git's message.
func TestListingReportsGitsError(t *testing.T) {
	s := newScripted(t, `echo 'fatal: index file corrupt' >&2; exit 128`)
	s.start(context.Background())
	if err := s.end(); err == nil || !strings.Contains(err.Error(), "git ls-files: fatal: index file corrupt") {
		t.Fatalf("err = %v", err)
	}
}

// A scan whose listing is given up returns that error as it is: it names
// the workspace itself.
func TestScanReturnsTheListingError(t *testing.T) {
	root := newRepo(t)
	ws, err := Detect(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	s := testScanner(t)
	sc := newScripted(t, `read x`)
	s.list = sc.l
	done := make(chan error, 1)
	go func() {
		_, err := s.Scan(context.Background(), ws, nil, nil)
		done <- err
	}()
	sc.result = done
	sc.look(0) // the listing runs: its start is read
	sc.look(listIdle)
	err = sc.end()
	var le *ListError
	if !errors.As(err, &le) || le.Root != root || !strings.HasPrefix(err.Error(), "listing the files of workspace "+root+":") {
		t.Fatalf("err = %v", err)
	}
	sub := &ListError{Root: "/w", Dir: "/w/vendor/x", Silent: listIdle, Limit: listIdle}
	if !strings.Contains(sub.Error(), "workspace /w (in /w/vendor/x)") {
		t.Fatalf("a submodule's listing: %v", sub)
	}
}
