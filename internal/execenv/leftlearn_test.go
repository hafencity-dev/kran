package execenv

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The reader never waits on the engine (review B1): the engine drops events
// for a subscriber that does not read for 100 ms with 1024 queued. An engine
// whose inspect hangs: the reader still drains its stream and asks the
// engine nothing; the health commands are learned beside it, one lookup per
// container, a failed one remembered and tried again after leftHealthRetry,
// never per event; an exec before its container's command is known counts
// as a use, and once it is known a health check is dropped and another
// command is a use. Channels and the fake clock only.
func TestTheReaderNeverWaitsOnTheEngine(t *testing.T) {
	e := leftCase(t)
	const checked, other = "stop000000000001", "left000000000001" // ooha-gate-createbuckets-1, ooha-api-test-db-test-1
	e.eng.mu.Lock()
	e.eng.ctrs[checked].health = []string{"CMD-SHELL", "pg_isready -U postgres"}
	e.eng.gate = map[string]chan struct{}{checked: make(chan struct{}), other: make(chan struct{})}
	e.eng.arrived = make(chan string, 8)
	e.eng.fails = map[string]int{checked: 1}
	e.eng.mu.Unlock()
	end := e.clock.Add(-4 * day)
	by := func(job string) map[string]string { return map[string]string{createdByLabel: job} }
	stream := func(n int, from time.Time) []dockerEvent {
		var evs []dockerEvent
		for i := 0; i < n; i++ {
			evs = append(evs, engineEvent("container", "exec_create: /bin/sh -c pg_isready -U postgres", checked, from.Add(time.Duration(i)*time.Second), by("j-stopped")))
		}
		return evs
	}
	evs := append(stream(50, end.Add(time.Hour)), engineEvent("container", "exec_create: psql -c select 1", other, end.Add(2*time.Hour), by("j-left")))
	e.eng.mu.Lock()
	e.eng.events = evs
	e.eng.mu.Unlock()
	dk, _ := e.m.docker()

	// 1. No learner runs: any inspect now would be the reader's own.
	done := make(chan error, 1)
	go func() { done <- e.m.followEvents(context.Background(), dk.api) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case id := <-e.eng.arrived:
		t.Fatalf("the reader asked the engine for %s", id)
	}
	e.listening() // the fake's stream ended: a cut, not what this test is about
	if got := e.lastRead(); got.TimeNano != evs[len(evs)-1].TimeNano {
		t.Fatalf("the reader did not drain its stream: last read %v", got.Time())
	}
	if e.m.pendingAfter(checked, end).IsZero() || e.m.pendingAfter(other, end).IsZero() {
		t.Fatal("an exec before its container's command is known is not kept as a use")
	}
	if n := len(e.m.learnQueue()); n != 2 {
		t.Fatalf("%d lookups queued for 51 execs into 2 containers, want 2", n)
	}

	// 2. The learner: one lookup at a time; the first fails.
	learned := make(chan string, 8)
	e.m.lc.mu.Lock()
	e.m.lc.onLearned = func(id string) { learned <- id }
	e.m.lc.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { e.m.healthLearner(ctx); close(stopped) }()
	for _, id := range []string{checked, other} {
		if got := <-e.eng.arrived; got != id {
			t.Fatalf("lookup of %s, want %s", got, id)
		}
		close(e.eng.gate[id])
		if got := <-learned; got != id {
			t.Fatalf("learned %s, want %s", got, id)
		}
	}
	cancel()
	<-stopped
	e.eng.mu.Lock()
	e.eng.gate = nil
	e.eng.mu.Unlock()
	got := byName(e.m.TrimLeft(context.Background(), 0, true))
	if c := got["ooha-gate-createbuckets-1"]; c.Removed || !strings.Contains(c.Why, "not yet told from its health check, so it counts as a use") {
		t.Fatalf("a failed lookup: the execs must count as uses: %+v", c)
	}
	if c := got[gapLeft]; c.Removed || !strings.HasPrefix(c.Why, "used ") {
		t.Fatalf("an exec of another command, learned: %+v", c)
	}

	// 3. Fifty more health checks within leftHealthRetry: no new lookup of
	// that container (the trim's scan above asked for the others).
	queued := func(id string) int {
		n := 0
		q := e.m.learnQueue()
		for len(q) > 0 {
			if <-q == id {
				n++
			}
		}
		return n
	}
	queued("")
	e.eng.mu.Lock()
	e.eng.events = stream(50, end.Add(3*time.Hour))
	e.eng.mu.Unlock()
	e.cut(t, e.eng.events...)
	e.listening()
	if n := queued(checked); n != 0 {
		t.Fatalf("%d lookups queued for a failed one within its wait", n)
	}
	// After the wait, fifty more: exactly one lookup.
	e.clock = e.clock.Add(leftHealthRetry + time.Second)
	e.cut(t, stream(50, end.Add(4*time.Hour))...)
	e.listening()
	if n := queued(checked); n != 1 {
		t.Fatalf("%d lookups queued after the wait, want 1", n)
	}
	e.m.learnHealth(context.Background(), dk.api, checked)
	if !e.m.pendingAfter(checked, end).IsZero() || e.m.touchedAt(checked).After(end) {
		t.Fatal("health checks, once told, must not count as a use")
	}
	if c := byName(e.m.TrimLeft(context.Background(), 0, true))["ooha-gate-createbuckets-1"]; !c.Removed {
		t.Fatalf("only health checks ran in it: %+v", c)
	}
}
