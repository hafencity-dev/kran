package daemon

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// rerunEvicted handles a job that ran on memory other jobs lent and that
// the kernel ended when they grew back (proto.Exit.Evicted, SPEC §6.1 step
// 8, §6.3): kran's doing, not the command's.
//
// Where its caller allows a restart ([submit] rerun_evicted, kran run
// --rerun-evicted) and it has been started at most MaxEvictionRestarts
// times, it is queued again in front, booked firmly at its ask (so it never
// borrows again), its kran run stays attached and reads one line saying so;
// the returned ticket places it. Otherwise the exit is recorded as kran's
// (exit 125), never as a failure of the command, and ok is false.
func (d *Daemon) rerunEvicted(e *jobEntry, x proto.Exit) (scheduler.Ticket, bool) {
	if x.HoldEvicted {
		return d.rerunHoldEvicted(e, x)
	}
	job := e.snapshot()
	attempt := max(1, job.Attempt)
	where := d.memoryWhere(x.Node, job.Runtime)
	// Its command's use curve is not used for a while: the next runs of
	// its family are booked by their own peak (SPEC §6.3, by age).
	if est := d.deps.Est; est != nil && !x.PressureEvicted {
		// (A squeeze end is no sign that the family's curve is too low:
		// the node ended the youngest low-priority job, whatever it used.)
		est.MemoryEvicted(&job)
	}
	allowed := job.Spec.Req.RerunEvicted && !job.Spec.Stdin
	// Ends for a node's held class do not use up the restarts for memory
	// (they are bounded on their own, proto.MaxHoldEvictions).
	// What ran short: memory other jobs had lent it, or the machine (its
	// VM) as a whole, whose kernel took this job below its own cap (SPEC
	// §6.8, Exit.RuntimeOOM).
	short, whose, kind := fmt.Sprintf("%s ran short of memory other jobs had lent it", where), "kran's lending, not the command", proto.EndLending
	switch {
	case x.PressureEvicted:
		// The node ended it in a memory squeeze before its kernel had to
		// (SPEC §6.3): the youngest low-priority job there.
		short, whose, kind = fmt.Sprintf("kran ended it under memory pressure on %s (the youngest low-priority job there)", where), "kran's doing, not the command's", proto.EndPressure
	case x.RuntimeOOM:
		short, whose, kind = fmt.Sprintf("%s ran out of memory as a whole and its kernel took this job", where), "the machine's memory, not the command", proto.EndRuntimeOOM
	}
	// A native job without a cap that the machine's OOM killer ended runs
	// in the machine's own memory, inside kran.slice on Linux: it is
	// started again once, not twice, so that a job that filled the slice
	// does not run three times (review G1; the node does not mark the
	// slice's largest user for a restart at all).
	limit := proto.MaxEvictionRestarts
	caplessNative := x.RuntimeOOM && job.Runtime != proto.RuntimeContainer && job.Spec.Req.Mem <= 0
	if caplessNative {
		limit = 1
	}
	if !allowed || attempt-job.Spec.Req.HoldEvicted > limit {
		x.State, x.Code, x.Evicted = proto.JobInfraErr, proto.ExitInfra, true
		x.Reason = "kran ended the job, not the command: " + short
		if !x.RuntimeOOM && !x.PressureEvicted {
			x.Reason += ", and they grew back into it"
		}
		switch {
		case allowed && caplessNative:
			x.Reason += fmt.Sprintf("; it was started %d times, the most kran does for a job without a cap of its own; give it one with --mem", attempt)
		case allowed:
			x.Reason += fmt.Sprintf("; it was started %d times, the most kran does; run it again with --firm (it then never runs on lent memory)", attempt)
		default:
			x.Reason += "; run it again (kran run --rerun-evicted lets kran do that by itself)"
		}
		e.update(func(j *proto.Job) { j.EndedBy = kind })
		e.finish(x)
		return nil, false
	}
	// Free its room before it is placed again; what it used is no finished
	// run, so it teaches nothing (the attempt that finishes does).
	d.deps.Sched.Release(e.id, nil)
	e.unplace()
	next := attempt + 1
	// The restart is marked in the output itself (review A, N3): a reader
	// of a captured stdout sees where one attempt ended and the next
	// begins, not a partial run followed by a whole one. A caller whose
	// stdout is read by a program asks for the stderr line only
	// (kran run --rerun-mark stderr).
	if job.Spec.RerunMark != proto.RerunMarkStderr {
		mark := fmt.Sprintf("\nkran: attempt %d ended here: %s (%s); attempt %d starts below\n", attempt, short, whose, next)
		if err := e.spool.appendData(proto.FrameStdout, []byte(mark)); err != nil {
			d.logf("job %s: %v", e.id, err)
		}
	}
	out := e.spool.outputBytes()
	e.mu.Lock()
	e.started, e.streaming, e.exitReported = false, false, false
	e.pid, e.pgid, e.scope, e.cgroup = 0, 0, "", ""
	e.mu.Unlock()
	e.outbox.dropInput()
	e.update(func(j *proto.Job) {
		j.Attempt, j.AttemptOutput = next, out
		j.Evicted = append(j.Evicted, firstNonEmpty(x.Reason, "ended on "+x.Node+" for memory it had borrowed"))
		j.EvictedBy = append(j.EvictedBy, kind)
		// Firm from now on: it never borrows again and is kept last in the
		// kill order (SPEC §6.3), so it cannot be ended twice for this; its
		// CPUs stay booked at its ask, its memory follows its real use.
		j.Spec.Req.Firm = true
		j.State = proto.JobQueued
		j.Reason = "queued again in front: " + short
		j.Live, j.Booked, j.Phase = nil, nil, nil
		j.Node, j.Runtime, j.Local = "", "", false
	})
	ended := ", and the kernel ended it there"
	if x.RuntimeOOM || x.PressureEvicted {
		ended = "" // short already says who ended it
	}
	msg := fmt.Sprintf("%s%s (%s); attempt %d starts, never on borrowed memory", short, ended, whose, next)
	d.logf("job %s: %s", e.id, msg)
	e.notice(noticeRerun, msg)
	j := e.snapshot()
	t := d.deps.Sched.Submit(&j)
	d.publishQueue()
	return t, true
}

