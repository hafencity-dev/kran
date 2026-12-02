package execenv

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"
)

// When a container a job created was last used (SPEC §6.8, "containers
// jobs leave behind"): the node follows the engine's event stream and keeps,
// per container, the last time something started, attached to, exec'd into
// or connected a network to it. `kran trim --left-containers` keeps a
// container used after its creator ended. The job's Docker proxy sees the
// same calls but runs inside the job's container, with no way back to the
// daemon; the engine's events also show the calls made around the proxy
// (the host's docker CLI, another job's socket). What stays invisible: use
// over a published port or a network by its address. A span the node did
// not follow the events is a gap and never taken for no use (leftheard.go);
// health commands are learned beside the reader (leftlearn.go).

// leftTouchSaveEvery: how often the record is written when it changed.
const leftTouchSaveEvery = time.Minute

// leftTouchFile keeps the record across a daemon restart.
const leftTouchFile = "left-touched.json"

// leftTouchVersion marks the file's form; an older kran (before this file)
// never reads it. 2 since the file carries since_id, since_action and
// pending (review N8): a build that wrote version 1 had none of them, and a
// file of any other version reads as "never followed".
const leftTouchVersion = 2

type savedTouches struct {
	Version int       `json:"version"`
	Since   time.Time `json:"since"` // the last event read
	// SinceID and SinceAction name that event: a re-follow is whole only
	// when the engine replays exactly it first (followEvents).
	SinceID     string               `json:"since_id,omitempty"`
	SinceAction string               `json:"since_action,omitempty"`
	Touched     map[string]time.Time `json:"touched"`
	// Pending: execs not yet told from the engine's own health check, by
	// container and command (leftlearn.go); each counts as a use.
	Pending map[string]map[string]time.Time `json:"pending,omitempty"`
	// Gaps: the spans the node did not follow the events (leftheard.go);
	// DeafFrom: set when it was not following them at the save.
	Gaps     []listenGap `json:"gaps,omitempty"`
	DeafFrom *time.Time  `json:"deaf_from,omitempty"`
}

type dockerEvent struct {
	Type   string `json:"Type"`
	Action string `json:"Action"`
	Actor  struct {
		ID         string            `json:"ID"`
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
	TimeNano int64 `json:"timeNano"`
}

// touchedAt is when something last used container id after the node began
// to follow the events (zero: nothing seen).
func (m *manager) touchedAt(id string) time.Time {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	return m.lc.touched[id]
}

// loadTouches reads the record once.
func (m *manager) loadTouches() {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	if m.lc.touchLoaded {
		return
	}
	m.lc.touchLoaded = true
	var s savedTouches
	if err := readJSON(filepath.Join(m.opts.StateDir, leftTouchFile), &s); err == nil && s.Version == leftTouchVersion {
		m.lc.touched, m.lc.eventsAt, m.lc.gaps, m.lc.pending = s.Touched, s.Since, s.Gaps, s.Pending
		m.lc.lastID, m.lc.lastAction = s.SinceID, s.SinceAction
	} else {
		// No file, one that cannot be read, or one of another version
		// (review N4): the node has never followed the events.
		s = savedTouches{}
	}
	if m.lc.touched == nil {
		m.lc.touched = map[string]time.Time{}
	}
	// Read once, at the start: the node does not follow the events now. It
	// stopped hearing them at the cut it saved, else at the last event it
	// saved (zero: never, a time not known).
	m.lc.listening, m.lc.deafFrom = false, m.lc.eventsAt
	if s.DeafFrom != nil {
		m.lc.deafFrom = *s.DeafFrom
	}
}

// saveTouches writes the record when it changed, at most every
// leftTouchSaveEvery (always with force).
func (m *manager) saveTouches(force bool) {
	m.lc.mu.Lock()
	if !m.lc.touchDirty || !force && time.Since(m.lc.touchSaved) < leftTouchSaveEvery {
		m.lc.mu.Unlock()
		return
	}
	s := savedTouches{Version: leftTouchVersion, Since: m.lc.eventsAt, SinceID: m.lc.lastID, SinceAction: m.lc.lastAction,
		Touched: make(map[string]time.Time, len(m.lc.touched)), Gaps: append([]listenGap(nil), m.lc.gaps...)}
	for id, t := range m.lc.touched {
		s.Touched[id] = t
	}
	for id, execs := range m.lc.pending {
		if s.Pending == nil {
			s.Pending = map[string]map[string]time.Time{}
		}
		s.Pending[id] = make(map[string]time.Time, len(execs))
		for c, t := range execs {
			s.Pending[id][c] = t
		}
	}
	if !m.lc.listening {
		from := m.lc.deafFrom
		s.DeafFrom = &from
	}
	m.lc.touchDirty, m.lc.touchSaved = false, time.Now()
	hook := m.lc.onSave
	m.lc.mu.Unlock()
	if hook != nil {
		hook() // tests: at the write, with nothing held
	}
	if err := writeJSONAtomic(filepath.Join(m.opts.StateDir, leftTouchFile), s); err != nil {
		m.logf("cannot save %s: %v", leftTouchFile, err)
	}
}

// touchLoop follows the engine's events until ctx ends, again after a
// break (5 s, doubling to a minute). Beside it run the health-command
// learner and the saver: the reader itself only reads and records.
func (m *manager) touchLoop(ctx context.Context) {
	m.loadTouches()
	go m.healthLearner(ctx)
	go func() {
		t := time.NewTicker(leftTouchSaveEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.saveTouches(false)
			}
		}
	}()
	wait := 5 * time.Second
	for ctx.Err() == nil {
		if dk, _ := m.docker(); dk != nil && dk.api != nil {
			if err := m.followEvents(ctx, dk.api); err == nil {
				wait = 5 * time.Second
			}
		}
		m.saveTouches(true)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, time.Minute)
	}
}

