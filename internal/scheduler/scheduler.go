// Package scheduler decides where and when jobs run: per-owner fair queue,
// resource admission, placement scoring and human-readable reasons.
// SPEC §6.3. Pure logic: no I/O, no goroutines except those the
// caller drives; deterministic given inputs and the injected clock.
package scheduler

import (
	"context"
	"errors"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Scheduler is driven by the daemon. Nodes are pushed in via UpdateNode;
// jobs via Submit. Placements are delivered through Ticket.
type Scheduler interface {
	// Submit enqueues a job with its estimate. The returned ticket resolves
	// when the job is placed (or ctx/cancel ends it).
	Submit(job *proto.Job) Ticket
	// Cancel removes a queued job (no-op if already placed).
	Cancel(jobID string)
	// Release frees a placed job's allocation (job ended or placement
	// abandoned). usage may be nil when the job never ran.
	Release(jobID string, usage *proto.Usage)
	// Reject reports that a placement failed on its node before start
	// (sync/setup/admit error) so the scheduler can re-place it elsewhere or
	// fall back to origin; failing nodes trip the circuit breaker.
	Reject(jobID string, node string, err error) Ticket
	// UpdateNode replaces the node's state (metrics, status, capacity).
	UpdateNode(n proto.NodeState)
	RemoveNode(name string)
	// SetPriority changes a queued job's priority.
	SetPriority(jobID string, p proto.Priority)
	// Snapshot returns queue order, per-job reasons and per-node allocations.
	Snapshot() Snapshot
	// Kick re-evaluates the queue now (also happens on every mutation and
	// every Tick).
	Kick()
	// Tick runs periodic work (starvation boost, breaker cool-down).
	Tick(now time.Time)

	// UpdateJobUsage reports a placed job's live cpu/memory (from cgroup,
	// process tree or container sampling). Optional but recommended: it
	// lets admission tell memory a running job already uses (visible in the
	// node's live metrics) from memory it may still grow into, instead of
	// assuming every job uses its full allocation after a short ramp-up.
	UpdateJobUsage(jobID string, live proto.Resources)
	// ClassBehindLoans says, after node refused a job of its hold class
	// as busy, which loans run there and whether the node counted them as
	// ended (SPEC §6.12): "" where none runs or the job is not of its class.
	ClassBehindLoans(node string, spec proto.JobSpec) string
	// Admit is the target side of two-phase admission (proto.PeerAdmit): it
	// reserves resources on this node for a job placed here by another
	// origin, or returns an *AdmitError saying why not. Release frees it.
	Admit(job *proto.Job, rt proto.RuntimeKind) (Placement, error)
	// Restore accounts again for a job that kept running across a daemon
	// restart, here or on a peer: it holds pl.Alloc on pl.Node, fitting or
	// not, until Release.
	Restore(job *proto.Job, pl Placement)
	// EndHoldLoans returns, once each, the loans of this node's held room
	// it must end now and why (SPEC §6.12): those Admit picked to give a
	// job of the class its room, and all of them while a connected linked
	// machine does not know loans or the hold no longer lends.
	EndHoldLoans() []HoldEviction
}

// HoldEviction is a loan of a node's held room that the node ends now:
// the job's ID there and why (SPEC §6.12).
type HoldEviction struct {
	Job string
	Why string
}

type Ticket interface {
	JobID() string
	// Wait blocks until placement or ctx end.
	Wait(ctx context.Context) (Placement, error)
	// Updates delivers queue-reason changes (coalesced; never blocks the scheduler).
	Updates() <-chan string
}

type Placement struct {
	JobID   string
	Node    string
	Runtime proto.RuntimeKind
	Local   bool // Node == origin
	Alloc   proto.Resources
	Reason  string // rationale shown to the user
	// Fallback is true when this placement is the origin after remote
	// placements failed.
	Fallback bool
	// Borrows: the job was placed on memory other jobs there lent (the
	// memory the jobs there asked for, its own included, exceeds what kran
	// may book there): it goes first in the kernel's kill order (SPEC §6.3).
	Borrows bool
	// LendsMem: the job may lend memory there (SPEC §6.3): it ranks after
	// every borrower in the kernel's kill order, as if its owner had run it.
	LendsMem bool
	// Kept: a --firm job or one of the node's hold class where the node
	// lends memory: the last of kran's jobs in the kill order, after the
	// lenders (SPEC §6.3).
	Kept bool
	// HoldLoan: the job runs in room the node holds for a class it is not
	// of, lent to it until a job of the class needs it (SPEC §6.12). It is
	// first in the kill order too (Borrows).
	HoldLoan bool
	// HoldFrom: for Restore, when the node admitted a loan (zero: unknown,
	// the restore's time): a final loan's lend_max_run counts from it.
	HoldFrom time.Time
	// UnderReserve: a small origin-only job started under the origin's
	// owner memory reserve (SPEC §6.3): it runs with a cap of its own
	// (proto.SmallHereCap, at most what keeps the host above half the
	// reserve) outside kran.slice, whose limit keeps the whole reserve for
	// every other job, first in the kill order.
	UnderReserve bool
	// Booked is what the job is booked at now (SPEC §6.3): its Alloc, less
	// what it lends. Set in Snapshot only.
	Booked proto.Resources
}

type Snapshot struct {
	Queue   []string          // job IDs in dispatch order
	Reasons map[string]string // job ID → why waiting
	// WaitFor is job ID → what it waits for, as a closed word
	// (proto.WaitMemory, WaitCPUs, …; Job.WaitFor).
	WaitFor map[string]string
	// Allocated is node → Σ what the jobs this scheduler counts there were
	// admitted with (their asks); Booked node → Σ their bookings now (less
	// where lent, SPEC §6.3); InUse node → what they use, as last measured.
	Allocated map[string]proto.Resources
	Booked    map[string]proto.Resources
	// BookedByAsk: of Booked, what jobs book at their ask (SPEC §6.3);
	// only for this scheduler's own node, whose every job it knows.
	BookedByAsk map[string]proto.Resources
	InUse       map[string]proto.Resources
	Free        map[string]proto.Resources // node → admissible now (the host pool)
	// FreeByRuntime is what a job of a runtime with memory of its own
	// (proto.Runtime.OwnMemory) would be admitted with now, node → runtime
	// → room. Runtimes that share the host pool are not listed.
	FreeByRuntime map[string]map[proto.RuntimeKind]proto.Resources
	// Guard says, node → runtime → a few words, why a job in such a runtime
	// must also fit the host's live memory in full just now (SPEC §6.3,
	// guard). No entry while the runtime's own room decides.
	Guard map[string]map[proto.RuntimeKind]string
	// OthersCounted is node → runtime → what this scheduler counts now for
	// the containers jobs left running there (SPEC §6.3).
	OthersCounted map[string]map[proto.RuntimeKind]int64
	Running       map[string]int // node → jobs
	// HoldInUse is node → what the jobs of its hold class booked there
	// (SPEC §6.12), for nodes that hold room back.
	HoldInUse map[string]proto.Resources
	// HoldLoans is this node's loans of its held room and whether it lends
	// now (SPEC §6.12): nil unless its hold lends or loans still run here.
	HoldLoans *proto.HoldLoans
	//
	// Jobs lists the job IDs counted in Allocated per node (fill
	// proto.NodeState.AllocatedJobs of the self node from Jobs[self]).
	Jobs map[string][]string
	// Unavailable says why the scheduler currently avoids a node although
	// its status is online (failed starts cool-down), node → reason.
	Unavailable map[string]string
	// Placements holds every placed (not yet released) job of this
	// scheduler, job ID → placement.
	Placements map[string]Placement
}

// Options for New.
type Options struct {
	Origin string // this node's name
	// Estimate returns duration and speed information for scoring; may be nil.
	Speed func(fingerprint, node string) float64 // relative duration multiplier (1 = like origin)
	Now   func() time.Time
	Logf  func(format string, args ...any)

	//
	// SyncCost returns the expected seconds to sync the job's workspace to
	// node and run its setup there; nil = learned from Release usage
	// (SyncSeconds+SetupSeconds per repo and node) with a cold-start guess.
	SyncCost func(repoID, node string) float64
	// StarvationAfter is when a queued job gets boosted and may hold
	// resources on a node until it fits (default 2 min, SPEC §6.3).
	StarvationAfter time.Duration
	// MaxRemoteAttempts is how many failed remote placements (Reject) a
	// job gets before it falls back to the origin (default 2).
	MaxRemoteAttempts int
}

// ErrCanceled resolves a ticket whose job was canceled while queued.
var ErrCanceled = errors.New("scheduler: job canceled")

// UnplaceableError resolves a ticket whose job can never be placed with the
// given flags (e.g. --node of an unknown node, --remote after every remote
// node failed). Reason is a user-facing sentence.
type UnplaceableError struct {
	Reason string
	// Hanging: the job fails only because it --needs loopback-refusal and
	// these machines, all its flags allow, read "hangs" (SPEC §6.14). The
	// daemon reads them once more before it gives the job up.
	Hanging []string
}

func (e *UnplaceableError) Error() string { return e.Reason }

// AdmitError is returned by Admit. Code is machine-readable for
// proto.PeerResponse.Code: "busy", "draining", "not_accepting", "disk_floor",
// "no_runtime", "max_jobs", "unknown".
type AdmitError struct {
	Code   string
	Reason string
}

func (e *AdmitError) Error() string { return e.Reason }

// TreeError is a failed start that one working tree caused, not the node
// it was placed on: the origin could not scan the tree, or the job's setup
// or command failed there before the command ran. Reject counts it against
// that tree on that node (its jobs back off there, SPEC §6.1 step 6), never
// against the node for every other job.
type TreeError struct {
	Root string // the working tree (JobSpec.Workspace.Root)
	Err  error
	// Moved: the tree changed under the sync, scan after scan; the node is
	// fine and a run once the tree holds still will do: the job's end says
	// that, not "no other node can run it" (Err says what happened).
	Moved bool
}

func (e *TreeError) Error() string { return e.Err.Error() }
func (e *TreeError) Unwrap() error { return e.Err }

// OriginError is a failed start that came from the origin's own machine and
// that every other node would repeat: its disk did not let it list the
// job's tree. Reject takes every other node from the job, for good: it runs
// on the origin or, where its flags forbid that, is unplaceable. Nothing is
// counted against a node or a tree.
type OriginError struct{ Err error }

func (e *OriginError) Error() string { return e.Err.Error() }
func (e *OriginError) Unwrap() error { return e.Err }

func New(opts Options) Scheduler { return newScheduler(opts) }