// rerunHoldEvicted starts again a job that ran on room its node holds for
// a class and that the node ended to give that room to a job of the class
// (Exit.HoldEvicted, SPEC §6.12): queued again in front, its kran run
// attached, one notice saying so, as for memory (rerunEvicted). Only a job
// that may be started again is ever lent held room; it is not made firm,
// and after proto.MaxHoldEvictions such ends it is lent held room only on
// a final loan (while no job of the class runs or waits there), which the
// class ends only from lend_max_run after it was placed; once ended on a
// final loan, it gets no held room again. The longest run of an attempt
// ended so is kept (Requirements.HoldEvictedRan): one that ran
// lend_max_run or longer gets no final loan.
func (d *Daemon) rerunHoldEvicted(e *jobEntry, x proto.Exit) (scheduler.Ticket, bool) {
	job := e.snapshot()
	attempt := max(1, job.Attempt)
	if !job.Spec.Req.RerunEvicted || job.Spec.Stdin {
		// Never lent held room by a kran of this version; an exit that
		// says so anyway is recorded as kran's, not as the command's.
		x.State, x.Code = proto.JobInfraErr, proto.ExitInfra
		x.Reason = firstNonEmpty(x.Reason, "kran ended the job for the class its node holds room for") + "; run it again"
		e.update(func(j *proto.Job) { j.EndedBy = proto.EndHold })
		e.finish(x)
		return nil, false
	}
	d.deps.Sched.Release(e.id, nil)
	e.unplace()
	next := attempt + 1
	why := firstNonEmpty(x.Reason, x.Node+" ended it to give the room it holds for a class to a job of that class")
	if job.Spec.RerunMark != proto.RerunMarkStderr {
		mark := fmt.Sprintf("\nkran: attempt %d ended here: %s; attempt %d starts below\n", attempt, why, next)
		if err := e.spool.appendData(proto.FrameStdout, []byte(mark)); err != nil {
			d.logf("job %s: %v", e.id, err)
		}
	}
	out := e.spool.outputBytes()
	e.mu.Lock()
	e.started, e.streaming, e.exitReported = false, false, false
	e.pid, e.pgid, e.scope, e.cgroup = 0, 0, "", ""
	e.mu.Unlock()
	e.outbox.dropInput()
	e.update(func(j *proto.Job) {
		j.Attempt, j.AttemptOutput = next, out
		j.Evicted = append(j.Evicted, why)
		j.EvictedBy = append(j.EvictedBy, proto.EndHold)
		j.Spec.Req.HoldEvicted++
		j.Spec.Req.HoldEvictedRan = max(j.Spec.Req.HoldEvictedRan, x.Usage.WallSeconds)
		j.State = proto.JobQueued
		j.Reason = "queued again in front: " + why
		j.Live, j.Booked, j.Phase = nil, nil, nil
		j.Node, j.Runtime, j.Local = "", "", false
	})
	msg := fmt.Sprintf("%s (kran's doing, not the command's); attempt %d starts", strings.TrimSuffix(why, "; kran's doing, not the command's"), next)
	switch n := job.Spec.Req.HoldEvicted + 1; {
	case n == proto.MaxHoldEvictions:
		msg += fmt.Sprintf(", and after %d such ends it takes held room only while no job of the class runs or waits there, and the class may then end it only after lend_max_run", n)
	case n > proto.MaxHoldEvictions:
		msg += ", and since it was ended on a final loan it waits for room outside the hold from now on"
	}
	d.logf("job %s: %s", e.id, msg)
	e.notice(noticeRerun, msg)
	j := e.snapshot()
	t := d.deps.Sched.Submit(&j)
	d.publishQueue()
	return t, true
}

