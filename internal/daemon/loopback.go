package daemon

import (
	"context"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// loopbackLoop reads how a closed port on this machine's own loopback
// answers (SPEC §6.14): once at start and every LoopbackEvery. It runs on
// its own goroutine and nothing waits for it; the reading goes out with the
// node's state. Only a job that --needs loopback-refusal is placed by it,
// and kran changes no network setting.
func (d *Daemon) loopbackLoop(ctx context.Context) {
	tk := time.NewTicker(d.t.LoopbackEvery)
	defer tk.Stop()
	for {
		r := d.deps.LoopbackProbe(ctx)
		if ctx.Err() != nil {
			return
		}
		if d.storeLoopback(r) {
			d.publishSelf() // the scheduler places by it at once
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
}

// storeLoopback keeps a reading of this machine, logs a change into or out
// of a hang and reports whether the reading changed.
func (d *Daemon) storeLoopback(r proto.LoopbackRefusal) bool {
	old := d.loopback.Swap(&r)
	if old.Reading() == r.Reading() {
		return false
	}
	if w := r.Words("here"); w != "" {
		d.logf("%s", w)
	} else if old.Reading() == proto.LoopbackHangs {
		d.logf("closed 127.0.0.1 ports refuse here again (read %s)", r.Reading())
	}
	return true
}

// probeLoopbackNow reads this machine's closed ports on demand, within
// proto.LoopbackRecheck, and keeps the reading; ok is false when the
// bound or ctx ended the reading, which then says nothing.
func (d *Daemon) probeLoopbackNow(ctx context.Context) (proto.LoopbackRefusal, bool) {
	cctx, cancel := context.WithTimeout(ctx, proto.LoopbackRecheck)
	defer cancel()
	r := d.deps.LoopbackProbe(cctx)
	if cctx.Err() != nil {
		return r, false
	}
	d.storeLoopback(r)
	return r, true
}

// handleNodeLoopback answers proto.PeerNodeLoopback: a reading of this
// machine taken now. It changes nothing but the reading, so any linked
// machine may ask.
func (d *Daemon) handleNodeLoopback(pc *peerConn) {
	r, ok := d.probeLoopbackNow(context.Background())
	if !ok {
		pc.fail(codeBadRequest, "reading the closed loopback ports on %s took longer than %s", d.self, proto.LoopbackRecheck)
		return
	}
	d.publishSelf()
	pc.respond(r)
}

// recheckLoopback reads the named machines once more, on demand, before a
// job that --needs loopback-refusal is given up because each of them read
// "hangs" (SPEC §6.14): one bad reading must not refuse such jobs until
// the next regular probe, up to LoopbackEvery later. It reports whether
// any of them now reads otherwise; the new readings go to the scheduler.
// A machine that cannot be asked (offline, an older kran, past the bound)
// keeps its reading.
func (d *Daemon) recheckLoopback(ctx context.Context, nodes []string) bool {
	refuses := false
	for _, node := range nodes {
		var r proto.LoopbackRefusal
		if node == d.self {
			var ok bool
			if r, ok = d.probeLoopbackNow(ctx); !ok {
				continue
			}
			d.publishSelf()
		} else {
			p := d.peers.get(node)
			if p == nil {
				continue
			}
			sess, release, err := d.peers.borrowSession(node)
			if err == nil {
				actx, cancel := context.WithTimeout(ctx, proto.LoopbackRecheck+5*time.Second)
				err = peerOneShot(actx, sess, proto.PeerNodeLoopback, "", nil, &r)
				cancel()
				release()
			}
			if err != nil {
				d.logf("closed-port reading of %s not taken again: %v", node, err)
				continue
			}
			p.mu.Lock()
			p.loopbackAsked = &r
			p.mu.Unlock()
			p.push(true)
		}
		d.logf("closed-port reading of %s taken again for a job that needs a refusal: %s", node, r.Reading())
		if r.RefusesClosedPorts() {
			refuses = true
		}
	}
	return refuses
}

// sayLoopback adds one notice to a job's output once its command runs on a
// node whose closed 127.0.0.1 ports do not refuse (SPEC §6.14), once per job
// and node, so that whoever reads a slow or red test sees why where it ran.
// Never earlier: a job that waits or fails to start does not end on this
// line, which a caller would read as kran's reason. It is a notice like any
// other: kran run --quiet hides it.
func (d *Daemon) sayLoopback(e *jobEntry, node string) {
	var r *proto.LoopbackRefusal
	if node == d.self {
		r = d.loopback.Load()
	} else if p := d.peers.get(node); p != nil {
		r = p.nodeState().LoopbackRefusal
	}
	w := r.Words("on " + node)
	if w == "" {
		return
	}
	e.mu.Lock()
	said := e.loopbackSaid[node]
	if !said {
		if e.loopbackSaid == nil {
			e.loopbackSaid = map[string]bool{}
		}
		e.loopbackSaid[node] = true
	}
	e.mu.Unlock()
	if !said {
		e.notice("info", w)
	}
}
