package execenv

import (
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"
)

// The job spool bound (SPEC §6.2). Finished jobs keep their dir for seven
// days (jobMaxAge); that bounds the time, not the bytes: one job's output
// spool has been 5.6 GB, and a Mac whose VM disk file shares its volume
// held 19 GB of them. The reaper therefore also keeps the dirs of finished
// jobs within a byte budget: over it, the output spools go first, oldest
// job first (spec and status stay: the job is still listed, its output is
// gone), and only when that is not enough whole dirs, oldest first. A dir
// whose job runs, or that ended less than hostTrimMinAge ago, is never
// touched; they do count in the total, so one huge fresh spool makes the
// older ones go.

const (
	// DefaultJobSpoolBudget is the bytes finished jobs' dirs may hold on a
	// node that sets no runtime.job_spool_budget.
	DefaultJobSpoolBudget int64 = 5 * gib
	// VMBlobCap is the default blob cap of a host of a VM (macOS).
	VMBlobCap int64 = 8 * gib
	// jobSpoolEvery spaces the reaper's bound (it sizes every finished
	// dir).
	jobSpoolEvery = 5 * time.Minute
)

// jobSpoolBudget is the bound in bytes; 0: none (Options.JobSpoolBudget
// below zero).
func (m *manager) jobSpoolBudget() int64 {
	switch b := m.opts.JobSpoolBudget; {
	case b < 0:
		return 0
	case b == 0:
		return DefaultJobSpoolBudget
	default:
		return b
	}
}

// finishedJob is a job dir of a job that ended and whose supervisor is gone.
type finishedJob struct {
	id    string
	dir   string
	ended time.Time
	size  int64 // the whole dir
	out   int64 // its output spool
	// old: it ended before the cut, so it may be removed.
	old bool
}

// finishedJobs lists the finished jobs' dirs (sized), oldest first.
func (m *manager) finishedJobs(cut time.Time) []finishedJob {
	ents, err := os.ReadDir(m.l.jobsDir())
	if err != nil {
		return nil
	}
	var out []finishedJob
	for _, e := range ents {
		if !e.IsDir() || validJobID(e.Name()) != nil {
			continue
		}
		dir := m.l.job(e.Name())
		if _, err := os.Stat(filepath.Join(dir, fileSpec)); err != nil {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, fileStatus))
		if err != nil || supervisorAlive(dir) {
			continue
		}
		m.jobsMu.Lock()
		js := m.jobs[e.Name()]
		m.jobsMu.Unlock()
		if js != nil {
			js.mu.Lock()
			done := js.isDone()
			js.mu.Unlock()
			if !done {
				continue
			}
		}
		j := finishedJob{id: e.Name(), dir: dir, ended: fi.ModTime(), size: dirSize(dir), old: fi.ModTime().Before(cut)}
		if ofi, err := os.Stat(filepath.Join(dir, fileOut)); err == nil && ofi.Mode().IsRegular() {
			j.out = fileBytes(ofi)
		}
		out = append(out, j)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ended.Before(out[j].ended) })
	return out
}

// fileBytes is the bytes a file holds on the disk.
func fileBytes(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return fi.Size()
}

// spoolBound is the outcome of one bound of the job spool.
type spoolBound struct {
	outs, dirs           int
	outsFreed, dirsFreed int64
	before, after        int64
}

// boundJobSpool is the reaper's bound of the job spool, at most every
// jobSpoolEvery.
func (m *manager) boundJobSpool() {
	budget := m.jobSpoolBudget()
	if budget <= 0 {
		return
	}
	now := m.now()
	m.ht.mu.Lock()
	due := m.ht.spoolAt.IsZero() || now.Sub(m.ht.spoolAt) >= jobSpoolEvery
	if due {
		m.ht.spoolAt = now
	}
	m.ht.mu.Unlock()
	if !due {
		return
	}
	if r := m.applyJobSpoolBudget(budget, false); r.outs+r.dirs > 0 {
		m.logf("job spool: finished jobs held %s, over the %s budget (runtime.job_spool_budget): removed %d output %s (%s) and %d job %s (%s); %s left",
			fmtGiB(r.before), fmtGiB(budget), r.outs, plural(r.outs, "spool", "spools"), fmtGiB(r.outsFreed),
			r.dirs, plural(r.dirs, "dir", "dirs"), fmtGiB(r.dirsFreed), fmtGiB(r.after))
	}
}

// applyJobSpoolBudget brings the finished jobs' dirs within budget: the
// output spools of the oldest jobs first, then whole dirs, oldest first;
// only jobs that ended more than hostTrimMinAge ago. dry removes nothing.
func (m *manager) applyJobSpoolBudget(budget int64, dry bool) spoolBound {
	jobs := m.finishedJobs(m.now().Add(-hostTrimMinAge))
	var r spoolBound
	for _, j := range jobs {
		r.before += j.size
	}
	total := r.before
	for i := range jobs {
		j := &jobs[i]
		if total <= budget {
			break
		}
		if !j.old || j.out == 0 {
			continue
		}
		if !dry {
			if err := os.Remove(filepath.Join(j.dir, fileOut)); err != nil && !os.IsNotExist(err) {
				m.logf("job spool: removing the output of job %s: %v", j.id, err)
				continue
			}
		}
		total -= j.out
		j.size -= j.out
		r.outs++
		r.outsFreed += j.out
	}
	for _, j := range jobs {
		if total <= budget {
			break
		}
		if !j.old {
			continue
		}
		if !dry {
			// A job that came back to life since the listing keeps its dir.
			if supervisorAlive(j.dir) {
				continue
			}
			if err := m.dropJobDir(j.id, j.dir); err != nil {
				m.logf("job spool: removing job dir %s: %v", j.id, err)
				continue
			}
		}
		total -= j.size
		r.dirs++
		r.dirsFreed += j.size
	}
	r.after = total
	return r
}
