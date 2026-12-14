package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A memory squeeze (SPEC §6.3). Where a node lends memory, jobs are booked
// by what they use, so the jobs there may together grow past what the
// machine (or its Linux VM) holds. Admission already stops while the node
// is short (scheduler lendStop: every job counts its ask again, so nothing
// more fits). When the available memory falls below what the kernel's own
// system keeps (proto.RuntimeHeadroom), the node does not wait for its
// kernel's OOM killer, which picks by size and score: it ends the youngest
// low-priority job there that may be started again, one at a time, and
// its origin starts it again elsewhere or later, never on lent memory.
// A job of normal or high priority, a firm one, one of the node's hold
// class, or one that may not be started again is never ended so; with
// none to end, the kernel's kill order (borrowers first) stays the last
// resort, as before.

// squeezeSettle: after ending a job in a squeeze the node ends the next
// only after this long, after the previous victim has exited, and after a
// fresh reading taken since its exit: what the first end gave back is seen
// before another job is ended, without stalling 15s while the OOM killer fires.
const squeezeSettle = 3 * time.Second

// squeezeFresh: a host reading older than this says nothing about a
// squeeze now.
const squeezeFresh = 30 * time.Second

// squeezeScope is a pool in a squeeze: a runtime with memory of its own
// (kind), or the machine as a whole (kind ""), and why, in words.
type squeezeScope struct {
	kind proto.RuntimeKind
	why  string
}

// squeezedPools reports the pools of the node that are in a squeeze now,
// judged only by readings taken after since (the last end): a runtime with
// memory of its own whose good reading from inside shows less available
// than its kernel's headroom, and, on Linux, the machine itself below its
// headroom. A Mac's own memory is not judged: kran's jobs there run in its
// VM, and ending one does not hand memory back to macOS at once.
func squeezedPools(info proto.NodeInfo, m proto.NodeMetrics, now, since time.Time) []squeezeScope {
	var out []squeezeScope
	for _, rt := range info.Runtimes {
		if !rt.OwnMemory(info) {
			continue
		}
		in := m.Runtimes[rt.Kind].Inside
		if !in.Good(now) || !in.Time.After(since) {
			continue
		}
		if h := proto.RuntimeHeadroom(in.MemTotal); in.MemAvailable < h {
			out = append(out, squeezeScope{kind: rt.Kind, why: fmt.Sprintf("its Linux VM had %s of %s available, below the %s its own system keeps",
				humanBytes(in.MemAvailable), humanBytes(in.MemTotal), humanBytes(h))})
		}
	}
	if info.OS != "darwin" && info.MemTotal > 0 && !m.Time.IsZero() && m.Time.After(since) && now.Sub(m.Time) <= squeezeFresh {
		if h := proto.RuntimeHeadroom(info.MemTotal); m.MemAvailable < h {
			out = append(out, squeezeScope{why: fmt.Sprintf("it had %s of %s available, below the %s its own system keeps",
				humanBytes(m.MemAvailable), humanBytes(info.MemTotal), humanBytes(h))})
		}
	}
	return out
}

// squeezable reports whether a squeeze may end the job: started here, not
// ending already, of low priority, allowed to be started again by its
// caller, neither firm nor kept (the node's hold class), and in the pool
// (kind "" is the whole machine).
func (j *tjob) squeezable(kind proto.RuntimeKind) bool {
	if !j.started || j.ended || j.squeezeEnd != "" || j.holdEnd != "" {
		return false
	}
	if j.Priority != proto.PriorityLow || !j.Rerun || j.Firm || j.Kept {
		return false
	}
	return kind == "" || j.Runtime == kind
}

// youngestSqueezable is the squeezable job in the pool that started last
// (a restored job without a start time counts as the oldest).
func youngestSqueezable(jobs map[string]*tjob, kind proto.RuntimeKind) *tjob {
	var pick *tjob
	for _, j := range jobs {
		if !j.squeezable(kind) {
			continue
		}
		if pick == nil || j.startedAt.After(pick.startedAt) || j.startedAt.Equal(pick.startedAt) && j.ID > pick.ID {
			pick = j
		}
	}
	return pick
}