// followEvents reads one stream of the engine's events, from the last one
// read, until it ends. The reader never waits on the engine (review B1):
// per event it decodes and records under a leaf lock, nothing else; the
// health commands are learned beside it (leftlearn.go), the record saved
// beside it (touchLoop).
//
// Whether the node heard everything since the last event read is decided
// by the stream itself, at its first event (review F1, F3): the engine
// writes 200 before it subscribes, so only an event proves the subscription
// stands; and it replays the newest run of its buffer not older than since
// (daemon/events/events.go loadBufferedEvents: it stops at the first older
// event), under the same lock as the subscription. So the replay is whole
// exactly when its first event is the last event read, same time, ID and
// action: an event dropped from the buffer, or an engine clock that stepped
// back (its newer events carry older times, and the replay stops at them),
// gives another first event, and the span is a gap. Until the first event
// the node is not listening.
func (m *manager) followEvents(ctx context.Context, api *dockerAPI) error {
	m.loadTouches()
	m.lc.mu.Lock()
	since, lastID, lastAction := m.lc.eventsAt, m.lc.lastID, m.lc.lastAction
	m.lc.mu.Unlock()
	last := since // the last event read; zero when none was
	if since.IsZero() {
		since = m.now()
	}
	f, _ := json.Marshal(map[string][]string{"type": {"container", "network"}})
	path := fmt.Sprintf("/events?since=%s&filters=%s", eventTime(since), url.QueryEscape(string(f)))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: api.hc.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("docker api /events: HTTP %d", resp.StatusCode)
	}
	// Subscribed as far as the engine says; only the first event proves it
	// (below). The time is for the words while no event came (review N5).
	m.lc.mu.Lock()
	m.lc.subscribed, m.lc.followAt = true, m.now()
	follow := m.lc.onFollow
	m.lc.mu.Unlock()
	if follow != nil {
		follow()
	}
	defer func() {
		m.lc.mu.Lock()
		m.lc.subscribed = false
		m.lc.mu.Unlock()
	}()
	defer func() { m.deaf(m.now()) }() // no-op while it never heard
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	first := true
	for {
		var ev dockerEvent
		if err := dec.Decode(&ev); err != nil {
			return nil // the stream ended (the engine went, or ctx)
		}
		recv := m.now()
		if first {
			first = false
			whole := !last.IsZero() && ev.TimeNano == last.UnixNano() && ev.Actor.ID == lastID && ev.Action == lastAction
			m.heard(recv, whole)
		}
		m.noteEvent(ev, recv)
	}
}

