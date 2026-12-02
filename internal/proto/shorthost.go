package proto

import (
	"fmt"
	"sort"
	"strings"
)

// GuardHostShort is the words of NodeState.RuntimeGuard for a runtime whose
// jobs must fit the host in full because the host is short of memory.
const GuardHostShort = "the host is short of memory"

// ShortHostWayOut is, for a node that reads short of memory, runs no kran
// job and counts containers jobs created and left running there, while
// jobs wait for memory, the way out in words (SPEC §6.3, "a container at
// rest on a short host"): which containers hold the memory, and that the
// tool that created them, or stopping them, frees it. "" otherwise, also
// for an older node.
func (s State) ShortHostWayOut(n NodeState) string {
	if n.Status == NodeOffline || n.Running > 0 {
		return ""
	}
	short := false
	for _, g := range n.RuntimeGuard {
		short = short || g == GuardHostShort
	}
	if !short {
		return ""
	}
	waiting := 0
	for _, j := range s.Jobs {
		if j.State == JobQueued && j.WaitFor == WaitMemory {
			waiting++
		}
	}
	if waiting == 0 {
		return ""
	}
	var all []OtherContainer
	var held int64
	for _, rm := range n.Metrics.Runtimes {
		all = append(all, rm.Others...)
		held += rm.OthersUsed
	}
	if len(all) == 0 {
		return ""
	}
	sort.SliceStable(all, func(i, k int) bool { return all[i].Counted > all[k].Counted })
	names := make([]string, 0, 3)
	for _, o := range all[:min(3, len(all))] {
		names = append(names, o.Name)
	}
	more := ""
	if len(all) > 3 {
		more = fmt.Sprintf(" and %d more", len(all)-3)
	}
	jobs := "jobs wait"
	if waiting == 1 {
		jobs = "job waits"
	}
	return fmt.Sprintf("runs no job and reads short of memory while %d %s for memory; %d containers jobs created hold %.1f GiB there and count up to their peaks (%s%s): the tool that created them collects them, or stopping them frees that room (kran forgets a stopped container within 30 s)",
		waiting, jobs, len(all), float64(held)/(1<<30), strings.Join(names, ", "), more)
}
