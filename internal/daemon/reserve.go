package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/transport"
)

// Room a machine keeps free from kran's jobs (SPEC §6.13). accept.reserve_*
// is the default; `kran reserve <machine>` typed on any linked machine sets
// that machine's OWN reserve, which it keeps in its store (kv
// "self_reserve") with who asked and when, until `--clear`. It travels like
// a drain: node.reserve to a linked peer, mesh.reserve through one relay,
// and accept.pause_from says who may.

// selfReserveRecord is this node's reserve as set by `kran reserve`; a nil
// field keeps the configured value.
type selfReserveRecord struct {
	CPUs *float64 `json:"cpus,omitempty"`
	Mem  *int64   `json:"mem,omitempty"`
	By   string   `json:"by,omitempty"`
	// At is when it was set (this machine's clock).
	At time.Time `json:"at,omitempty"`
}

// reserveBody is node.reserve, the API's body and, with Node, mesh.reserve.
type reserveBody struct {
	CPUs  *float64 `json:"cpus,omitempty"`
	Mem   *int64   `json:"mem,omitempty"`
	Clear bool     `json:"clear,omitempty"`
	// For: the machine the asker passes the request on for (mesh.reserve,
	// SPEC §6.10); "" when it asks for itself.
	For string `json:"for,omitempty"`
	// Node: the machine a mesh.reserve is for.
	Node string `json:"node,omitempty"`
}

func (b reserveBody) validate() error {
	switch {
	case b.Clear && (b.CPUs != nil || b.Mem != nil):
		return errors.New("--clear returns to the configured reserve; give it alone")
	case !b.Clear && b.CPUs == nil && b.Mem == nil:
		return errors.New("say what to keep free: --cpus N, --mem SIZE, or --clear")
	case b.CPUs != nil && *b.CPUs < 0:
		return errors.New("--cpus must be 0 or more")
	case b.Mem != nil && *b.Mem < 0:
		return errors.New("--mem must be 0 or more")
	}
	return nil
}

// reserve is the reserve in force: the one set by `kran reserve`, else the
// configured one; its CPUs at least the machine's CPUs less accept.cpu_pool
// when that is set, so the pool and the bookings stay within it.
func (d *Daemon) reserve() proto.Resources {
	d.resMu.Lock()
	defer d.resMu.Unlock()
	r := proto.Resources{CPUs: d.cfg.Accept.ReserveCPUs, Mem: d.cfg.Accept.ReserveMem}
	if rec := d.resRec; rec != nil {
		if rec.CPUs != nil {
			r.CPUs = *rec.CPUs
		}
		if rec.Mem != nil {
			r.Mem = *rec.Mem
		}
	}
	r.CPUs = poolReserve(r.CPUs, d.cfg.Accept.CPUPool, hostCPUs())
	return r
}

// hostCPUs is the machine's CPU count (a variable for tests).
var hostCPUs = runtime.NumCPU

// poolReserve is the CPU reserve that keeps kran within accept.cpu_pool:
// the reserve, or the machine's CPUs less the pool when that keeps more.
func poolReserve(reserve, pool float64, cpus int) float64 {
	if pool <= 0 || cpus <= 0 {
		return reserve
	}
	return math.Max(reserve, float64(cpus)-pool)
}

// reserveSetBy says who set the reserve in force and when ("" when it is
// the configuration).
func (d *Daemon) reserveSetBy() (string, time.Time) {
	d.resMu.Lock()
	defer d.resMu.Unlock()
	if d.resRec == nil {
		return "", time.Time{}
	}
	return d.resRec.By, d.resRec.At
}

// loadReserve restores a reserve set by `kran reserve` at start.
func (d *Daemon) loadReserve() {
	v, ok := d.kvGet("self_reserve")
	if !ok || v == "" {
		return
	}
	var rec selfReserveRecord
	if err := json.Unmarshal([]byte(v), &rec); err != nil {
		d.logf("reserve: ignoring the stored reserve: %v", err)
		return
	}
	d.resMu.Lock()
	d.resRec = &rec
	d.resMu.Unlock()
	d.applyReserveToSlice()
}

// reserveSlice is a kran.slice controller whose reserve can change.
type reserveSlice interface{ SetReserve(int64) }

func (d *Daemon) applyReserveToSlice() {
	if s, ok := d.deps.Slice.(reserveSlice); ok && s != nil {
		s.SetReserve(d.reserve().Mem)
		if d.deps.Slice.Available() {
			d.deps.Slice.Refresh()
		}
	}
}

