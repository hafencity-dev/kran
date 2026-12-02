package execenv

import (
	"context"
	"net/url"
	"time"
)

// Learning a container's health-check command, off the event reader (SPEC
// §6.8; review of 1c4dd99, B1). The engine drops events for a subscriber
// that has 1024 queued and does not read for 100 ms, without a word
// (daemon/events/events.go: pubsub.NewPublisher(100*time.Millisecond, 1024)).
// So the reader never waits on the engine: it only decodes and records. An
// exec_create of a container whose health command is not known yet is kept
// as a pending exec, which the trim counts as a use, and the container is
// asked for here: one lookup per container, a failed one remembered and
// tried again at most every leftHealthRetry, never per event. Once the
// command is known, each pending exec is a use (another command) or the
// engine's own check (dropped).

const (
	// leftHealthRetry: how soon a failed lookup may run again.
	leftHealthRetry = time.Minute
	// leftLearnQueue bounds the queue of lookups; when full, the ask is
	// not taken and the next event or scan asks again.
	leftLearnQueue = 256
)

// askHealth queues a lookup of container id's health command unless it is
// known, queued, or failed less than leftHealthRetry ago. Never blocks.
// m.lc.mu held.
func (m *manager) askHealthLocked(id string, now time.Time) {
	if id == "" {
		return
	}
	if _, ok := m.lc.health[id]; ok {
		return
	}
	if m.lc.asked[id] {
		return
	}
	if t, ok := m.lc.healthRetry[id]; ok && now.Before(t) {
		return
	}
	if m.lc.learnQ == nil {
		m.lc.learnQ = make(chan string, leftLearnQueue)
	}
	select {
	case m.lc.learnQ <- id:
		if m.lc.asked == nil {
			m.lc.asked = map[string]bool{}
		}
		m.lc.asked[id] = true
	default:
	}
}

// learnQueue is the queue the learner reads.
func (m *manager) learnQueue() chan string {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	if m.lc.learnQ == nil {
		m.lc.learnQ = make(chan string, leftLearnQueue)
	}
	return m.lc.learnQ
}

// healthLearner looks up the queued containers one at a time until ctx ends.
func (m *manager) healthLearner(ctx context.Context) {
	q := m.learnQueue()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-q:
			if dk, _ := m.docker(); dk != nil && dk.api != nil {
				m.learnHealth(ctx, dk.api, id)
			} else {
				m.learnFailed(id)
			}
		}
	}
}

// learnHealth reads container id's health command (bounded), keeps it and
// settles the container's pending execs; a failed read is remembered.
func (m *manager) learnHealth(ctx context.Context, api *dockerAPI, id string) {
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
	err := api.get(rctx, "/containers/"+url.PathEscape(id)+"/json", &in)
	if err != nil {
		if isNotFound(err) {
			// Gone: its pending execs go with it (the next list prunes the rest).
			m.lc.mu.Lock()
			delete(m.lc.asked, id)
			delete(m.lc.pending, id)
			m.lc.touchDirty = true
			hook := m.lc.onLearned
			m.lc.mu.Unlock()
			if hook != nil {
				hook(id)
			}
			return
		}
		m.learnFailed(id)
		return
	}
	cmd := ""
	if h := in.Config.Healthcheck; h != nil {
		cmd = healthExecWords(h.Test, in.Config.Shell)
	}
	m.lc.mu.Lock()
	delete(m.lc.asked, id)
	delete(m.lc.healthRetry, id)
	if m.lc.health == nil {
		m.lc.health = map[string]string{}
	}
	m.lc.health[id] = cmd
	for exec, at := range m.lc.pending[id] {
		if cmd == "" || exec != cmd {
			m.touchLocked(id, at)
		}
	}
	if len(m.lc.pending[id]) > 0 {
		delete(m.lc.pending, id)
		m.lc.touchDirty = true
	}
	hook := m.lc.onLearned
	m.lc.mu.Unlock()
	if hook != nil {
		hook(id)
	}
}

// learnFailed remembers a failed lookup: none again before leftHealthRetry;
// the container's pending execs stay pending (each counts as a use).
func (m *manager) learnFailed(id string) {
	m.lc.mu.Lock()
	delete(m.lc.asked, id)
	if m.lc.healthRetry == nil {
		m.lc.healthRetry = map[string]time.Time{}
	}
	m.lc.healthRetry[id] = m.now().Add(leftHealthRetry)
	hook := m.lc.onLearned
	m.lc.mu.Unlock()
	if hook != nil {
		hook(id)
	}
}

// pendingAfter is the latest exec into container id after t whose command
// is not yet told from the engine's own health check (zero: none).
func (m *manager) pendingAfter(id string, t time.Time) time.Time {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	var last time.Time
	for _, at := range m.lc.pending[id] {
		if at.After(t) && at.After(last) {
			last = at
		}
	}
	return last
}
