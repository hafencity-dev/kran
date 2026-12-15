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
	"github.com/hafencity-dev/kran/internal/transport"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// Trimming a machine by hand (`kran trim`, SPEC §6.2): the machine runs its
// own trim pass now (execenv.Trimmer), typed on it or asked over the link
// (proto.PeerNodeTrim). It removes kran's own idle workspaces, finished job
// spool over its budget and blobs over their cap; never a volume, an image,
// a container or a running job's dir.

// trimAskTimeout bounds one node.trim request to a peer: sizing and
// removing a few thousand job dirs and idle workspaces takes minutes.
const trimAskTimeout = 15 * time.Minute

// trimSelf runs the pass on this machine.
func (d *Daemon) trimSelf(ctx context.Context, req proto.TrimRequest) (proto.TrimResult, error) {
	res := proto.TrimResult{Node: d.self, DryRun: req.DryRun}
	if t, ok := d.deps.Exec.(execenv.Trimmer); ok && t != nil {
		res = t.Trim(ctx, req.DryRun)
	}
	// What this machine keeps as an origin: the output of the jobs it
	// submitted, and the hash cache of the trees it synced (SPEC §6.2).
	o := d.trimOriginSpools(ctx, req.DryRun)
	res.OriginSpools, res.OriginSpoolsFreed, res.OriginSpoolBudget = o.Removed, o.Freed, o.Budget
	res.OriginSpoolBefore, res.OriginSpoolAfter, res.OriginSpoolYoung = o.Before, o.After, o.YoungOver
	if p, ok := d.deps.Scanner.(workspace.CachePruner); ok && p != nil {
		c := p.PruneCache(d.now(), workspace.HashCacheMaxAge, req.DryRun)
		res.HashCacheFiles, res.HashCacheFreed = c.Files, c.Bytes
	}
	return res, nil
}

// trim runs the pass on the named machine ("" or this one: here).
func (d *Daemon) trim(ctx context.Context, name string, req proto.TrimRequest) (proto.TrimResult, error) {
	if name == "" || name == d.self {
		return d.trimSelf(ctx, req)
	}
	if d.peers.get(name) == nil {
		return proto.TrimResult{}, &drainError{http.StatusNotFound, "no machine named " + name, "machine names are in `kran status`"}
	}
	req.Node = ""
	var res proto.TrimResult
	ask := func(sess transport.Session) error {
		actx, cancel := context.WithTimeout(ctx, trimAskTimeout)
		defer cancel()
		return peerOneShot(actx, sess, proto.PeerNodeTrim, "", req, &res)
	}
	sess, release, err := d.peers.borrowSession(name)
	if err == nil {
		defer release()
		err = ask(sess)
	}
	if err == nil {
		return res, nil
	}
	switch {
	case peerCode(err) == codePauseRefused:
		return proto.TrimResult{}, &drainError{http.StatusConflict, err.Error() + "; nothing changed", "ask on a machine it names, or change its accept.pause_from"}
	case isUnknownMethod(err):
		v := d.peers.get(name).nodeState().Info.Version
		if v == "" {
			v = "an older version"
		}
		return proto.TrimResult{}, &drainError{http.StatusConflict,
			fmt.Sprintf("%s runs kran %s, which does not know `kran trim` yet", name, v), "upgrade kran there: kran upgrade -n " + name}
	}
	return proto.TrimResult{}, &drainError{http.StatusConflict, fmt.Sprintf("%s could not be asked (%v); nothing changed", name, err), "run kran trim again when it is online, or type it on " + name}
}

// handleTrim serves POST /api/v1/trim.
func (d *Daemon) handleTrim(w http.ResponseWriter, r *http.Request) {
	var req proto.TrimRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "malformed trim request: "+err.Error(), "")
		return
	}
	res, err := d.trim(r.Context(), req.Node, req)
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

// handleNodeTrim serves node.trim: a linked machine asks this one to run
// its own trim pass now.
func (d *Daemon) handleNodeTrim(ps *peerSession, pc *peerConn, req rawPeerRequest) {
	var b proto.TrimRequest
	if err := decodeBody(req, &b); err != nil {
		pc.fail(codeBadRequest, "malformed node.trim")
		return
	}
	asker := ps.name()
	if !d.pauseAllowed(asker) {
		pc.fail(codePauseRefused, "%s takes a trim only from %s (its accept.pause_from); %s may not",
			d.self, strings.Join(d.cfg.Accept.PauseFrom, ", "), asker)
		return
	}
	res, err := d.trimSelf(context.Background(), b)
	if err != nil {
		pc.fail(codeBadRequest, "%v", err)
		return
	}
	d.logf("trim: %s asked for a trim pass on %s (dry run %v)", asker, d.self, b.DryRun)
	pc.respond(res)
}
