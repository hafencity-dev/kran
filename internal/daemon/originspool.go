package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The origin's spools within a budget (SPEC §6.2). spool/<job id> is the
// full record of a job this machine submitted, wherever it ran: what `kran
// logs` and a reattaching CLI read. Until now only their age bounded them
// (7 days), and jobs that stream artifacts through stdout made that 30 GiB
// on gx10 (2026-11-30: 33 spools over 100 MB held 22 of 29 GiB, a 5.7 GB
// build among them). Over runtime.origin_spool_budget (default 10 GiB) the
// spools of final jobs go, oldest first, never one younger than a day
// (`kran logs` of the last day always works: when the last day alone
// exceeds the budget, the budget is exceeded and the log says so), never
// one of a job that is not final or that this daemon still holds. The job's
// row stays (a rerun needs only that); a tombstone <id>.gone says when its
// output went, for `kran logs`. The 7-day rule stays the upper age.

const (
	// DefaultOriginSpoolBudget is the budget without runtime.origin_spool_budget.
	DefaultOriginSpoolBudget int64 = 10 << 30
	// originSpoolMinAge: a final job's spool stays this long whatever the budget.
	originSpoolMinAge = 24 * time.Hour
	// spoolGoneSuffix marks a spool the budget removed: <id>.gone holds when.
	spoolGoneSuffix = ".gone"
)

// originSpoolPass is one pass over the spool dir.
type originSpoolPass struct {
	dir    string
	budget int64 // bytes; below zero: no bound
	now    time.Time
	// active: the daemon holds the job (it is not final, or still being
	// settled); its spool is never touched and not counted.
	active func(id string) bool
	// final: the job's row says it is final, and when it ended; false when
	// it is not final or has no row (then its spool stays, uncounted).
	final func(id string) (ended time.Time, ok bool)
	dry   bool
}

// originSpoolResult is what a pass removed (or, dry, would remove).
type originSpoolResult struct {
	Removed       int
	Freed         int64
	Before, After int64 // bytes of final jobs' spools
	Budget        int64
	// YoungOver: after the pass the final spools still exceed the budget,
	// and these bytes of them are younger than a day (kept).
	YoungOver int64
	// Day: the bytes of final spools younger than a day (they stay).
	Day int64
	// TombFailed: spools removed whose tombstone could not be written
	// (a full disk); kran logs of those says the plain "no output kept".
	TombFailed int
}

func (p originSpoolPass) run() originSpoolResult {
	r := originSpoolResult{Budget: p.budget}
	ents, err := os.ReadDir(p.dir)
	if err != nil {
		return r
	}
	type spoolFile struct {
		id    string
		size  int64
		ended time.Time
		young bool
	}
	var finals []spoolFile
	for _, e := range ents {
		id := e.Name()
		if !e.Type().IsRegular() || strings.Contains(id, ".") {
			continue // tombstones and anything not a job's spool
		}
		if p.active(id) {
			continue
		}
		ended, ok := p.final(id)
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		young := p.now.Sub(fi.ModTime()) < originSpoolMinAge || p.now.Sub(ended) < originSpoolMinAge
		finals = append(finals, spoolFile{id, fi.Size(), ended, young})
		r.Before += fi.Size()
		if young {
			r.Day += fi.Size()
		}
	}
	cur := r.Before
	if p.budget >= 0 && cur > p.budget {
		sort.Slice(finals, func(i, j int) bool {
			if !finals[i].ended.Equal(finals[j].ended) {
				return finals[i].ended.Before(finals[j].ended)
			}
			return finals[i].id < finals[j].id
		})
		for _, f := range finals {
			if cur <= p.budget {
				break
			}
			if f.young {
				continue
			}
			removed, tombErr := p.removeSpool(f.id)
			if !removed {
				continue
			}
			if tombErr != nil {
				r.TombFailed++
			}
			cur -= f.size
			r.Removed++
			r.Freed += f.size
		}
	}
	r.After = cur
	if p.budget >= 0 && cur > p.budget {
		for _, f := range finals {
			if f.young {
				r.YoungOver += f.size
			}
		}
	}
	return r
}

// removeSpool removes id's spool, then leaves its tombstone best-effort (a
// full disk, the case the budget exists for, must not keep the spool); a
// dry pass only says it would. The job is looked at again first: a job the
// daemon took up since the listing keeps its spool. A spool another pass
// removed meanwhile is not this pass's (its tombstone stays the other's).
func (p originSpoolPass) removeSpool(id string) (removed bool, tombErr error) {
	if p.active(id) {
		return false, nil
	}
	if p.dry {
		return true, nil
	}
	path := filepath.Join(p.dir, id)
	if err := os.Remove(path); err != nil {
		return false, nil
	}
	return true, os.WriteFile(path+spoolGoneSuffix, []byte(p.now.UTC().Format(time.RFC3339)+"\n"), 0o600)
}

// spoolGone reports when the budget removed id's spool (false: it did not).
func spoolGone(dir, id string) (time.Time, bool) {
	b, err := os.ReadFile(filepath.Join(dir, id+spoolGoneSuffix))
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	return t, err == nil
}

// originSpoolBudget is the configured budget (below zero: none).
func (d *Daemon) originSpoolBudget() int64 {
	switch b := d.cfg.OriginSpoolBudget; {
	case b == 0:
		return DefaultOriginSpoolBudget
	default:
		return b
	}
}

// trimOriginSpools runs the pass on this daemon's spool dir.
func (d *Daemon) trimOriginSpools(ctx context.Context, dry bool) originSpoolResult {
	return originSpoolPass{
		dir: d.deps.Dirs.spoolDir(), budget: d.originSpoolBudget(), now: d.now(), dry: dry,
		active: func(id string) bool { return d.jobs.get(id) != nil },
		final: func(id string) (time.Time, bool) {
			j, err := d.deps.Store.GetJob(ctx, id)
			if err != nil || j == nil || !j.State.Terminal() {
				return time.Time{}, false
			}
			ended := j.EndedAt
			if ended.IsZero() {
				ended = d.now() // a final job without an end time: as young as can be
			}
			return ended, true
		},
	}.run()
}
