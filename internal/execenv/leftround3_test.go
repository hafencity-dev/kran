package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The closing round of the review of 2936c63 (G1, G2, N5, N8): cases for
// what the code already did and nothing held, and for the words. Fake clock
// and channels only.

// The saver never writes on the reader's path (review R2): a stream of 200
// events makes no write; the saver's own call does.
func TestTheSaverNeverWritesOnTheReadersPath(t *testing.T) {
	e := leftCase(t)
	writes := 0
	e.m.lc.mu.Lock()
	e.m.lc.onSave = func() { writes++ }
	e.m.lc.mu.Unlock()
	var evs []dockerEvent
	for i := 0; i < 200; i++ {
		evs = append(evs, engineEvent("container", "start", "zz-many", e.clock.Add(time.Duration(i)*time.Millisecond), map[string]string{"name": "z"}))
	}
	e.cut(t, evs...)
	if writes != 0 {
		t.Fatalf("the reader wrote the record %d times", writes)
	}
	e.m.saveTouches(true)
	if writes != 1 {
		t.Fatalf("the saver's own call: %d writes, want 1", writes)
	}
}

// The saver holds no lock across its write (review R2b): at the write the
// lock the reader takes per event is free.
func TestTheSaverHoldsNoLockAcrossItsWrite(t *testing.T) {
	e := leftCase(t)
	free, called := false, false
	e.m.lc.mu.Lock()
	e.m.lc.onSave = func() {
		called = true
		if e.m.lc.mu.TryLock() {
			free = true
			e.m.lc.mu.Unlock()
		}
	}
	e.m.lc.mu.Unlock()
	e.m.noteEvent(engineEvent("container", "start", "zz-one", e.clock, map[string]string{"name": "z"}), e.clock)
	e.m.saveTouches(true)
	if !called || !free {
		t.Fatalf("at the write: called %v, the reader's lock free %v", called, free)
	}
}

// A pending exec is settled both ways once its container's command is
// known, each at the time the node read it (review R6, F2): the engine's
// own check is dropped; a real exec counts, from its read time, also when
// the engine's clock put it before the creator's end.
func TestAPendingExecIsSettledBothWaysAtItsReadTime(t *testing.T) {
	e := leftCase(t)
	const checked = "stop000000000001" // ooha-gate-createbuckets-1, j-stopped
	e.eng.mu.Lock()
	e.eng.ctrs[checked].health = []string{"CMD-SHELL", "pg_isready -U postgres"}
	e.eng.mu.Unlock()
	now := e.clock
	end := now.Add(-4 * day)
	read := end.Add(time.Minute)
	e.clock = read
	by := map[string]string{createdByLabel: "j-stopped"}
	e.m.noteEvent(engineEvent("container", "exec_create: /bin/sh -c pg_isready -U postgres", checked, end.Add(-10*time.Minute), by), read)
	e.m.noteEvent(engineEvent("container", "exec_create: psql -c select 1", checked, end.Add(-10*time.Minute), by), read)
	e.clock = now
	dk, _ := e.m.docker()
	e.m.learnHealth(context.Background(), dk.api, checked)
	if got := e.m.touchedAt(checked); !got.Equal(read) {
		t.Fatalf("the real exec counts from %v, want its read time %v", got, read)
	}
	if !e.m.pendingAfter(checked, time.Time{}).IsZero() {
		t.Fatal("still pending once settled")
	}
	if c := byName(e.m.TrimLeft(context.Background(), 0, true))["ooha-gate-createbuckets-1"]; c.Removed || !strings.HasPrefix(c.Why, "used 1m0s after its creator ended") {
		t.Fatalf("%+v", c)
	}
}