// rerunEnded handles a job that kran ended or lost (evictedError): an
// eviction (rerunEvicted) or a loss after start (rerunLost).
func (d *Daemon) rerunEnded(e *jobEntry, ev *evictedError) (scheduler.Ticket, bool) {
	if ev.lost {
		return d.rerunLost(e, ev.exit)
	}
	return d.rerunEvicted(e, ev.exit)
}

// rerunLost handles a job that had started and was lost for good: its node
// did not come back within the lease or the hand-over it announced, or no
// longer knew the job (SPEC §6.1 step 8, §6.2). The target has stopped the
// old attempt by then (the origin gives up only after the target's kill
// point, giveUpAt), so starting it again never runs it twice.
//
// Where its caller allows a restart (Req.RerunEvicted, no stdin) and kran
// started it again after a loss fewer than proto.MaxLostRestarts times, it
// is queued again in front on any node it may run on, as a new attempt,
// with the same mark in its output and one notice; EndedBy says "lost".
// Otherwise the exit is recorded as kran's (exit 125, never a failure of
// the command), with the hint that --rerun-evicted lets kran do this by
// itself.
func (d *Daemon) rerunLost(e *jobEntry, x proto.Exit) (scheduler.Ticket, bool) {
	job := e.snapshot()
	attempt := max(1, job.Attempt)
	lostBefore := 0
	for _, k := range job.EvictedBy {
		if k == proto.EndLost {
			lostBefore++
		}
	}
	allowed := job.Spec.Req.RerunEvicted && !job.Spec.Stdin
	if !allowed || lostBefore >= proto.MaxLostRestarts {
		x.State, x.Code = firstState(x.State, proto.JobInfraErr), proto.ExitInfra
		switch {
		case allowed:
			x.Reason += fmt.Sprintf("; it was lost %d times, the most kran starts it again for that", lostBefore+1)
		default:
			x.Reason += "; run it again (kran run --rerun-evicted lets kran do that by itself)"
		}
		e.update(func(j *proto.Job) { j.EndedBy = proto.EndLost })
		e.finish(x)
		return nil, false
	}
	d.deps.Sched.Release(e.id, nil)
	e.unplace()
	next := attempt + 1
	why := firstNonEmpty(x.Reason, "lost contact with "+x.Node)
	if job.Spec.RerunMark != proto.RerunMarkStderr {
		mark := fmt.Sprintf("\nkran: attempt %d ended here: %s (kran's doing, not the command's); attempt %d starts below\n", attempt, why, next)
		if err := e.spool.appendData(proto.FrameStdout, []byte(mark)); err != nil {
			d.logf("job %s: %v", e.id, err)
		}
	}
	out := e.spool.outputBytes()
	e.mu.Lock()
	e.started, e.streaming, e.exitReported = false, false, false
	e.pid, e.pgid, e.scope, e.cgroup = 0, 0, "", ""
	e.mu.Unlock()
	e.outbox.dropInput()
	e.update(func(j *proto.Job) {
		j.Attempt, j.AttemptOutput = next, out
		j.Evicted = append(j.Evicted, why)
		j.EvictedBy = append(j.EvictedBy, proto.EndLost)
		j.State = proto.JobQueued
		j.Reason = "queued again in front: " + why
		j.Live, j.Booked, j.Phase = nil, nil, nil
		j.Node, j.Runtime, j.Local = "", "", false
	})
	msg := fmt.Sprintf("%s; attempt %d starts (kran's doing, not the command's)", why, next)
	d.logf("job %s: %s", e.id, msg)
	e.notice(noticeRerun, msg)
	j := e.snapshot()
	t := d.deps.Sched.Submit(&j)
	d.publishQueue()
	return t, true
}

func firstState(s, def proto.JobState) proto.JobState {
	if s != "" {
		return s
	}
	return def
}

// noticeRerun is the notice kind of a job kran starts again after its
// lending ended it: kran run prints it even with --quiet, and stays
// attached (an older kran run prints it as an info line).
const noticeRerun = "rerun"

// memoryWhere names what ran out of memory for a job in rt on node: the
// node, or its Linux VM for a container job on a Mac.
func (d *Daemon) memoryWhere(node string, rt proto.RuntimeKind) string {
	if node == "" {
		node = d.self
	}
	if rt != proto.RuntimeContainer {
		return node
	}
	os := d.nodeInfo().OS
	if node != d.self {
		p := d.peers.get(node)
		if p == nil {
			return node
		}
		os = p.nodeState().Info.OS
	}
	if os == "darwin" {
		return node + "'s Linux VM"
	}
	return node
}

// evictCount counts the borrowers kran's memory lending ended on this
// machine (Exit.Evicted, whoever placed them) since its local midnight:
// what kran status shows per machine (NodeState.EvictedToday). It starts
// from zero when the daemon starts.
type evictCount struct {
	mu  sync.Mutex
	day string
	n   int
}

func (c *evictCount) record(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d := now.Local().Format("2006-01-02"); d != c.day {
		c.day, c.n = d, 0
	}
	c.n++
}

func (c *evictCount) today(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Local().Format("2006-01-02") != c.day {
		return 0
	}
	return c.n
}