// noteEvent keeps what an event says of a container's use; recv is when
// the node read it. A use is stamped with the later of the event's time and
// recv (review F2): the engine's clock (a Mac's VM after a sleep) may lag
// the node's, against which the creator's end is measured, and the node
// never reads an event before it happened. No engine call: an exec whose
// container's health command is not known yet is kept pending, and the
// container asked for (leftlearn.go).
func (m *manager) noteEvent(ev dockerEvent, recv time.Time) {
	at := time.Unix(0, ev.TimeNano)
	use := at
	if recv.After(use) {
		use = recv
	}
	id, ask := "", ""
	exec, execCmd := false, ""
	switch ev.Type {
	case "container":
		if ev.Actor.Attributes[createdByLabel] == "" {
			break // only containers jobs created through the proxy
		}
		action, cmd, _ := strings.Cut(ev.Action, ": ")
		switch action {
		case "create":
			ask = ev.Actor.ID // learn its health command before its first check
		case "start", "restart", "unpause", "attach":
			id, ask = ev.Actor.ID, ev.Actor.ID
		case "exec_create":
			exec, execCmd = true, cmd
		}
	case "network":
		if ev.Action == "connect" {
			id = ev.Actor.Attributes["container"]
		}
	}
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	// The last event read is the one a re-follow must find first; it is the
	// last one received, not the latest time (a clock that stepped back).
	m.lc.eventsAt, m.lc.lastID, m.lc.lastAction, m.lc.touchDirty = at, ev.Actor.ID, ev.Action, true
	if id != "" {
		m.touchLocked(id, use)
	}
	if exec {
		cid := ev.Actor.ID
		h, known := m.lc.health[cid]
		switch {
		case known && h != "" && execCmd == h:
			// The engine's own health check: not a use.
		case known:
			m.touchLocked(cid, use)
		default:
			if m.lc.pending == nil {
				m.lc.pending = map[string]map[string]time.Time{}
			}
			if m.lc.pending[cid] == nil {
				m.lc.pending[cid] = map[string]time.Time{}
			}
			if use.After(m.lc.pending[cid][execCmd]) {
				m.lc.pending[cid][execCmd] = use
			}
			ask = cid
		}
	}
	if ask != "" {
		m.askHealthLocked(ask, recv)
	}
}

// touchLocked keeps at as container id's last use if it is later. m.lc.mu held.
func (m *manager) touchLocked(id string, at time.Time) {
	if at.After(m.lc.touched[id]) {
		if m.lc.touched == nil {
			m.lc.touched = map[string]time.Time{}
		}
		m.lc.touched[id], m.lc.touchDirty = at, true
	}
}

// healthExecWords is the command of a health check as the engine names its
// exec in the event ("exec_create: <this>"): it runs the check as an exec
// whose entrypoint is the first word and whose arguments are the rest, and
// names it entrypoint + " " + the arguments joined by spaces, so a check of
// one word ends in a space. CMD-SHELL runs the check in the container's own
// Shell (Config.Shell, the image's SHELL; /bin/sh -c when none). All the
// forms are read from a real engine (testdata/health-exec-events.tsv). ""
// for no check (none, NONE, or a form kran does not know).
func healthExecWords(test, shell []string) string {
	if len(test) < 2 {
		return ""
	}
	var argv []string
	switch test[0] {
	case "CMD":
		argv = test[1:]
	case "CMD-SHELL":
		if len(shell) == 0 {
			shell = []string{"/bin/sh", "-c"}
		}
		argv = append(append([]string(nil), shell...), test[1:]...)
	default:
		return ""
	}
	return argv[0] + " " + strings.Join(argv[1:], " ")
}

// pruneTouches forgets the containers that no longer exist (exists: the
// IDs a full list of job-created containers just showed, listed from since
// on). A touch or pending exec stamped at or after since stays: its
// container may have been made after the list was read (review G2).
func (m *manager) pruneTouches(exists map[string]bool, since time.Time) {
	for id, t := range m.lc.touched {
		if !exists[id] && t.Before(since) {
			delete(m.lc.touched, id)
			m.lc.touchDirty = true
		}
	}
	for id := range m.lc.health {
		if !exists[id] {
			delete(m.lc.health, id)
		}
	}
	for id := range m.lc.healthRetry {
		if !exists[id] {
			delete(m.lc.healthRetry, id)
		}
	}
	for id, execs := range m.lc.pending {
		if !exists[id] && !stampedSince(execs, since) {
			delete(m.lc.pending, id)
			m.lc.touchDirty = true
		}
	}
}

// stampedSince reports whether any of the stamps is at or after since.
func stampedSince(stamps map[string]time.Time, since time.Time) bool {
	for _, t := range stamps {
		if !t.Before(since) {
			return true
		}
	}
	return false
}
