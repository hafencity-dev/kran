package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The gap rule (leftheard.go, SPEC §6.8): a container left before a span in
// which the node did not follow the engine's events is removed only once it
// has been heard unused for --older-than after that span. Whether a
// re-follow heard everything is decided by the stream's first event
// (followEvents); the fake engine replays from its ring as Docker 29.2.1
// does. Times are the fake clock's and the events' own; nothing waits on a
// wall clock.

const gapLeft = "ooha-api-test-db-test-1" // left000000000001: left behind 4 days ago, nothing uses it

// followHeld follows the fake engine's held stream until the test ends it;
// it returns once the node has read the stream's first event (heard), and a
// stop that ends the stream and waits for it.
func (e *leftEnv) followHeld(t *testing.T) (stop func()) {
	t.Helper()
	heard := make(chan struct{})
	var once sync.Once
	e.m.lc.mu.Lock()
	e.m.lc.onHeard = func() { once.Do(func() { close(heard) }) }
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
		t.Fatalf("the follow ended before its first event: %v", err)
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
	ring, live := e.eng.ring, e.eng.live
	e.eng.ring, e.eng.live, e.eng.events = nil, nil, events
	e.eng.mu.Unlock()
	dk, _ := e.m.docker()
	if err := e.m.followEvents(context.Background(), dk.api); err != nil {
		t.Fatal(err)
	}
	e.eng.mu.Lock()
	e.eng.ring, e.eng.live, e.eng.events = ring, live, nil
	e.eng.mu.Unlock()
}

// engineHas sets the fake engine's ring (its buffer) and what it streams live.
func (e *leftEnv) engineHas(ring []dockerEvent, live ...dockerEvent) {
	e.eng.mu.Lock()
	defer e.eng.mu.Unlock()
	if ring == nil {
		ring = []dockerEvent{}
	}
	e.eng.ring, e.eng.live = ring, live
}

// restart is a daemon restart: the state in memory goes, the file decides.
func (e *leftEnv) restart() {
	e.m.lc.mu.Lock()
	e.m.lc.touched, e.m.lc.touchLoaded, e.m.lc.eventsAt, e.m.lc.lastID, e.m.lc.lastAction = nil, false, time.Time{}, "", ""
	e.m.lc.listening, e.m.lc.deafFrom, e.m.lc.gaps, e.m.lc.pending = true, time.Time{}, nil, nil // whatever it was
	e.m.lc.mu.Unlock()
	e.m.loadTouches()
}

// lastRead is the last event the node read, as the engine would replay it.
func (e *leftEnv) lastRead() dockerEvent {
	e.m.lc.mu.Lock()
	defer e.m.lc.mu.Unlock()
	return engineEvent("container", e.m.lc.lastAction, e.m.lc.lastID, e.m.lc.eventsAt, map[string]string{"name": "x"})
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

func gapWords(from, to time.Time) string {
	return "kept: kran may have missed the engine's events before " + stampOf(to) + " (a span it noticed from " + stampOf(from) + ")"
}

func openWords(from time.Time) string {
	return "kran is not following the engine's events now (it may have missed them since " + stampOf(from) + ")"
}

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
	if removed, why := e.gapTrim(t, "cut, not following"); removed || !strings.Contains(why, openWords(t1)) {
		t.Fatalf("while cut: removed %v, %q", removed, why)
	}
	// The node follows again 3 minutes later; the engine's buffer no longer
	// holds the last event read. It holds one half a microsecond after it,
	// which is not that event.
	t2 := t1.Add(3 * time.Minute)
	e.clock = t2
	e.engineHas([]dockerEvent{
		engineEvent("container", "die", "zz-other-one", last.Time().Add(500*time.Nanosecond), map[string]string{"name": "x"}),
		engineEvent("container", "start", "zz-other-two", t2.Add(-time.Second), map[string]string{"name": "y"}),
	})
	stop := e.followHeld(t)
	defer stop()
	want := gapWords(t1, t2)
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
	e.clock = t2.Add(24 * time.Hour)
	if removed, why := e.gapTrim(t, "a bound after"); removed {
		t.Fatalf("at the bound: removed (%q)", why)
	}
	e.clock = t2.Add(24*time.Hour + time.Second)
	if removed, why := e.gapTrim(t, "past the bound"); !removed {
		t.Fatalf("past the bound: kept: %q", why)
	}
}

