package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Removing the containers jobs left behind (`kran trim --left-containers`,
// SPEC §6.8): only on this request, never by itself. The machine does it
// itself (execenv.LeftTrimmer), typed on it or asked over the link
// (proto.PeerNodeTrimLeft, a method of its own so that an older peer
// answers that it does not know it instead of running another trim).

// trimLeftSelf runs it on this machine.
func (d *Daemon) trimLeftSelf(ctx context.Context, req proto.TrimLeftRequest) (proto.TrimLeftResult, error) {
	if req.OlderThanS < 0 {
		return proto.TrimLeftResult{}, &drainError{http.StatusBadRequest, "--older-than must be positive", ""}
	}
	t, ok := d.deps.Exec.(execenv.LeftTrimmer)
	if !ok || t == nil {
		return proto.TrimLeftResult{Node: d.self, DryRun: req.DryRun, Notes: []string{"this machine runs no containers"}}, nil
	}
	res := t.TrimLeft(ctx, time.Duration(req.OlderThanS)*time.Second, req.DryRun)
	res.Node = d.self
	return res, nil
}

// trimLeft runs it on the named machine ("" or this one: here).
func (d *Daemon) trimLeft(ctx context.Context, name string, req proto.TrimLeftRequest) (proto.TrimLeftResult, error) {
	if name == "" || name == d.self {
		return d.trimLeftSelf(ctx, req)
	}
	if d.peers.get(name) == nil {
		return proto.TrimLeftResult{}, &drainError{http.StatusNotFound, "no machine named " + name, "machine names are in `kran status`"}
	}
	req.Node = ""
	var res proto.TrimLeftResult
	sess, release, err := d.peers.borrowSession(name)
	if err == nil {
		defer release()
		actx, cancel := context.WithTimeout(ctx, trimAskTimeout)
		err = peerOneShot(actx, sess, proto.PeerNodeTrimLeft, "", req, &res)
		cancel()
	}
	if err == nil {
		return res, nil
	}
	switch {
	case peerCode(err) == codePauseRefused:
		return proto.TrimLeftResult{}, &drainError{http.StatusConflict, err.Error() + "; nothing changed", "ask on a machine it names, or change its accept.pause_from"}
	case isUnknownMethod(err):
		v := d.peers.get(name).nodeState().Info.Version
		if v == "" {
			v = "an older version"
		}
		return proto.TrimLeftResult{}, &drainError{http.StatusConflict,
			fmt.Sprintf("%s runs kran %s, which does not know `kran trim --left-containers` yet; nothing changed", name, v), "upgrade kran there: kran upgrade -n " + name}
	}
	return proto.TrimLeftResult{}, &drainError{http.StatusConflict, fmt.Sprintf("%s could not be asked (%v); nothing changed", name, err), "run it again when it is online, or type it on " + name}
}

// handleTrimLeft serves POST /api/v1/trim/left-containers.
func (d *Daemon) handleTrimLeft(w http.ResponseWriter, r *http.Request) {
	var req proto.TrimLeftRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed request: "+err.Error(), "")
		return
	}
	res, err := d.trimLeft(r.Context(), req.Node, req)
	if err != nil {
		if de, ok := err.(*drainError); ok {
			writeAPIError(w, de.status, de.msg, de.hint)
			return
		}
		writeAPIError(w, http.StatusInternalServerError, err.Error(), "")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleNodeTrimLeft serves node.trim_left: a linked machine asks this one
// to remove the containers jobs left behind here.
func (d *Daemon) handleNodeTrimLeft(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b proto.TrimLeftRequest
	if err := decodeBody(req, &b); err != nil {
		pc.fail(codeBadRequest, "malformed node.trim_left")
		return
	}
	asker := ps.name()
	if !d.pauseAllowed(asker) {
		pc.fail(codePauseRefused, "%s takes a trim only from %s (its accept.pause_from); %s may not",
			d.self, strings.Join(d.cfg.Accept.PauseFrom, ", "), asker)
		return
	}
	res, err := d.trimLeftSelf(context.Background(), b)
	if err != nil {
		pc.fail(codeBadRequest, "%v", err)
		return
	}
	d.logf("trim: %s asked to remove the containers jobs left on %s (dry run %v)", asker, d.self, b.DryRun)
	pc.respond(res)
}
