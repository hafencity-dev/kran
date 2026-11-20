package daemon

import (
	"fmt"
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
	job := e.snapshot()
	attempt := max(1, job.Attempt)
	where := d.memoryWhere(x.Node, job.Runtime)
	allowed := job.Spec.Req.RerunEvicted && !job.Spec.Stdin
	if !allowed || attempt > proto.MaxEvictionRestarts {
		x.State, x.Code, x.Evicted = proto.JobInfraErr, proto.ExitInfra, true
		x.Reason = fmt.Sprintf("kran ended the job, not the command: %s ran short of memory other jobs had lent it, and they grew back into it", where)
		if allowed {
			x.Reason += fmt.Sprintf("; it was started %d times, the most kran does; run it again with --firm", attempt)
		} else {
			x.Reason += "; run it again (kran run --rerun-evicted lets kran do that by itself)"
		}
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
		mark := fmt.Sprintf("\nkran: attempt %d ended here: %s ran short of memory other jobs had lent it (kran's lending, not the command); attempt %d starts below\n", attempt, where, next)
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
		// Booked at its full ask from now on: it lends nothing and never
		// borrows again (SPEC §6.3), so it cannot be ended twice for this.
		j.Spec.Req.Firm = true
		j.State = proto.JobQueued
		j.Reason = fmt.Sprintf("queued again in front: %s ran short of memory it had lent this job", where)
		j.Live, j.Booked, j.Phase = nil, nil, nil
		j.Node, j.Runtime, j.Local = "", "", false
	})
	msg := fmt.Sprintf("%s ran short of memory other jobs had lent this job, and the kernel ended it there (kran's lending, not the command); attempt %d starts, booked at its full ask",
		where, next)
	d.logf("job %s: %s", e.id, msg)
	e.notice(noticeRerun, msg)
	j := e.snapshot()
	t := d.deps.Sched.Submit(&j)
	d.publishQueue()
	return t, true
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
