package execenv

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The gap rule (leftheard.go, SPEC §6.8): a container left before a span in
// which the node did not follow the engine's events is removed only once it
// has been heard unused for --older-than after that span. Times are the
// fake clock's and the events' own; nothing waits on a wall clock.

const gapLeft = "ooha-api-test-db-test-1" // left000000000001: left behind 4 days ago, nothing uses it

// followHeld follows the fake engine's held stream until the test ends it;
// it returns once the node has subscribed and decided whether the replay
// was whole (heard), and a stop that ends the stream and waits for it.
func (e *leftEnv) followHeld(t *testing.T) (stop func()) {
	t.Helper()
	heard := make(chan struct{})
	e.m.lc.mu.Lock()
	e.m.lc.onHeard = func() { close(heard) }
	e.m.lc.mu.Unlock()
	e.eng.mu.Lock()
	e.eng.hold = true
	e.eng.mu.Unlock()
	dk, _ := e.m.docker()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.m.followEvents(ctx, dk.api) }()
	select {
	case <-heard:
	case err := <-done:
		t.Fatalf("the follow ended before it subscribed: %v", err)
	}
	e.m.lc.mu.Lock()
	e.m.lc.onHeard = nil
	e.m.lc.mu.Unlock()
	return func() {
		cancel()
		<-done
		e.eng.mu.Lock()
		e.eng.hold = false
		e.eng.mu.Unlock()
	}
}

// cut follows the fake's stream once: it streams events and ends (a cut at
// the clock's time).
func (e *leftEnv) cut(t *testing.T, events ...dockerEvent) {
	t.Helper()
	e.eng.mu.Lock()
	e.eng.events = events
	e.eng.mu.Unlock()
	dk, _ := e.m.docker()
	if err := e.m.followEvents(context.Background(), dk.api); err != nil {
		t.Fatal(err)
	}
	e.eng.mu.Lock()
	e.eng.events = nil
	e.eng.mu.Unlock()
}

func (e *leftEnv) gapTrim(t *testing.T, when string) (removed bool, why string) {
	t.Helper()
	c, ok := byName(e.m.TrimLeft(context.Background(), 0, true))[gapLeft]
	if !ok {
		t.Fatalf("%s: %s not looked at", when, gapLeft)
	}
	return c.Removed, c.Why
}

func (ev dockerEvent) Time() time.Time { return time.Unix(0, ev.TimeNano) }

func stampOf(t time.Time) string { return t.UTC().Format("2006-01-02 15:04Z") }

// A stream cut longer than the engine's buffer: the exec into the container
// in the gap never reaches the node (the engine dropped it), so the
// container is kept, with the gap named, also in the node's status, until
// it has been heard unused for the whole bound after the gap.
func TestTrimLeftKeepsWhatAStreamCutCouldHaveHidden(t *testing.T) {
	e := leftCase(t)
	if removed, why := e.gapTrim(t, "no gap"); !removed {
		t.Fatalf("no gap: as before, it goes: %q", why)
	}
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	t1 := e.clock.Add(time.Hour)
	e.clock = t1
	e.cut(t, last) // the stream ends at t1
	// While the node does not listen, nothing is taken as unused.
	if removed, why := e.gapTrim(t, "cut, not following"); removed || !strings.Contains(why, "kran is not listening to the engine's events now (since "+stampOf(t1)+")") {
		t.Fatalf("while cut: removed %v, %q", removed, why)
	}
	// The node follows again 3 minutes later; the engine's buffer no
	// longer holds the last event read, nor the exec into the container
	// made in between. It holds one event half a microsecond after that
	// one: the window asked about, but not the event read.
	t2 := t1.Add(3 * time.Minute)
	e.clock = t2
	e.eng.mu.Lock()
	e.eng.buffer = []dockerEvent{
		engineEvent("container", "die", "zz-other-one", last.Time().Add(500*time.Nanosecond), map[string]string{"name": "x"}),
		engineEvent("container", "start", "zz-other-two", t2.Add(-time.Second), map[string]string{"name": "y"}),
	}
	e.eng.mu.Unlock()
	stop := e.followHeld(t)
	defer stop()
	want := "kept: kran was not listening from " + stampOf(t1) + " to " + stampOf(t2)
	if removed, why := e.gapTrim(t, "after the gap"); removed || !strings.HasPrefix(why, want) {
		t.Fatalf("after the gap: removed %v, %q; want %q", removed, why, want)
	}
	e.m.readLeftContainers(context.Background())
	status := false
	for _, l := range e.m.leftStatus() {
		if l.Name == gapLeft {
			status = strings.HasPrefix(l.Unheard, want)
		}
	}
	if !status {
		t.Fatalf("the node's status does not name the gap: %+v", e.m.leftStatus())
	}
	// Heard unused for exactly the bound after the gap: not yet.
	e.clock = t2.Add(24 * time.Hour)
	if removed, why := e.gapTrim(t, "a bound after"); removed {
		t.Fatalf("at the bound: removed (%q)", why)
	}
	e.clock = t2.Add(24*time.Hour + time.Second)
	if removed, why := e.gapTrim(t, "past the bound"); !removed {
		t.Fatalf("past the bound: kept: %q", why)
	}
}