// Pending execs survive a daemon restart (review R7, R8): saved with the
// record, read back, and settled after it; a real exec still pending at the
// restart counts.
func TestPendingExecsSurviveARestart(t *testing.T) {
	e := leftCase(t)
	const id = "left000000000001" // ooha-api-test-db-test-1, j-left, no health check
	now := e.clock
	end := now.Add(-4 * day)
	read := end.Add(time.Minute)
	e.m.noteEvent(engineEvent("container", "exec_create: psql -c select 1", id, end.Add(-10*time.Minute), map[string]string{createdByLabel: "j-left"}), read)
	e.m.saveTouches(true)
	e.restart()
	if got := e.m.pendingAfter(id, end); !got.Equal(read) {
		t.Fatalf("after the restart the pending exec is at %v, want %v", got, read)
	}
	if removed, why := e.gapTrim(t, "pending after a restart"); removed || !strings.Contains(why, "not yet told from its health check") {
		t.Fatalf("removed %v, %q", removed, why)
	}
	dk, _ := e.m.docker()
	e.m.learnHealth(context.Background(), dk.api, id)
	if got := e.m.touchedAt(id); !got.Equal(read) {
		t.Fatalf("settled after the restart at %v, want %v", got, read)
	}
}

// The words while a gap is open say what is true (review N5): not
// following, or following with no event heard yet since the last
// (re)follow; in the trim and in the node's status.
func TestTheOpenGapSaysWhatIsTrue(t *testing.T) {
	e := leftCase(t)
	last := engineEvent("container", "start", "zz-other-one", e.clock.Add(-time.Minute), map[string]string{"name": "x"})
	t1 := e.clock.Add(time.Hour)
	e.clock = t1
	e.cut(t, last)
	e.m.readLeftContainers(context.Background())
	status := func() string {
		for _, l := range e.m.leftStatus() {
			if l.Name == gapLeft {
				return l.Unheard
			}
		}
		return ""
	}
	notFollowing := "kept: kran is not following the engine's events now (it may have missed them since " + stampOf(t1) + "): nothing is removable until it follows them again and hears a first event"
	if _, why := e.gapTrim(t, "cut"); !strings.HasPrefix(why, notFollowing) || !strings.HasPrefix(status(), notFollowing) {
		t.Fatalf("cut: trim %q, status %q", why, status())
	}
	// It follows again; the engine answers and says nothing.
	t2 := t1.Add(5 * time.Minute)
	e.clock = t2
	e.engineHas(nil)
	e.eng.mu.Lock()
	e.eng.hold = true
	e.eng.mu.Unlock()
	followed := make(chan struct{})
	e.m.lc.mu.Lock()
	e.m.lc.onFollow = func() { close(followed) }
	e.m.lc.mu.Unlock()
	dk, _ := e.m.docker()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.m.followEvents(ctx, dk.api) }()
	<-followed
	quiet := "kept: no event heard yet since the last (re)follow at " + stampOf(t2) + ": nothing is removable until the first one (kran may have missed the engine's events since " + stampOf(t1) + ")"
	if _, why := e.gapTrim(t, "quiet engine"); !strings.HasPrefix(why, quiet) || !strings.HasPrefix(status(), quiet) {
		t.Fatalf("quiet engine: trim %q, status %q", why, status())
	}
	cancel()
	<-done
	e.m.lc.mu.Lock()
	e.m.lc.onFollow = nil
	e.m.lc.mu.Unlock()
	if !strings.HasPrefix(status(), "kept: kran is not following the engine's events now") {
		t.Fatalf("after the stream ended: %q", status())
	}
}

