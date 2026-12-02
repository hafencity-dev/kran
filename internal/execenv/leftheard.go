package execenv

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// When the node was not listening (SPEC §6.8, "containers jobs leave
// behind"): `kran trim --left-containers` removes a container only when the
// node KNOWS nothing used it since its creator ended, and it knows only
// what it heard. Every span in which it did not follow the engine's events
// is kept as a gap: the daemon not running (from the last event it saved),
// the stream cut (from the cut), a node that never followed them (from an
// unknown time). A gap ends when the node follows again, unless the engine
// proves it missed nothing: its event buffer still holds the last event the
// node read, so the replay from there is whole. The engine keeps only a
// bounded buffer (292 events, 9.4 s on a busy host on 2026-12-02), so a
// re-follow is never assumed whole: it is asked.
//
// A container whose creator ended before the end of the last gap is kept
// until the node has heard it unused for the whole --older-than after that
// gap's end: the watch starts again there.

// leftGapsKept bounds the gaps kept (only the last decides; the others say
// what happened).
const leftGapsKept = 8

// listenGap is a span in which the node did not follow the engine's events.
// From zero: not known (the node had never followed them).
type listenGap struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// heard marks the node as following the events from at, after a
// subscription; whole: the engine proved the replay from the last event read
// complete, so the span before is no gap.
func (m *manager) heard(at time.Time, whole bool) {
	m.lc.mu.Lock()
	if !m.lc.listening {
		if !whole {
			m.lc.gaps = append(m.lc.gaps, listenGap{From: m.lc.deafFrom, To: at})
			if n := len(m.lc.gaps); n > leftGapsKept {
				m.lc.gaps = append([]listenGap(nil), m.lc.gaps[n-leftGapsKept:]...)
			}
		}
		m.lc.listening, m.lc.deafFrom, m.lc.touchDirty = true, time.Time{}, true
	}
	hook := m.lc.onHeard
	m.lc.mu.Unlock()
	if hook != nil {
		hook()
	}
}

// deaf marks the node as no longer following the events from at.
func (m *manager) deaf(at time.Time) {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	if m.lc.listening {
		m.lc.listening, m.lc.deafFrom, m.lc.touchDirty = false, at, true
	}
}

// bufferHolds asks the engine whether its event buffer still holds an event
// at exactly since (the last one the node read): the events from since to
// until, with until a microsecond later, come from the buffer alone and the
// answer ends at once (verified on Docker 29.2.1: `since` is inclusive to
// the nanosecond; a since one nanosecond later answers nothing). Anything
// else, a failed or slow read included, is "not known": a gap.
func (m *manager) bufferHolds(ctx context.Context, api *dockerAPI, since time.Time, filters string) bool {
	if since.IsZero() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, leftReadMax)
	defer cancel()
	until := since.Add(time.Microsecond)
	path := fmt.Sprintf("/events?since=%s&until=%s&filters=%s", eventTime(since), eventTime(until), url.QueryEscape(filters))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return false
	}
	hc := &http.Client{Transport: api.hc.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return false
	}
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var ev dockerEvent
		if err := dec.Decode(&ev); err != nil {
			return false
		}
		if ev.TimeNano == since.UnixNano() {
			return true
		}
	}
}

// eventTime is t as the engine's since and until take it.
func eventTime(t time.Time) string {
	return fmt.Sprintf("%d.%09d", t.Unix(), t.Nanosecond())
}

// unheardLocked is the last span in which the node did not follow the events and
// that ended after ended: the open one (To = now) while it does not follow
// them, else the last gap. ok false: the node heard all of it.
func (m *manager) unheardLocked(ended, now time.Time) (g listenGap, open, ok bool) {
	if !m.lc.listening {
		return listenGap{From: m.lc.deafFrom, To: now}, true, true
	}
	if n := len(m.lc.gaps); n > 0 && m.lc.gaps[n-1].To.After(ended) {
		return m.lc.gaps[n-1], false, true
	}
	return listenGap{}, false, false
}

// unheardWhyLocked is why a container whose creator ended at ended is kept for a
// span the node did not hear, with olderThan the time it must be heard
// unused after that span; "" when nothing keeps it so. m.lc.mu held.
func (m *manager) unheardWhyLocked(ended, now time.Time, olderThan time.Duration) string {
	g, open, ok := m.unheardLocked(ended, now)
	if !ok || !open && now.Sub(g.To) > olderThan {
		return ""
	}
	return proto.UnheardWords(g.From, g.To, open, olderThan)
}

func (m *manager) unheardWhy(ended, now time.Time, olderThan time.Duration) string {
	m.lc.mu.Lock()
	defer m.lc.mu.Unlock()
	return m.unheardWhyLocked(ended, now, olderThan)
}
