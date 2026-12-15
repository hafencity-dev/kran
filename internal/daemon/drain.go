package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/transport"
)

// Draining (pausing) a machine, SPEC §6.9.
//
// A machine drains ITSELF: d.draining, with who asked and when, goes out in
// its status stream, so every machine linked with it sees it draining.
// `kran drain <peer>` typed anywhere asks that peer over the link
// (proto.PeerNodeDrain) to drain itself. A drain held only by this machine
// for a peer (`--here`, or the fallback when the peer cannot be asked) stops
// only this machine's own sends to it.

// drainedBy for a drain that accept.start_drained set.
const drainedByConfig = "config"

// drainAskTimeout bounds one node.drain request to a peer.
const drainAskTimeout = 15 * time.Second

// drainRetryWait bounds the wait for a fresh session before the one retry
// of a drain or resume whose link failed.
const drainRetryWait = 5 * time.Second

type nodeDrainBody struct {
	On bool `json:"on"`
	// For: the machine the asker passes the request on for (mesh.drain,
	// SPEC §6.10); "" when the asker asks for itself.
	For string `json:"for,omitempty"`
}

func decodeBody(req rawPeerRequest, v any) error { return json.Unmarshal(req.Body, v) }

// nodeDrainAnswer is the peer's own drain state after a node.drain.
type nodeDrainAnswer struct {
	Draining  bool      `json:"draining"`
	DrainedBy string    `json:"drained_by,omitempty"`
	DrainedAt time.Time `json:"drained_at,omitempty"`
}

// selfDrainRecord is this node's own drain as kept in the store (kv
// "self_drain"). Its presence means a drain or resume set it, so
// accept.start_drained no longer applies.
type selfDrainRecord struct {
	On bool      `json:"on"`
	By string    `json:"by,omitempty"`
	At time.Time `json:"at,omitempty"`
}

// selfDrain returns this node's own drain: on, who asked, when.
func (m *peerManager) selfDrain() (bool, string, time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.d.draining.Load() {
		return false, "", time.Time{}
	}
	return true, m.selfBy, m.selfAt
}

// setSelfDrained drains or resumes this node for the whole mesh; by is the
// machine that asked. It returns whether the state changed.
func (m *peerManager) setSelfDrained(on bool, by string) bool {
	m.mu.Lock()
	changed := m.d.draining.Load() != on
	m.d.draining.Store(on)
	m.selfSet = true
	if on {
		if changed || m.selfBy == "" {
			m.selfBy, m.selfAt = by, m.d.now()
		}
	} else {
		m.selfBy, m.selfAt = "", time.Time{}
	}
	rec := selfDrainRecord{On: on, By: m.selfBy, At: m.selfAt}
	m.mu.Unlock()
	b, _ := json.Marshal(rec)
	m.d.kvSet("self_drain", string(b))
	m.saveDrained()
	return changed
}

// setDrainedHere holds or lifts this node's own drain of a peer (it sends
// that peer no new jobs). false when name is not a linked peer.
func (m *peerManager) setDrainedHere(name string, on bool) bool {
	p := m.get(name)
	if p == nil {
		return false
	}
	m.mu.Lock()
	if on {
		m.drained[name] = true
	} else {
		delete(m.drained, name)
	}
	m.mu.Unlock()
	m.saveDrained()
	p.push(true)
	return true
}

// saveDrained writes kv "drained": the peers drained from here and, when a
// drain set it, this node itself (the form older versions read).
func (m *peerManager) saveDrained() {
	m.mu.Lock()
	var names []string
	for n := range m.drained {
		names = append(names, n)
	}
	if m.d.draining.Load() && m.selfSet {
		names = append(names, m.d.self)
	}
	m.mu.Unlock()
	sort.Strings(names)
	b, _ := json.Marshal(names)
	m.d.kvSet("drained", string(b))
}

func (m *peerManager) isDrained(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.drained[name]
}

