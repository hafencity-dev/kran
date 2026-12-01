package daemon

import (
	"context"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// loopbackLoop reads how a closed port on this machine's own loopback
// answers (SPEC §6.14): once at start and every LoopbackEvery. It runs on
// its own goroutine and nothing waits for it; the reading goes out with the
// node's state. No scheduling decision rests on it, and kran changes no
// network setting.
func (d *Daemon) loopbackLoop(ctx context.Context) {
	tk := time.NewTicker(d.t.LoopbackEvery)
	defer tk.Stop()
	for {
		r := d.deps.LoopbackProbe(ctx)
		if ctx.Err() != nil {
			return
		}
		if old := d.loopback.Swap(&r); old.Reading() != r.Reading() {
			if w := r.Words("here"); w != "" {
				d.logf("%s", w)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
		}
	}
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
