// Package client talks to the local daemon over its unix socket. Used by the
// CLI and `kran top`.
package client

import (
	"context"
	"errors"
	"io"

	"github.com/hafencity-dev/kran/internal/proto"
)

type Client interface {
	Version(ctx context.Context) (proto.VersionInfo, error)
	State(ctx context.Context) (*proto.State, error)
	// Events streams events until ctx ends; the first event is EventState.
	// Reconnects transparently (re-sending a fresh EventState).
	Events(ctx context.Context) (<-chan proto.Event, error)
	Jobs(ctx context.Context, limit int) ([]proto.Job, error)
	Job(ctx context.Context, id string) (*proto.Job, error)
	Log(ctx context.Context, id string, follow bool, w io.Writer) error
	Cancel(ctx context.Context, id string) error
	// CancelIfQueued cancels the job only while it has not been placed
	// (the daemon decides, atomically with the placement). The result says
	// whether it did and, if not, what state the job is in. A daemon that
	// does not list proto.CapCancelIfQueued would ignore the condition and
	// cancel a running job: this returns ErrCancelIfQueuedUnsupported
	// without sending a cancel, never a plain cancel instead.
	CancelIfQueued(ctx context.Context, id string) (proto.CancelResult, error)
	SetPriority(ctx context.Context, id string, p proto.Priority) error
	// SetDrain drains (on) or resumes the named machine, SPEC §6.9: the
	// machine itself, for every machine linked with it; here keeps the
	// effect on this machine (it stops or starts sending new jobs there).
	// The result is the machine's state afterwards; an *APIError with
	// Status 409 says it is not the state asked for, and why.
	SetDrain(ctx context.Context, node string, on, here bool) (proto.DrainResult, error)
	// SetReserve sets what the named machine keeps free from kran's jobs,
	// SPEC §6.13: the machine itself, for every machine. An *APIError with
	// Status 409 says nothing changed, and why.
	SetReserve(ctx context.Context, node string, r proto.ReserveRequest) (proto.ReserveResult, error)
	// Run opens a run session (SPEC §8.2). The returned session is driven
	// by the CLI's run command.
	Run(ctx context.Context) (RunSession, error)
	Close() error
}

// RunSession is a framed bidirectional stream with the daemon.
type RunSession interface {
	Send(t proto.FrameType, payload []byte) error
	SendJSON(t proto.FrameType, v any) error
	// Recv returns the next frame, heartbeats included (they prove the
	// daemon is alive); the payload is valid until the next Recv.
	Recv() (proto.FrameType, []byte, error)
	Close() error
}

// ErrCancelIfQueuedUnsupported is returned by CancelIfQueued for a daemon that
// does not list proto.CapCancelIfQueued (an older kran): nothing was sent.
var ErrCancelIfQueuedUnsupported = errors.New("the daemon on this machine is older than kran cancel --if-queued and would cancel a running job; nothing was canceled (restart it to the installed version: kran service restart)")

// ErrNoDaemon is returned by Dial when no daemon is listening.
var ErrNoDaemon = errNoDaemon

// Dial connects to the local daemon socket (paths.Socket()).
func Dial(ctx context.Context) (Client, error) { return dial(ctx, "") }

// DialSocket connects to a specific socket path (tests, multi-daemon e2e).
func DialSocket(ctx context.Context, socket string) (Client, error) { return dial(ctx, socket) }
