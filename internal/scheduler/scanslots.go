package scheduler

import (
	"fmt"
	"time"
)

// Scan slots (SPEC §6.7). The origin scans a job's working tree between its
// placement on another node and its admission there, a few trees at a time.
// A job that would have to wait for its turn is not placed: it stays queued
// and books nothing, instead of holding room in this origin's view of the
// node while it waits.
//
// A job may be placed while fewer than ScanSlots trees are being scanned,
// or while its own tree's first scan runs: it then shares the one scan that
// follows (the daemon's scanner). Jobs placed that way keep their tree's
// slot until their own scan is done, and while only they hold it no further
// job joins, so a stream of jobs of one tree cannot keep a slot for ever.

// defaultScanLease: a placement not reported Scanned stops counting after
// this long, as the daemon's scanner frees a stuck scan's slot.
const defaultScanLease = 5 * time.Minute

// scanWait says why a job may not be placed on another node yet: "" when
// its scan may run.
func (s *sched) scanWait(j *sjob, now time.Time) string {
	if s.opts.ScanSlots <= 0 {
		return ""
	}
	open := map[string]bool{} // tree being scanned → its first scan still runs
	for _, n := range s.nodes {
		for _, a := range n.allocs {
			if a.scanning && now.Sub(a.at) < s.opts.ScanLease {
				open[a.tree] = open[a.tree] || !a.joined
			}
		}
	}
	first, busy := open[j.tree]
	switch {
	case first, !busy && len(open) < s.opts.ScanSlots:
		return ""
	case busy:
		return "waiting: this machine is scanning this working tree; the job is placed when that scan is done"
	}
	return fmt.Sprintf("waiting: this machine is scanning as many working trees as it scans at once (%d); the job is placed when one is done", s.opts.ScanSlots)
}

// startScan marks a new placement on another node as holding its tree's
// turn at the scan slots.
func (s *sched) startScan(j *sjob, a *allocation, now time.Time) {
	if s.opts.ScanSlots <= 0 || a.node == s.opts.Origin {
		return
	}
	for _, n := range s.nodes {
		for _, o := range n.allocs {
			if o != a && o.scanning && o.tree == j.tree && now.Sub(o.at) < s.opts.ScanLease {
				a.joined = true
			}
		}
	}
	a.scanning, a.tree = true, j.tree
}

func (s *sched) Scanned(jobID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.jobs[jobID]
	if j == nil || j.alloc == nil || !j.alloc.scanning {
		return
	}
	j.alloc.scanning = false
	s.dispatch(s.opts.Now())
}