// The record's version is 2 (review N8): a file of version 1, written by a
// build before since_id, since_action and pending, reads as "never
// followed", as does one without a version.
func TestARecordOfAnEarlierVersionReadsAsNeverFollowed(t *testing.T) {
	for _, version := range []string{`"version":1,`, ``} {
		e := leftCase(t)
		at := e.clock.Add(-time.Hour)
		b := `{` + version + `"since":"` + at.Format(time.RFC3339Nano) + `","touched":{"left000000000001":"` + e.clock.Format(time.RFC3339Nano) + `"}}`
		if err := os.WriteFile(filepath.Join(e.m.opts.StateDir, leftTouchFile), []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
		e.m.lc.mu.Lock()
		e.m.lc.touched, e.m.lc.touchLoaded = nil, false
		e.m.lc.mu.Unlock()
		e.m.loadTouches()
		if !e.m.touchedAt("left000000000001").IsZero() {
			t.Fatalf("%q: a touch of the older file was taken", version)
		}
		if removed, why := e.gapTrim(t, version); removed || !strings.Contains(why, "since before it first followed the engine's events") {
			t.Fatalf("%q: removed %v, %q", version, removed, why)
		}
	}
	e := leftCase(t)
	e.m.noteEvent(engineEvent("container", "start", "zz-one", e.clock, map[string]string{"name": "z"}), e.clock)
	e.m.saveTouches(true)
	b, _ := os.ReadFile(filepath.Join(e.m.opts.StateDir, leftTouchFile))
	if !strings.Contains(string(b), `"version":2`) {
		t.Fatalf("the record is written as %s", b)
	}
}

// The 10-minute scan keeps a use it did not list a container for when the
// use came at or after the list's start (review G2): that container may
// have been made after the list was read. A use before it, of a container
// the list no longer shows, goes.
func TestAScanKeepsAUseOfAContainerItDidNotList(t *testing.T) {
	e := leftCase(t)
	const made, gone = "made-during-scan", "gone-before-it"
	e.m.lc.mu.Lock()
	e.m.touchLocked(made, e.clock)
	e.m.touchLocked(gone, e.clock.Add(-time.Hour))
	e.m.lc.pending = map[string]map[string]time.Time{made: {"psql": e.clock}, gone: {"psql": e.clock.Add(-time.Hour)}}
	e.m.lc.mu.Unlock()
	e.m.readLeftContainers(context.Background()) // the list starts at e.clock
	if e.m.touchedAt(made).IsZero() || e.m.pendingAfter(made, time.Time{}).IsZero() {
		t.Fatal("a use at the list's start of a container it did not show was dropped")
	}
	if !e.m.touchedAt(gone).IsZero() || !e.m.pendingAfter(gone, time.Time{}).IsZero() {
		t.Fatal("a use before the list of a container it does not show was kept")
	}
}

// The reader's lock is free while the learner waits on the engine (review
// R1), and the reader drains its stream meanwhile.
func TestTheReadersLockIsFreeWhileTheLearnerWaitsOnTheEngine(t *testing.T) {
	e := leftCase(t)
	const id = "left000000000001"
	gate := make(chan struct{})
	e.eng.mu.Lock()
	e.eng.gate = map[string]chan struct{}{id: gate}
	e.eng.arrived = make(chan string, 1)
	e.eng.mu.Unlock()
	learned := make(chan string, 1)
	e.m.lc.mu.Lock()
	e.m.lc.onLearned = func(id string) { learned <- id }
	e.m.askHealthLocked(id, e.clock)
	e.m.lc.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { e.m.healthLearner(ctx); close(stopped) }()
	defer func() { cancel(); <-stopped }()
	<-e.eng.arrived // the learner is inside the engine call
	if !e.m.lc.mu.TryLock() {
		close(gate)
		<-learned
		t.Fatal("the learner holds the reader's lock while it waits on the engine")
	}
	e.m.lc.mu.Unlock()
	var evs []dockerEvent
	for i := 0; i < 100; i++ {
		evs = append(evs, engineEvent("container", "exec_create: psql -c select 1", id, e.clock.Add(time.Duration(i)*time.Millisecond), map[string]string{createdByLabel: "j-left"}))
	}
	e.cut(t, evs...)
	if got := e.lastRead(); got.TimeNano != evs[len(evs)-1].TimeNano {
		t.Fatalf("the reader did not drain its stream while the learner waited: last read %v", got.Time())
	}
	close(gate)
	if got := <-learned; got != id {
		t.Fatalf("learned %s", got)
	}
}

// An ask never blocks the reader when the learner's queue is full (review
// R3): the exec is kept pending, the ask is dropped, the next event or scan
// asks again.
func TestTheAskNeverBlocksOnAFullQueue(t *testing.T) {
	e := leftCase(t)
	q := e.m.learnQueue()
	for len(q) < cap(q) {
		q <- "filler"
	}
	const id = "left000000000001"
	e.m.noteEvent(engineEvent("container", "exec_create: psql -c select 1", id, e.clock, map[string]string{createdByLabel: "j-left"}), e.clock)
	if e.m.pendingAfter(id, time.Time{}).IsZero() {
		t.Fatal("the exec was not kept")
	}
	e.m.lc.mu.Lock()
	asked := e.m.lc.asked[id]
	e.m.lc.mu.Unlock()
	if asked || len(q) != cap(q) {
		t.Fatalf("asked %v, queue %d/%d", asked, len(q), cap(q))
	}
}