// A replay the engine still holds is whole: a cut it can fill is no gap.
func TestAReplayTheEngineStillHoldsIsNoGap(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	e.clock = e.clock.Add(time.Hour)
	e.cut(t, last)
	e.clock = e.clock.Add(3 * time.Minute)
	e.eng.mu.Lock()
	e.eng.buffer = []dockerEvent{last, engineEvent("container", "start", "zz-other-two", e.clock.Add(-time.Second), map[string]string{"name": "y"})}
	e.eng.mu.Unlock()
	stop := e.followHeld(t)
	defer stop()
	if removed, why := e.gapTrim(t, "a whole replay"); !removed {
		t.Fatalf("kept after a whole replay: %q", why)
	}
	if n := len(e.m.lc.gaps); n != 0 {
		t.Fatalf("%d gaps", n)
	}
}

// A daemon restart: from the record it saved, the node knows it stopped
// listening at its stop; it is not listening until it follows again, and
// the gap it then records survives the next restart too.
func TestADaemonRestartIsAGapUntilTheEngineProvesTheReplayWhole(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	stopAt := e.clock.Add(time.Hour)
	e.clock = stopAt
	e.cut(t, last) // the daemon's stop ends its stream
	e.m.saveTouches(true)
	restart := func() {
		e.m.lc.mu.Lock()
		e.m.lc.touched, e.m.lc.touchLoaded, e.m.lc.eventsAt = nil, false, time.Time{}
		e.m.lc.listening, e.m.lc.deafFrom, e.m.lc.gaps = true, time.Time{}, nil // whatever it was: the file decides
		e.m.lc.mu.Unlock()
		e.m.loadTouches()
	}
	restart()
	e.clock = stopAt.Add(10 * time.Minute)
	if removed, why := e.gapTrim(t, "restarted, not yet following"); removed || !strings.Contains(why, "not listening to the engine's events now (since "+stampOf(stopAt)+")") {
		t.Fatalf("after the restart: removed %v, %q", removed, why)
	}
	// It follows again; the engine was restarted too and holds nothing.
	up := e.clock
	stop := e.followHeld(t)
	want := "kept: kran was not listening from " + stampOf(stopAt) + " to " + stampOf(up)
	if removed, why := e.gapTrim(t, "following again"); removed || !strings.HasPrefix(why, want) {
		t.Fatalf("following again: removed %v, %q", removed, why)
	}
	stop()
	e.m.saveTouches(true)
	restart()
	// The second start: the engine still holds the last event read, so this
	// restart is no gap; the first one is still known and still keeps it.
	e.m.lc.mu.Lock()
	last2 := e.m.lc.eventsAt
	e.m.lc.mu.Unlock()
	e.eng.mu.Lock()
	e.eng.buffer = []dockerEvent{engineEvent("container", "die", "zz-other-one", last2, map[string]string{"name": "x"})}
	e.eng.mu.Unlock()
	stop = e.followHeld(t)
	defer stop()
	if removed, why := e.gapTrim(t, "after the second restart"); removed || !strings.HasPrefix(why, want) {
		t.Fatalf("after the second restart: removed %v, %q", removed, why)
	}
	if n := len(e.m.lc.gaps); n != 1 {
		t.Fatalf("%d gaps after a whole replay, want the first one only", n)
	}
	e.clock = up.Add(24*time.Hour + time.Second)
	if removed, why := e.gapTrim(t, "past the bound"); !removed {
		t.Fatalf("past the bound: kept: %q", why)
	}
}

// A node that has never followed the events knows nothing of any use.
func TestANodeThatNeverFollowedTheEventsRemovesNothing(t *testing.T) {
	e := leftCase(t)
	e.m.lc.mu.Lock()
	e.m.lc.touchLoaded, e.m.lc.listening = false, false
	e.m.lc.mu.Unlock()
	e.m.loadTouches()
	if removed, why := e.gapTrim(t, "never followed"); removed || !strings.Contains(why, "since before it first followed the engine's events") {
		t.Fatalf("never followed: removed %v, %q", removed, why)
	}
}
