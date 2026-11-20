package scheduler

import (
	"fmt"
	"math"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Workspace slots as a bound (SPEC §6.7). A job on another machine holds
// one slot of its repository there from sync to end; a node has only so
// many per repository and location. A remote candidate whose node has no
// free slot for the job's repository is not chosen: the job waits, and
// says so, instead of being placed and refused after a minute.

// slotLoc is where the node keeps the slots of a runtime's jobs ("" when
// it does not say: an older node).
func (v *nodeView) slotLoc(kind proto.RuntimeKind) string {
	for _, rt := range v.e.st.Info.Runtimes {
		if rt.Kind == kind {
			return rt.SlotLoc
		}
	}
	return ""
}

// slotsFree is how many more jobs of repo can get a slot in rt's location
// on the node now, and how many slots it may have there; free is
// unbounded (math.MaxInt) when the node does not report its slots. In
// use is the node's report or, when more, the jobs this scheduler counts
// there (placed in this pass, admitted and not yet syncing).
func (v *nodeView) slotsFree(repo string, rt rtView) (free, capacity int) {
	st := v.e.st.Slots
	loc := rt.rt.SlotLoc
	if st == nil || loc == "" || repo == "" {
		return math.MaxInt, 0
	}
	capacity = st.CapFor(repo, loc)
	// Slots of loans this view leaves out (a job of the class's view,
	// SPEC §6.12) are free.
	busy := capacity - st.FreeFor(repo, loc) - v.slotsGiven[repo+"\x00"+loc]
	n := 0
	for _, a := range v.allocs {
		// On this node only jobs of other origins hold slots; this
		// origin's own jobs run in their worktree.
		if a.repo == repo && v.slotLoc(a.rt) == loc && (!v.self || a.foreign) {
			n++
		}
	}
	return capacity - max(busy, n), capacity
}

// noSlotReason is the wait reason of a node whose slots of the job's
// repository are all in use.
func noSlotReason(node string, capacity int) string {
	return fmt.Sprintf("all %d workspace slots of this repository on %s are in use", capacity, node)
}

// slotWait is when a slot of repo in rt's location frees on the node by
// the estimates: the first such job there to end (+Inf when none is
// known, e.g. jobs of other origins).
func (v *nodeView) slotWait(repo string, rt rtView, now time.Time) float64 {
	loc := rt.rt.SlotLoc
	for _, a := range v.allocs { // sorted by expected end
		if a.repo == repo && v.slotLoc(a.rt) == loc && (!v.self || a.foreign) {
			return math.Max(5, a.end.Sub(now).Seconds())
		}
	}
	return math.Inf(1)
}