// setSelfReserve sets (or, with Clear, returns to the configuration) this
// node's own reserve; by is who asked. It takes effect at once: capacity,
// the status, the scheduler and kran.slice.
func (d *Daemon) setSelfReserve(b reserveBody, by string) {
	d.resMu.Lock()
	if b.Clear {
		d.resRec = nil
	} else {
		rec := selfReserveRecord{}
		if d.resRec != nil {
			rec = *d.resRec
		}
		if b.CPUs != nil {
			v := *b.CPUs
			rec.CPUs = &v
		}
		if b.Mem != nil {
			v := *b.Mem
			rec.Mem = &v
		}
		rec.By, rec.At = by, d.now()
		d.resRec = &rec
	}
	var val string
	if d.resRec != nil {
		buf, _ := json.Marshal(d.resRec)
		val = string(buf)
	}
	d.resMu.Unlock()
	d.kvSet("self_reserve", val)
	d.applyReserveToSlice()
	r := d.reserve()
	what := fmt.Sprintf("keeps %s CPUs and %s free", fmtCPUNum(r.CPUs), humanBytes(r.Mem))
	if b.Clear {
		what += " (its configuration again)"
	}
	d.notable("info", d.self, "", "%s %s, set from %s", d.self, what, by)
	d.publishSelf()
	d.deps.Sched.Kick()
}

func fmtCPUNum(c float64) string { return strings.TrimSuffix(fmt.Sprintf("%.1f", c), ".0") }

// selfReserveResult is this node's reserve as a ReserveResult.
// reserveRefusal says why this machine refuses the reserve b would leave
// it with: all of its CPUs or memory, or more (SPEC §6.13: that would take
// it out of the mesh without a word; a drain does that and says so). ""
// when it takes it.
func (d *Daemon) reserveRefusal(b reserveBody) string {
	if b.Clear {
		return ""
	}
	r := d.reserve()
	if b.CPUs != nil {
		r.CPUs = *b.CPUs
	}
	if b.Mem != nil {
		r.Mem = *b.Mem
	}
	info := d.nodeInfo()
	if (info.CPUs > 0 && r.CPUs >= float64(info.CPUs)) || (info.MemTotal > 0 && r.Mem >= info.MemTotal) {
		return fmt.Sprintf("%s has %d CPUs and %s; a reserve of %s CPUs and %s would leave kran nothing there; nothing changed",
			d.self, info.CPUs, humanBytes(info.MemTotal), fmtCPUNum(r.CPUs), humanBytes(r.Mem))
	}
	return ""
}

func (d *Daemon) selfReserveResult() proto.ReserveResult {
	by, at := d.reserveSetBy()
	return proto.ReserveResult{Node: d.self, Reserve: d.reserve(), By: by, At: at}
}

// handleNodeReserve serves node.reserve: a linked machine asks this one to
// set its own reserve.
func (d *Daemon) handleNodeReserve(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b reserveBody
	if err := decodeBody(req, &b); err != nil {
		pc.fail(codeBadRequest, "malformed node.reserve")
		return
	}
	if err := b.validate(); err != nil {
		pc.fail(codeBadRequest, "%v", err)
		return
	}
	by := ps.name()
	asker := by
	if b.For != "" {
		by, asker = b.For+" through "+by, b.For
	}
	if !d.pauseAllowed(asker) {
		pc.fail(codePauseRefused, "%s takes a drain, resume or reserve only from %s (its accept.pause_from); %s may not",
			d.self, strings.Join(d.cfg.Accept.PauseFrom, ", "), asker)
		return
	}
	if why := d.reserveRefusal(b); why != "" {
		pc.fail(codeReserveRefused, "%s", why)
		return
	}
	d.setSelfReserve(b, by)
	pc.respond(d.selfReserveResult())
}

// handleMeshReserve serves mesh.reserve: set the reserve of a machine this
// one links, on the asker's behalf (one hop, never further).
func (d *Daemon) handleMeshReserve(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b reserveBody
	if err := decodeBody(req, &b); err != nil || b.Node == "" {
		pc.fail(codeBadRequest, "malformed mesh.reserve")
		return
	}
	if b.Node == d.self {
		// A request for the relay itself is node.reserve, which checks
		// pause_from (as for mesh.drain).
		pc.fail(codeDrainRefused, "%s is linked with %s directly: a reserve of it is not passed on", d.self, ps.name())
		return
	}
	ctx, cancel := context.WithTimeout(d.lifetime(), drainAskTimeout+5*time.Second)
	defer cancel()
	node := b.Node
	b.Node, b.For = "", ps.name()
	res, err := d.setReserve(ctx, node, b, false)
	if err != nil {
		pc.fail(codeDrainRefused, "%v", err)
		return
	}
	pc.respond(res)
}

// handleReserve serves POST /api/v1/nodes/{name}/reserve.
func (d *Daemon) handleReserve(w http.ResponseWriter, r *http.Request) {
	var b reserveBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed reserve request: "+err.Error(), "")
		return
	}
	b.For, b.Node = "", ""
	if err := b.validate(); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error(), "kran reserve <machine> --cpus N --mem SIZE, or --clear")
		return
	}
	res, err := d.setReserve(r.Context(), r.PathValue("name"), b, true)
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