// squeezeLocked ends, in a squeeze, the youngest low-priority job that may
// be started again (see above). One at a time: nothing while a job ended
// so still runs, and the next only after squeezeSettle and a reading
// taken since. Only where the node lends memory: elsewhere every job is
// booked at its ask and the jobs cannot outgrow the machine together.
// Callers hold t.mu.
func (t *targetSide) squeezeLocked(now time.Time) {
	d := t.d
	if d.deps.Prober == nil || !proto.LendsWhat(d.cfg.Accept.lends(), proto.LendMem) {
		return
	}
	if !t.squeezeLast.IsZero() && now.Sub(t.squeezeLast) < squeezeSettle {
		return
	}
	// Readings count only from after the last job ended so was gone: a
	// reading taken while it still held its memory says nothing new.
	since := t.squeezeLast
	for _, j := range t.jobs {
		if j.squeezeEnd == "" {
			continue
		}
		if j.started && !j.ended {
			return
		}
		if j.endedAt.After(since) {
			since = j.endedAt
		}
	}
	for _, sc := range squeezedPools(d.nodeInfo(), d.deps.Prober.Sample(), now, since) {
		j := youngestSqueezable(t.jobs, sc.kind)
		if j == nil {
			if now.Sub(t.squeezeNoneLogged) >= time.Minute {
				t.squeezeNoneLogged = now
				d.logf("target: memory squeeze on %s (%s), and no job here is of low priority and may be started again: kran ends none; the kernel's kill order applies", d.self, sc.why)
			}
			continue
		}
		j.squeezeEnd = fmt.Sprintf("%s ended it under memory pressure (%s): it was the youngest low-priority job there; kran's doing, not the command's", d.self, sc.why)
		j.squeezeAt = now
		t.squeezeLast = now
		d.logf("target: ending job %s from %s in a memory squeeze: %s", j.ID, j.Origin, sc.why)
		t.persistLocked() // its exit says why after a restart too
		t.killSqueezedLocked(j)
		return
	}
}

// killSqueezedLocked sends a job ended in a squeeze KILL, one at a time;
// the sweep sends it again while the job lives. Callers hold t.mu.
func (t *targetSide) killSqueezedLocked(j *tjob) {
	if j.squeezeKilling || j.ended || !j.started {
		return
	}
	j.squeezeKilling = true
	t.d.goLoop(func(ctx context.Context) {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		proc, err := t.ensureProc(pctx, j)
		cancel()
		if err == nil {
			err = proc.Signal("KILL")
		}
		t.mu.Lock()
		j.squeezeKilling, j.squeezeKillAt = false, t.d.now()
		t.mu.Unlock()
		if err != nil {
			t.d.logf("target: ending job %s in a memory squeeze: %v (sent again at the next sweep)", j.ID, err)
		}
	})
}

// retrySqueezeKillsLocked sends KILL again, once a second, to every job
// being ended in a squeeze that still lives. Callers hold t.mu.
func (t *targetSide) retrySqueezeKillsLocked(now time.Time) {
	for _, j := range t.jobs {
		if j.squeezeEnd == "" || !j.started || j.ended {
			continue
		}
		if now.Sub(j.squeezeKillAt) >= time.Second {
			t.killSqueezedLocked(j)
		}
	}
}

// squeezeExit is the exit of a job this node ended in a squeeze: kran's
// doing, not the command's (exit 125, never a failure of the command),
// and its origin starts it again where its caller allows.
func (j *tjob) squeezeExit(ex proto.Exit) proto.Exit {
	if ex.State == proto.JobSucceeded {
		return ex // it finished by itself before the KILL reached it
	}
	ex.State, ex.Code, ex.Signal = proto.JobInfraErr, proto.ExitInfra, "KILL"
	ex.Evicted, ex.PressureEvicted, ex.Reason = true, true, j.squeezeEnd
	ex.OwnCap, ex.RuntimeOOM = false, false
	return ex
}
