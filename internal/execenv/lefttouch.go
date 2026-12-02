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
// over a published port or a network by its address, and anything while the
// node did not follow the events (before this version, or while its daemon
// was down and the engine no longer had the events).

// leftTouchSaveEvery: how often the record is written when it changed.
const leftTouchSaveEvery = time.Minute

// leftTouchFile keeps the record across a daemon restart.
const leftTouchFile = "left-touched.json"

// leftTouchVersion marks the file's form; an older kran (before this file)
// never reads it.
const leftTouchVersion = 1

type savedTouches struct {
	Version int                  `json:"version"`
	Since   time.Time            `json:"since"` // the last event read
	Touched map[string]time.Time `json:"touched"`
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
	if err := readJSON(filepath.Join(m.opts.StateDir, leftTouchFile), &s); err == nil {
		m.lc.touched, m.lc.eventsAt, m.lc.gaps = s.Touched, s.Since, s.Gaps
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
	s := savedTouches{Version: leftTouchVersion, Since: m.lc.eventsAt, Touched: make(map[string]time.Time, len(m.lc.touched)),
		Gaps: append([]listenGap(nil), m.lc.gaps...)}
	for id, t := range m.lc.touched {
		s.Touched[id] = t
	}
	if !m.lc.listening {
		from := m.lc.deafFrom
		s.DeafFrom = &from
	}
	m.lc.touchDirty, m.lc.touchSaved = false, time.Now()
	m.lc.mu.Unlock()
	if err := writeJSONAtomic(filepath.Join(m.opts.StateDir, leftTouchFile), s); err != nil {
		m.logf("cannot save %s: %v", leftTouchFile, err)
	}
}

// touchLoop follows the engine's events until ctx ends, again after a
// break (5 s, doubling to a minute).
func (m *manager) touchLoop(ctx context.Context) {
	m.loadTouches()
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
// read (the engine still has a recent part of them), until it ends.
func (m *manager) followEvents(ctx context.Context, api *dockerAPI) error {
	m.loadTouches()
	m.lc.mu.Lock()
	since := m.lc.eventsAt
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
	// Subscribed: from now on every event reaches this stream. What came
	// between the last event read and now is in it only if the engine's
	// buffer still holds that event; else that span is a gap.
	m.heard(m.now(), m.bufferHolds(ctx, api, last, string(f)))
	defer func() { m.deaf(m.now()) }()
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var ev dockerEvent
		if err := dec.Decode(&ev); err != nil {
			return nil // the stream ended (the engine went, or ctx)
		}
		m.noteEvent(ctx, api, ev)
		m.saveTouches(false)
	}
}

// noteEvent keeps what an event says of a container's use.
func (m *manager) noteEvent(ctx context.Context, api *dockerAPI, ev dockerEvent) {
	at := time.Unix(0, ev.TimeNano)
	id := ""
	switch ev.Type {
	case "container":
		if ev.Actor.Attributes[createdByLabel] == "" {
			break // only containers jobs created through the proxy
		}
		action, cmd, _ := strings.Cut(ev.Action, ": ")
		switch action {
		case "start", "restart", "unpause", "attach":
			id = ev.Actor.ID
		case "exec_create":
			// The engine runs a health check as an exec too: not a use.
			if cmd != "" && cmd == m.healthCmd(ctx, api, ev.Actor.ID) {
				break
			}
			id = ev.Actor.ID
		}
	case "network":
		if ev.Action == "connect" {
			id = ev.Actor.Attributes["container"]
		}
	}
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	if at.After(m.lc.eventsAt) {
		m.lc.eventsAt, m.lc.touchDirty = at, true
	}
	if id != "" && at.After(m.lc.touched[id]) {
		m.lc.touched[id], m.lc.touchDirty = at, true
	}
}

// healthCmd is the command line the engine runs for a container's health
// check, as its exec events name it ("" for none), read once per container.
func (m *manager) healthCmd(ctx context.Context, api *dockerAPI, id string) string {
	m.lc.mu.Lock()
	if c, ok := m.lc.health[id]; ok {
		m.lc.mu.Unlock()
		return c
	}
	m.lc.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, leftReadMax)
	defer cancel()
	var in struct {
		Config struct {
			Healthcheck *struct {
				Test []string `json:"Test"`
			} `json:"Healthcheck"`
			Shell []string `json:"Shell"`
		} `json:"Config"`
	}
	if err := api.get(rctx, "/containers/"+url.PathEscape(id)+"/json", &in); err != nil {
		return "\x00" // unknown: an exec counts as a use
	}
	cmd := ""
	if h := in.Config.Healthcheck; h != nil {
		cmd = healthExecWords(h.Test, in.Config.Shell)
	}
	m.lc.mu.Lock()
	if m.lc.health == nil {
		m.lc.health = map[string]string{}
	}
	m.lc.health[id] = cmd
	m.lc.mu.Unlock()
	return cmd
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
// IDs a full list of job-created containers just showed).
func (m *manager) pruneTouches(exists map[string]bool) {
	for id := range m.lc.touched {
		if !exists[id] {
			delete(m.lc.touched, id)
			m.lc.touchDirty = true
		}
	}
	for id := range m.lc.health {
		if !exists[id] {
			delete(m.lc.health, id)
		}
	}
}
