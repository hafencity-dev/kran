package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

// Listing a work tree's files (SPEC §6.1 step 6a) is bound on no progress,
// not on its total time: on a saturated disk the listing is slow, not
// broken, and a scan that gives up costs the job its place (2026-12-01:
// `git ls-files` passed the old 60 s on an origin whose disk answered
// small reads at 18 to 46 ms, and jobs that had waited 50 minutes for room
// ended with 125).
const (
	// listIdle: the listing is given up when git showed no sign of
	// progress for this long: no output, and where kran can read it (Linux)
	// no CPU time and no context switch of git's process either. `git
	// ls-files --others` prints nothing while it walks the tree for
	// untracked files, so output alone is no measure of that walk, and
	// where the process cannot be read this bound is all the walk has.
	listIdle = 5 * time.Minute
	// listCeiling: no listing runs longer, whatever it shows: twice the
	// longest waits a job's start otherwise has (HandoverTTL and
	// SyncRetryWait, 10 minutes each).
	listCeiling = 20 * time.Minute
	// listPoll is how often a running listing is looked at.
	listPoll = time.Second
	// listReap bounds the wait for a killed git (one stuck in the kernel
	// is reaped whenever it comes back).
	listReap = 5 * time.Second
)

// ListError: git did not finish within kran's bounds, while listing a work
// tree or finding it. Both come before anything of a job starts.
type ListError struct {
	// Doing is what git was asked for, "" for the listing of the files.
	Doing  string
	Root   string        // the workspace
	Dir    string        // where git listed: Root, or a submodule below it
	Waited time.Duration // since git was started
	Silent time.Duration // since git's last sign of progress
	Paths  int64         // paths git had printed
	// Ceiling: Limit is the ceiling git ran into; else the bound on no
	// progress.
	Ceiling bool
	Limit   time.Duration
}

func (e *ListError) Error() string {
	where := e.Root
	if e.Dir != "" && e.Dir != e.Root {
		where += " (in " + e.Dir + ")"
	}
	why := fmt.Sprintf("git showed no progress for %s", e.Silent.Round(time.Second))
	if e.Ceiling {
		why = fmt.Sprintf("git was not done within the ceiling of %s", e.Limit)
	}
	doing, listed := "listing the files of workspace", fmt.Sprintf(" with %d paths listed so far", e.Paths)
	if e.Doing != "" {
		doing, listed = e.Doing, ""
	}
	return fmt.Sprintf("%s %s: gave up after %s%s: %s (this machine's disk is likely overloaded)",
		doing, where, e.Waited.Round(time.Second), listed, why)
}

// listRunner runs the git calls that list a work tree. Its fields are the
// seams the tests drive it by.
type listRunner struct {
	idle, ceiling time.Duration
	now           func() time.Time
	ticks         func() (<-chan time.Time, func())
	// activity is a number that changes when the process did something
	// (false: this system cannot tell).
	activity func(pid int) (uint64, bool)
	command  func(ctx context.Context, dir string, args ...string) *exec.Cmd
	// heard (tests) gets the paths printed so far after each piece of output.
	heard func(paths int64)
}

func newListRunner() *listRunner {
	return &listRunner{
		idle: listIdle, ceiling: listCeiling,
		now: time.Now,
		ticks: func() (<-chan time.Time, func()) {
			t := time.NewTicker(listPoll)
			return t.C, t.Stop
		},
		activity: procActivity,
		command:  gitCommand,
	}
}

// listWatch judges a running listing at each look.
type listWatch struct {
	idle, ceiling time.Duration
	start, moved  time.Time // moved: the last sign of progress
	bytes         int64
	activity      uint64
}

// look reports whether the listing is to be given up now, and whether it is
// the ceiling that says so.
func (w *listWatch) look(now time.Time, bytes int64, activity uint64) (giveUp, ceiling bool) {
	if bytes != w.bytes || activity != w.activity {
		w.bytes, w.activity, w.moved = bytes, activity, now
	}
	if now.Sub(w.start) >= w.ceiling {
		return true, true
	}
	return now.Sub(w.moved) >= w.idle, false
}

// listOutput collects git's output and counts it while git runs.
type listOutput struct {
	buf          bytes.Buffer // read only after git was waited for
	bytes, paths atomic.Int64
	heard        func(paths int64)
}

func (o *listOutput) Write(p []byte) (int, error) {
	o.buf.Write(p)
	o.bytes.Add(int64(len(p)))
	n := o.paths.Add(int64(bytes.Count(p, []byte{0})))
	if o.heard != nil {
		o.heard(n)
	}
	return len(p), nil
}

// run runs git in dir (the workspace root, or a directory below it) and
// returns its output, or a *ListError when git stopped making progress or
// ran into the ceiling.
func (r *listRunner) run(ctx context.Context, root, dir string, args ...string) ([]byte, error) {
	kctx, kill := context.WithCancel(ctx)
	defer kill()
	cmd := r.command(kctx, dir, args...)
	out := &listOutput{heard: r.heard}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	cmd.WaitDelay = listReap
	start := r.now()
	ticks, stop := r.ticks()
	defer stop()
	name := "git " + strings.Join(args, " ")
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	pid := cmd.Process.Pid
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	finished := func(err error) ([]byte, error) {
		var ee *exec.ExitError
		switch {
		case err == nil:
			return out.buf.Bytes(), nil
		case ctx.Err() != nil:
			return nil, fmt.Errorf("%s: %w", name, ctx.Err())
		case errors.As(err, &ee):
			return nil, fmt.Errorf("%s: %s", name, strings.TrimSpace(stderr.String()))
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	w := &listWatch{idle: r.idle, ceiling: r.ceiling, start: start, moved: start}
	for {
		select {
		case err := <-done:
			return finished(err)
		case <-ticks:
		}
		now := r.now()
		var act uint64
		if r.activity != nil {
			act, _ = r.activity(pid)
		}
		giveUp, ceiling := w.look(now, out.bytes.Load(), act)
		if !giveUp {
			continue
		}
		select {
		case err := <-done: // it ended while we looked: its answer counts
			return finished(err)
		default:
		}
		le := &ListError{Root: root, Dir: dir, Waited: now.Sub(start), Silent: now.Sub(w.moved), Paths: out.paths.Load(), Ceiling: ceiling, Limit: r.idle}
		if ceiling {
			le.Limit = r.ceiling
		}
		kill()
		select {
		case <-done:
		case <-time.After(listReap):
		}
		return nil, le
	}
}