// loadDrains restores the drains at start: this node's own (kv
// "self_drain", or the self entry an older version wrote to "drained";
// without either, accept.start_drained) and the peers drained from here.
func (d *Daemon) loadDrains() {
	m := d.peers
	var names []string
	if v, ok := d.kvGet("drained"); ok && v != "" {
		json.Unmarshal([]byte(v), &names)
	}
	var rec selfDrainRecord
	v, haveRec := d.kvGet("self_drain")
	haveRec = haveRec && v != "" && json.Unmarshal([]byte(v), &rec) == nil
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range names {
		if n == d.self {
			if !haveRec {
				d.draining.Store(true)
				m.selfSet = true
			}
			continue
		}
		m.drained[n] = true
	}
	switch {
	case haveRec:
		d.draining.Store(rec.On)
		m.selfBy, m.selfAt, m.selfSet = rec.By, rec.At, true
	case m.selfSet:
	case d.cfg.Accept.StartDrained:
		d.draining.Store(true)
		m.selfBy, m.selfAt = drainedByConfig, d.now()
		d.logf("drain: %s starts drained (accept.start_drained); kran resume %s lets it take jobs", d.self, d.self)
	}
}

// drainReason is the status line of a machine that drains itself.
func drainReason(name, by string, at time.Time) string {
	undo := "undo: kran resume " + name
	when := ""
	if !at.IsZero() {
		when = " at " + at.Local().Format("Jan 2 15:04")
	}
	switch by {
	case "":
		return name + " is draining (" + undo + ")"
	case drainedByConfig:
		return name + " is draining since it started" + when + " (accept.start_drained; " + undo + ")"
	case name:
		return name + " is draining (drained on " + name + when + "; " + undo + ")"
	}
	return name + " is draining (drained from " + by + when + "; " + undo + ")"
}

// handleNodeDrain serves node.drain: a linked machine asks this one to
// drain or resume itself.
func (d *Daemon) handleNodeDrain(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b nodeDrainBody
	if err := json.Unmarshal(req.Body, &b); err != nil {
		pc.fail(codeBadRequest, "malformed node.drain")
		return
	}
	by := ps.name()
	asker := by
	if b.For != "" {
		by, asker = b.For+" through "+by, b.For
	}
	if !d.pauseAllowed(asker) {
		pc.fail(codePauseRefused, "%s takes a drain or resume only from %s (its accept.pause_from); %s may not",
			d.self, strings.Join(d.cfg.Accept.PauseFrom, ", "), asker)
		return
	}
	if d.peers.setSelfDrained(b.On, by) {
		verb := "resumed"
		if b.On {
			verb = "drained"
		}
		d.notable("info", d.self, "", "%s %s from %s", d.self, verb, by)
	}
	d.publishSelf()
	d.deps.Sched.Kick()
	on, dby, dat := d.peers.selfDrain()
	pc.respond(nodeDrainAnswer{Draining: on, DrainedBy: dby, DrainedAt: dat})
}

// drainError is an answer of handleDrain that is not the state asked for.
type drainError struct {
	status int
	msg    string
	hint   string
}

func (e *drainError) Error() string { return e.msg }