// A replay that starts with the last event read is whole: no gap.
func TestAReplayTheEngineStillHoldsIsNoGap(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	e.clock = e.clock.Add(time.Hour)
	e.cut(t, last)
	e.clock = e.clock.Add(3 * time.Minute)
	e.engineHas([]dockerEvent{
		engineEvent("container", "die", "zz-older", last.Time().Add(-time.Second), map[string]string{"name": "x"}),
		last,
		engineEvent("container", "start", "zz-other-two", e.clock.Add(-time.Second), map[string]string{"name": "y"}),
	})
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
	e.restart()
	e.clock = stopAt.Add(10 * time.Minute)
	if removed, why := e.gapTrim(t, "restarted, not yet following"); removed || !strings.Contains(why, openWords(stopAt)) {
		t.Fatalf("after the restart: removed %v, %q", removed, why)
	}
	// It follows again; the engine was restarted too and holds nothing.
	up := e.clock
	e.engineHas(nil, engineEvent("container", "start", "zz-new", up.Add(-time.Second), map[string]string{"name": "n"}))
	stop := e.followHeld(t)
	want := gapWords(stopAt, up)
	if removed, why := e.gapTrim(t, "following again"); removed || !strings.HasPrefix(why, want) {
		t.Fatalf("following again: removed %v, %q", removed, why)
	}
	stop()
	e.m.saveTouches(true)
	e.restart()
	// The second start: the engine still holds the last event read, so this
	// restart is no gap; the first one is still known and still keeps it.
	e.engineHas([]dockerEvent{e.lastRead()})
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

// A node that has never followed the events knows nothing of any use, and
// its first follow is a gap whatever the engine replays (review F4).
func TestANodeThatNeverFollowedTheEventsRemovesNothing(t *testing.T) {
	e := leftCase(t)
	e.m.lc.mu.Lock()
	e.m.lc.touchLoaded, e.m.lc.listening = false, false
	e.m.lc.mu.Unlock()
	e.m.loadTouches()
	if removed, why := e.gapTrim(t, "never followed"); removed || !strings.Contains(why, "since before it first followed the engine's events") {
		t.Fatalf("never followed: removed %v, %q", removed, why)
	}
	// Its first follow: the engine replays an event at the very time it
	// asks from. Still a gap: there was no last event to prove.
	e.engineHas([]dockerEvent{engineEvent("container", "start", "zz-first", e.clock, map[string]string{"name": "f"})})
	stop := e.followHeld(t)
	defer stop()
	if n := len(e.m.lc.gaps); n != 1 || !e.m.lc.gaps[0].From.IsZero() || !e.m.lc.gaps[0].To.Equal(e.clock) {
		t.Fatalf("first follow: gaps %+v, want one from a time not known to now", e.m.lc.gaps)
	}
	if removed, why := e.gapTrim(t, "first follow"); removed || !strings.Contains(why, "a span it noticed from before it first followed the engine's events") {
		t.Fatalf("first follow: removed %v, %q", removed, why)
	}
}

// A daemon killed while it listened (kill -9) left a file saved while it
// listened: the start believes none of it but what it says it heard, and
// is not listening from the last event it saved (review F4).
func TestAFileSavedWhileListeningIsNotTakenForListening(t *testing.T) {
	e := leftCase(t)
	saved := e.clock.Add(-10 * time.Minute)
	e.m.noteEvent(engineEvent("container", "start", "zz-other-one", saved, map[string]string{"name": "x"}), saved)
	e.m.saveTouches(true) // while listening: no deaf_from in the file
	e.restart()
	e.m.lc.mu.Lock()
	listening, from := e.m.lc.listening, e.m.lc.deafFrom
	e.m.lc.mu.Unlock()
	if listening || !from.Equal(saved) {
		t.Fatalf("after kill -9: listening %v from %v, want not listening from %v", listening, from, saved)
	}
	if removed, why := e.gapTrim(t, "after kill -9"); removed || !strings.Contains(why, openWords(saved)) {
		t.Fatalf("after kill -9: removed %v, %q", removed, why)
	}
}

// The engine answers 200 before it subscribes (review F3): a stream that
// ends before its first event proves nothing, and the node never counted
// as listening.
func TestAStreamWithoutAnEventProvesNothing(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	t1 := e.clock.Add(time.Hour)
	e.clock = t1
	e.cut(t, last)
	heard := 0
	e.m.lc.mu.Lock()
	e.m.lc.onHeard = func() { heard++ }
	e.m.lc.mu.Unlock()
	e.clock = t1.Add(time.Minute)
	e.engineHas(nil) // 200, then the stream ends with nothing in it
	dk, _ := e.m.docker()
	if err := e.m.followEvents(context.Background(), dk.api); err != nil {
		t.Fatal(err)
	}
	e.m.lc.mu.Lock()
	listening, from, gaps := e.m.lc.listening, e.m.lc.deafFrom, len(e.m.lc.gaps)
	e.m.lc.mu.Unlock()
	if heard != 0 || listening || !from.Equal(t1) || gaps != 0 {
		t.Fatalf("a stream with no event: heard %d, listening %v from %v, %d gaps", heard, listening, from, gaps)
	}
}

// The engine's clock stepped back during a cut (review F1): its newer
// events carry older times, so its replay from the last event read stops at
// once, though that event is still in its buffer. The first event is
// another one: a gap.
func TestAnEngineClockSteppedBackIsAGap(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	t1 := e.clock.Add(time.Hour)
	e.clock = t1
	e.cut(t, last)
	t2 := t1.Add(3 * time.Minute)
	e.clock = t2
	e.engineHas([]dockerEvent{last, engineEvent("container", "start", "zz-stepped", last.Time().Add(-30*time.Second), map[string]string{"name": "s"})},
		engineEvent("container", "die", "zz-stepped", last.Time().Add(-29*time.Second), map[string]string{"name": "s"}))
	stop := e.followHeld(t)
	defer stop()
	if removed, why := e.gapTrim(t, "clock stepped back"); removed || !strings.HasPrefix(why, gapWords(t1, t2)) {
		t.Fatalf("clock stepped back: removed %v, %q", removed, why)
	}
}

// The node's status says at once that it hears the engine again, not at
// the next scan ten minutes later (review N1).
func TestStatusSaysAtOnceWhenTheNodeHearsAgain(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	e.cut(t, last)
	e.m.readLeftContainers(context.Background())
	unheard := func() string {
		for _, l := range e.m.leftStatus() {
			if l.Name == gapLeft {
				return l.Unheard
			}
		}
		t.Fatalf("%s not in the status", gapLeft)
		return ""
	}
	if u := unheard(); !strings.Contains(u, "not following the engine's events now") {
		t.Fatalf("while cut: %q", u)
	}
	e.engineHas([]dockerEvent{last})
	stop := e.followHeld(t)
	defer stop()
	if u := unheard(); u != "" {
		t.Fatalf("hearing again, whole, without a new scan: %q", u)
	}
}

// A file of another version is not believed (review N4): the node has
// never followed the events.
func TestAFileOfAnotherVersionIsNotBelieved(t *testing.T) {
	e := leftCase(t)
	at := e.clock.Add(-time.Hour)
	b := `{"since":"` + at.Format(time.RFC3339Nano) + `","touched":{"left000000000001":"` + e.clock.Format(time.RFC3339Nano) + `"}}`
	if err := os.WriteFile(filepath.Join(e.m.opts.StateDir, leftTouchFile), []byte(b), 0o600); err != nil {
		t.Fatal(err)
	}
	e.m.lc.mu.Lock()
	e.m.lc.touched, e.m.lc.touchLoaded = nil, false
	e.m.lc.mu.Unlock()
	e.m.loadTouches()
	if !e.m.touchedAt("left000000000001").IsZero() {
		t.Fatal("a touch of a file without version 1 was taken")
	}
	if removed, why := e.gapTrim(t, "unversioned file"); removed || !strings.Contains(why, "since before it first followed the engine's events") {
		t.Fatalf("unversioned file: removed %v, %q", removed, why)
	}
}

// A use is stamped no earlier than the node read it (review F2): an engine
// clock that lags (a Mac's VM after a sleep) stamps a use after the
// creator's end as before it.
func TestAUseIsStampedNoEarlierThanItIsRead(t *testing.T) {
	e := leftCase(t)
	now := e.clock
	end := now.Add(-4 * day) // j-left's end
	e.clock = end.Add(time.Minute)
	e.m.noteEvent(engineEvent("container", "start", "left000000000001", end.Add(-10*time.Minute), map[string]string{createdByLabel: "j-left"}), e.clock)
	e.clock = now
	if removed, why := e.gapTrim(t, "a lagging engine clock"); removed || !strings.HasPrefix(why, "used 1m0s after its creator ended") {
		t.Fatalf("lagging clock: removed %v, %q", removed, why)
	}
}
