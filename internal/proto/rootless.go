package proto

import "time"

// The readings of the rootless-engine probe (NodeState.RootlessEngine,
// SPEC §6.15).
const (
	RootlessOK      = "ok"      // every check of the probe passed: the node offers the need
	RootlessBlocked = "blocked" // a check failed: Why names it
	RootlessUnknown = "unknown" // not read yet, or the probe could not run (Why says why)
)

// RootlessEngine is what the daemon's probe read of a container of the
// --needs rootless-engine class (SPEC §6.15): one throw-away container
// with the class's options, on a node whose owner opted in.
type RootlessEngine struct {
	State string    `json:"state"`
	Why   string    `json:"why,omitempty"` // the failed check and what it said; why not read
	At    time.Time `json:"at"`            // when it was read, by the node's clock
}

// Offers reports whether the reading offers NeedRootlessEngine: only
// "ok" does; nil (not opted in, an older node) does not.
func (r *RootlessEngine) Offers() bool { return r != nil && r.State == RootlessOK }

// Pending reports whether the node opted in and has not read it yet (or
// could not): a job may wait for it, but is not placed there until "ok".
func (r *RootlessEngine) Pending() bool { return r != nil && r.State == RootlessUnknown }

// Words is the reading in one clause after the node's name ("" for nil).
func (r *RootlessEngine) Words() string {
	if r == nil {
		return ""
	}
	switch r.State {
	case RootlessOK:
		return "offers a rootless container engine to jobs (--needs rootless-engine)"
	case RootlessBlocked:
		return "a rootless container engine cannot start in a job there: " + r.Why
	default:
		if r.Why != "" {
			return "its rootless-engine reading is not taken yet (" + r.Why + ")"
		}
		return "its rootless-engine reading is not taken yet"
	}
}
