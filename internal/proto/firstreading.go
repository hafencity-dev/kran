package proto

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// What a node has not read once since its daemon started (NodeState.Unread).
const UnreadHost = "host"

// UnreadInside is NodeState.Unread's entry for a runtime with memory of its
// own whose kernel the node has not read from inside.
func UnreadInside(kind RuntimeKind) string { return "inside:" + string(kind) }

// FirstReadingBound is how long after its daemon started a node may go
// without a first reading (NodeState.Unread) before its status line and
// kran doctor say so. It goes on answering busy after that: it never
// admits a job on memory it has not read (SPEC §6.3). Two minutes: the
// host's first sample is taken at once and the reading inside a VM within
// seconds, so anything near the bound is a reading that does not work.
const FirstReadingBound = 2 * time.Minute

// UnreadWords says what of Unread is missing, "" when nothing is.
func (n NodeState) UnreadWords() string {
	var miss []string
	for _, u := range n.Unread {
		switch {
		case u == UnreadHost:
			miss = append(miss, "its memory")
		case strings.HasPrefix(u, "inside:"):
			miss = append(miss, "the memory inside its Linux VM")
		default:
			miss = append(miss, u)
		}
	}
	slices.Sort(miss)
	return strings.Join(slices.Compact(miss), " or ")
}

// FirstReadingWords is the status and doctor line for a node that has gone
// FirstReadingBound or longer since its daemon started without a first
// reading: "has not read its memory in the 5m0s since its daemon started,
// so it takes no job (each is told busy)". "" before the bound, with
// everything read, or for an older node.
func (n NodeState) FirstReadingWords(now time.Time) string {
	what := n.UnreadWords()
	if what == "" || n.Info.StartedAt.IsZero() {
		return ""
	}
	up := now.Sub(n.Info.StartedAt)
	if up < FirstReadingBound {
		return ""
	}
	return fmt.Sprintf("has not read %s in the %s since its daemon started, so it takes no job (each is told busy)",
		what, up.Truncate(time.Second))
}