// setReserve sets the named machine's reserve (SPEC §6.13). b.For is the
// machine a relayed request is for; through lets it pass the request on
// to the peer a machine is seen through. Nothing changes anywhere when the
// machine cannot be asked.
func (d *Daemon) setReserve(ctx context.Context, name string, b reserveBody, through bool) (proto.ReserveResult, error) {
	if name == d.self {
		by := d.self
		if b.For != "" {
			by = b.For
		}
		if why := d.reserveRefusal(b); why != "" {
			return d.selfReserveResult(), &drainError{http.StatusConflict, why, "to take " + d.self + " out, drain it: kran drain " + d.self}
		}
		d.setSelfReserve(b, by)
		return d.selfReserveResult(), nil
	}
	p := d.peers.get(name)
	if p == nil && through {
		if via := d.viaPeer(name); via != "" {
			return d.reserveThrough(ctx, name, via, b)
		}
	}
	if p == nil {
		return proto.ReserveResult{}, &drainError{http.StatusNotFound, "no machine named " + name, "machine names are in `kran status`"}
	}
	var res proto.ReserveResult
	ask := func(sess transport.Session) error {
		actx, cancel := context.WithTimeout(ctx, drainAskTimeout)
		defer cancel()
		return peerOneShot(actx, sess, proto.PeerNodeReserve, "", b, &res)
	}
	sess, release, err := d.peers.borrowSession(name)
	if err == nil {
		err = ask(sess)
		release()
	}
	if sess != nil && err != nil && peerCode(err) == "" {
		// The link, not the peer's answer: once more on a fresh session.
		wctx, cancel := context.WithTimeout(ctx, drainRetryWait)
		if s2, rel2, werr := d.peers.borrowWaitSession(wctx, name); werr == nil {
			if s2 != sess {
				err = ask(s2)
			}
			rel2()
		}
		cancel()
	}
	if err == nil {
		res.Node = name
		p.applyReserve(res)
		d.deps.Sched.Kick()
		return res, nil
	}
	hint := "type kran reserve on " + name + " itself, or try again when it is online"
	switch {
	case peerCode(err) == codeReserveRefused:
		return res, &drainError{http.StatusConflict, err.Error(), "to take " + name + " out, drain it: kran drain " + name}
	case peerCode(err) == codePauseRefused:
		return res, &drainError{http.StatusConflict, err.Error() + "; nothing changed", "ask on a machine it names, or change its accept.pause_from"}
	case peerCode(err) == codeBadRequest && !isUnknownMethod(err):
		return res, &drainError{http.StatusBadRequest, err.Error(), ""}
	case isUnknownMethod(err):
		v := p.nodeState().Info.Version
		if v == "" {
			v = "an older version"
		}
		return res, &drainError{http.StatusConflict,
			fmt.Sprintf("%s runs kran %s, which does not know this yet (setting a machine's reserve from another machine needs this version there); nothing changed", name, v),
			"upgrade kran there (kran upgrade -n " + name + ") or change accept.reserve_* in its config.toml"}
	}
	return res, &drainError{http.StatusConflict, fmt.Sprintf("%s could not be asked (%v); nothing changed", name, err), hint}
}

// reserveThrough sets the reserve of a machine seen through the linked
// peer via (SPEC §6.10, §6.13).
func (d *Daemon) reserveThrough(ctx context.Context, name, via string, b reserveBody) (proto.ReserveResult, error) {
	var res proto.ReserveResult
	sess, release, err := d.peers.borrowSession(via)
	if err == nil {
		defer release()
		mb := b
		mb.Node = name
		actx, cancel := context.WithTimeout(ctx, drainAskTimeout+10*time.Second)
		err = peerOneShot(actx, sess, proto.PeerMeshReserve, "", mb, &res)
		cancel()
	}
	if err == nil {
		res.Node = name
		if p := d.peers.get(via); p != nil {
			d.askMesh(ctx, p) // show the new state at once
			d.publishVia()
		}
		return res, nil
	}
	hint := "type kran reserve " + name + " on " + via + " or on " + name + " itself"
	switch {
	case isUnknownMethod(err):
		v := ""
		if p := d.peers.get(via); p != nil {
			v = p.nodeState().Info.Version
		}
		return res, &drainError{http.StatusConflict, fmt.Sprintf("%s is linked only with %s, which runs kran %s and cannot pass a reserve on yet; nothing changed", name, via, v), hint}
	case peerCode(err) == codeDrainRefused:
		return res, &drainError{http.StatusConflict, fmt.Sprintf("through %s: %v", via, err), hint}
	}
	return res, &drainError{http.StatusConflict, fmt.Sprintf("%s is linked only with %s, which could not be asked (%v); nothing changed", name, via, err), hint}
}

// applyReserve takes a peer's reserve from its node.reserve answer right
// away (its status stream says the same within a metrics interval).
func (p *peer) applyReserve(r proto.ReserveResult) {
	p.mu.Lock()
	p.st.Reserve, p.st.ReserveBy, p.st.ReserveAt = r.Reserve, r.By, r.At
	p.mu.Unlock()
}