// handleDrain serves POST /api/v1/nodes/{name}/drain and /resume.
// ?here=1 keeps the effect on this machine (it stops or starts sending new
// jobs to that one); otherwise the named machine drains or resumes itself.
func (d *Daemon) handleDrain(on bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		here := r.URL.Query().Get("here")
		res, err := d.drain(r.Context(), name, on, here == "1" || here == "true")
		if err != nil {
			var de *drainError
			if errors.As(err, &de) {
				writeAPIError(w, de.status, de.msg, de.hint)
				return
			}
			writeAPIError(w, http.StatusInternalServerError, err.Error(), "")
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// drain drains or resumes the named machine (SPEC §6.9) and returns its
// state afterwards; a *drainError when that is not the state asked for.
func (d *Daemon) drain(ctx context.Context, name string, on, here bool) (proto.DrainResult, error) {
	return d.drainAs(ctx, name, on, here, "", true)
}

// drainAs is drain on behalf of forName (a linked machine that passed the
// request on with mesh.drain; "" for this machine's own user). through
// lets it pass the request on to the peer a machine is seen through; a
// request that came that way is never passed on again.
func (d *Daemon) drainAs(ctx context.Context, name string, on, here bool, forName string, through bool) (proto.DrainResult, error) {
	verb := map[bool]string{true: "drain", false: "resume"}[on]
	if name == d.self {
		by := d.self
		if forName != "" {
			by = forName
		}
		d.peers.setSelfDrained(on, by)
		d.publishSelf()
		d.deps.Sched.Kick()
		res := d.drainResult(name, proto.DrainMesh, "")
		if !on {
			return d.stillHeld(res)
		}
		return res, nil
	}
	p := d.peers.get(name)
	if p == nil && through {
		if via := d.viaPeer(name); via != "" {
			return d.drainThrough(ctx, name, via, on, here)
		}
	}
	if p == nil {
		return proto.DrainResult{}, &drainError{http.StatusNotFound, "no machine named " + name, "machine names are in `kran status`"}
	}
	if here {
		d.peers.setDrainedHere(name, on)
		res := d.drainResult(name, proto.DrainHere, "")
		if !on && res.Mesh {
			return res, &drainError{http.StatusConflict,
				fmt.Sprintf("%s takes jobs from %s again as far as %s is concerned, but it is still draining itself: %s",
					name, d.self, d.self, drainReason(name, res.DrainedBy, res.DrainedAt)),
				"kran resume " + name + " (without --here) resumes it for every machine"}
		}
		return res, nil
	}

	// Ask the machine itself.
	var ans nodeDrainAnswer
	ask := func(sess transport.Session) error {
		actx, cancel := context.WithTimeout(ctx, drainAskTimeout)
		defer cancel()
		return peerOneShot(actx, sess, proto.PeerNodeDrain, "", nodeDrainBody{On: on, For: forName}, &ans)
	}
	sess, release, err := d.peers.borrowSession(name)
	if err == nil {
		err = ask(sess)
		release()
	}
	if sess != nil && err != nil && peerCode(err) == "" {
		// Not the peer's answer but the link (a session replaced after a
		// restart, a connection lost): once more on a fresh session.
		wctx, cancel := context.WithTimeout(ctx, drainRetryWait)
		if s2, rel2, werr := d.peers.borrowWaitSession(wctx, name); werr == nil {
			if s2 != sess {
				err = ask(s2)
			}
			rel2()
		}
		cancel()
	}
	// A request another machine passed on (forName) never touches this
	// machine's own hold of name: that is its user's (review A, F2).
	own := forName == ""
	if err == nil {
		p.applyDrain(ans)
		if !on && own {
			d.peers.setDrainedHere(name, false) // a resume lifts this machine's own hold too
		} else {
			p.push(true)
		}
		d.deps.Sched.Kick()
		res := d.drainResult(name, proto.DrainMesh, "")
		if res.Mesh != on {
			return res, &drainError{http.StatusConflict, fmt.Sprintf("%s did not %s: it reports draining=%v", name, verb, res.Mesh), ""}
		}
		if !on && res.Here {
			return res, &drainError{http.StatusConflict,
				fmt.Sprintf("%s takes jobs again, but %s still holds it itself (a drain of its own: drained from %s only)", name, d.self, d.self),
				"kran resume " + name + " typed on " + d.self + " lifts it"}
		}
		if !on {
			return d.stillHeld(res)
		}
		return res, nil
	}

	if peerCode(err) == codePauseRefused {
		// The machine says this one may not: nothing is held anywhere.
		return d.drainResult(name, proto.DrainMesh, ""), &drainError{http.StatusConflict, err.Error() + "; nothing changed",
			"ask on a machine it names, or change its accept.pause_from"}
	}
	// The machine could not be asked: say why, and do what this machine can.
	why := fmt.Sprintf("%s could not be asked (%v)", name, err)
	hint := "kran " + verb + " " + name + " again when it is online, or type it on " + name
	if isUnknownMethod(err) {
		v := p.nodeState().Info.Version
		if v == "" {
			v = "an older version"
		}
		why = fmt.Sprintf("%s runs kran %s, which does not know this yet (a drain or resume from another machine needs this version there too)", name, v)
		hint = "type kran " + verb + " " + name + " on " + name + " itself, or upgrade kran there: kran upgrade -n " + name
	}
	if !own {
		// Passed on for another machine: hold nothing here, say so.
		return d.drainResult(name, proto.DrainMesh, why), &drainError{http.StatusConflict, why + "; nothing changed", hint}
	}
	d.peers.setDrainedHere(name, on)
	d.deps.Sched.Kick()
	res := d.drainResult(name, proto.DrainHere, why)
	if on {
		return res, &drainError{http.StatusConflict,
			why + "; drained here only: " + d.self + " sends it no new jobs, other machines still do", hint}
	}
	if res.Mesh {
		return res, &drainError{http.StatusConflict,
			why + "; " + name + " is still draining itself (the drain " + d.self + " held for it, if any, is lifted)", hint}
	}
	return res, &drainError{http.StatusConflict,
		why + "; the drain " + d.self + " held for it, if any, is lifted, but whether " + name + " itself takes jobs is not known until it answers", hint}
}

// applyDrain takes a peer's own drain state from its node.drain answer
// right away (its status stream says the same within a metrics interval).
func (p *peer) applyDrain(a nodeDrainAnswer) {
	p.mu.Lock()
	p.st.Draining, p.st.DrainedBy, p.st.DrainedAt = a.Draining, a.DrainedBy, a.DrainedAt
	p.mu.Unlock()
}

// drainResult is the named machine's drain state as this daemon knows it.
func (d *Daemon) drainResult(name string, scope proto.DrainScope, note string) proto.DrainResult {
	res := proto.DrainResult{Node: name, Scope: scope, Note: note}
	if name == d.self {
		res.Mesh, res.DrainedBy, res.DrainedAt = d.peers.selfDrain()
	} else if p := d.peers.get(name); p != nil {
		p.mu.Lock()
		res.Mesh, res.DrainedBy, res.DrainedAt = p.st.Draining, p.st.DrainedBy, p.st.DrainedAt
		p.mu.Unlock()
		res.Here = d.peers.isDrained(name)
	}
	res.Draining = res.Mesh || res.Here
	return res
}

// stillHeld finishes a resume that worked on the machine itself: it fails
// when linked machines still hold it with a drain of their own, naming
// them, and lists those that could not say (review A, F3).
func (d *Daemon) stillHeld(res proto.DrainResult) (proto.DrainResult, error) {
	res.HeldBy, res.Unknown = d.heldBy(res.Node)
	if len(res.HeldBy) == 0 {
		return res, nil
	}
	who := strings.Join(res.HeldBy, " and ")
	verb, own := "holds", "its"
	if len(res.HeldBy) > 1 {
		verb, own = "hold", "their"
	}
	return res, &drainError{http.StatusConflict,
		fmt.Sprintf("%s takes jobs again, but %s still %s it with a drain of %s own (drained from %s only): no new job comes from there",
			res.Node, who, verb, own, res.HeldBy[0]),
		"type kran resume " + res.Node + " on " + res.HeldBy[0]}
}

// pauseAllowed reports whether asker may drain or resume this machine
// (accept.pause_from; empty: every linked machine).
func (d *Daemon) pauseAllowed(asker string) bool {
	if len(d.cfg.Accept.PauseFrom) == 0 {
		return true
	}
	for _, n := range d.cfg.Accept.PauseFrom {
		if n == asker {
			return true
		}
	}
	return false
}
