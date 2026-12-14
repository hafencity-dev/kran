package daemon

// Peer protocol details (SPEC §8.3; the envelope is proto.PeerRequest /
// proto.PeerResponse). Every yamux stream starts with one JSON request line
// and one JSON response line. Afterwards, depending on the method:
//
//   hello              nothing; both sides exchange proto.Hello
//   metrics.subscribe  target writes one peerStatus JSON line every 2 s
//   admit              nothing (reserve resources for job_id, 30 s TTL)
//   slot.acquire       nothing (response body: proto.SlotRef plus "sync": 1
//                      from a 1.1 target, see syncproto.go)
//   slot.diff          request body {format, hash, base} (1.1; absent =
//                      JSON); origin sends the manifest zstd-compressed in
//                      pfData frames ending with pfEnd (nothing for format
//                      "same"); then the response line (body:
//                      proto.SyncPlan) follows
//   blob.put           origin sends, per blob, pfBlob{hash,size} + pfData
//                      (zstd) frames + pfEnd; target acks each blob with a
//                      pfAck frame; pfDone ends the stream
//   slot.commit        nothing (commits the manifest of the last diff;
//                      skipped when the plan said committed)
//   slot.release       nothing
//   job.start          after the OK the stream becomes the job stream
//   job.attach         job stream from body.offset
//   job.heartbeat/job.signal/job.resize/job.cancel  one-shot
//   mesh.peers         body: []string
//
// The job stream carries run-session frames (proto.WriteFrame): target →
// origin FramePhase, FrameStdout/FrameStderr, FrameHeartbeat, FrameExit;
// origin → target FrameHeartbeat (renews the lease), FrameStdin,
// FrameStdinEOF, FrameResize, FrameSignal.

import (
	"syscall"

	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hashicorp/yamux"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/transport"
)

// Frame types private to peer streams (outside the run-session range).
const (
	pfData proto.FrameType = 100 + iota
	pfEnd
	pfBlob
	pfAck
	pfDone
)

// Peer error codes (PeerResponse.Code).
const (
	codeVersion      = "version"
	codeHelloFirst   = "hello_first"
	codeNotAccepting = "not_accepting"
	codeDraining     = "draining"
	// codeDrainRefused: a mesh.drain could not drain or resume the
	// machine named (the message says why).
	codeDrainRefused = "drain_refused"
	// codeRefused: the node's accept rule does not take the job (SPEC §6.11).
	codeRefused = "refused"
	// codePauseRefused: the node takes a drain or resume only from the
	// machines its accept.pause_from names (SPEC §6.9).
	codePauseRefused = "pause_refused"
	// codeReserveRefused: the node refuses a reserve of all its CPUs or
	// memory, or more (SPEC §6.13).
	codeReserveRefused = "reserve_refused"
	codeBusy           = "busy"
	codeMaxJobs        = "max_jobs"
	codeUnknownJob     = "unknown_job"
	// codeNoReservation: the target holds no reservation for a job that
	// never started there (it expired, the target restarted): nothing of
	// it ran, so its origin places it again (SPEC §6.1). An older target
	// answers codeUnknownJob with the same words (reservationLost).
	codeNoReservation = "no_reservation"
	codeJobStarted    = "job_started"
	codeBadRequest    = "bad_request"
	codeInternal      = "internal"
	codeNoSlot        = "slot"
	// codeSlotsBusy: every workspace slot of the job's repository stayed
	// in use for SlotWait (SPEC §6.7): the node is full for that job, not
	// broken. A pause for the node's caches (SPEC §6.2) answers it too,
	// with the pause's words. An older target answers codeNoSlot with "no
	// free workspace slot" (or the pause's words) instead (slotsBusy).
	codeSlotsBusy = "slots_busy"
	codeDisk      = "disk_floor"
	codeNotLinked = "not_linked"
)

type peerError struct {
	Method string
	Code   string
	Msg    string
}

func (e *peerError) Error() string {
	if e.Msg == "" {
		return e.Method + ": " + e.Code
	}
	return e.Msg
}

// transportError marks a failure of the connection under a call: the
// stream could not be opened, or the request or its answer could not be
// written or read (EOF, reset, session closed). The peer did not answer;
// it says nothing of the job. A deadline or a canceled context is not one.
type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }

// transportFailure reports a failure of the connection to a node, never an
// answer of the node and never a job's own failure (a setup that failed, a
// tree that could not be sent): those carry no transportError, however their
// text reads.
func transportFailure(err error) bool {
	if err == nil || peerCode(err) != "" {
		return false
	}
	var tf *treeFailure
	if errors.As(err, &tf) {
		return false
	}
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	// A raw failure of a stream we wrote or read ourselves (a blob upload).
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, yamux.ErrSessionShutdown) || errors.Is(err, yamux.ErrStreamClosed) || errors.Is(err, yamux.ErrConnectionReset)
}

func peerCode(err error) string {
	var pe *peerError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

type rawPeerRequest struct {
	Method string          `json:"method"`
	JobID  string          `json:"job_id,omitempty"`
	Body   json.RawMessage `json:"body,omitempty"`
}

type rawPeerResponse struct {
	OK    bool            `json:"ok"`
	Error string          `json:"error,omitempty"`
	Code  string          `json:"code,omitempty"`
	Body  json.RawMessage `json:"body,omitempty"`
}

// Request bodies.
type admitBody struct {
	Origin   string            `json:"origin"`
	Alloc    proto.Resources   `json:"alloc"`
	Runtime  proto.RuntimeKind `json:"runtime"`
	Duration float64           `json:"duration_s,omitempty"` // estimate, origin seconds
	RepoID   string            `json:"repo_id,omitempty"`
	Owner    proto.Owner       `json:"owner"`
	Argv     []string          `json:"argv,omitempty"`
	// What the target's accept rule judges (SPEC §6.11): the job's
	// labels and --node pin. Facts says they are sent (an origin older
	// than that sends neither).
	Facts  bool              `json:"accept_facts,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	Node   string            `json:"node,omitempty"`
	// What decides whether the job lends there (SPEC §6.3): --firm, its
	// learned need, no Docker socket. An older origin sends none of them:
	// its jobs lend CPUs there and no memory.
	Firm       bool  `json:"firm,omitempty"`
	LearnedMem int64 `json:"learned_mem,omitempty"`
	NoDocker   bool  `json:"no_docker,omitempty"`
	// MemCurve: the job's family's use curve by age (proto.Estimate
	// .MemCurve, SPEC §6.3). An older origin sends none: its jobs are
	// booked by their own peak there.
	MemCurve []int64 `json:"mem_curve,omitempty"`
	// Rerun: the job may be started again when kran's lending ends it
	// (proto.JobSpec.MayBorrow, SPEC §6.3): only then may it be placed on
	// lent memory here. An older origin sends none: its jobs never are.
	Rerun bool `json:"rerun,omitempty"`
	// HoldLoan: the origin placed the job on room this node holds for a
	// class, lent to it (SPEC §6.12); HoldEvicted: how often a node ended
	// it for its class. An older origin sends neither: its jobs never get
	// held room.
	HoldLoan    bool `json:"hold_loan,omitempty"`
	HoldEvicted int  `json:"hold_evicted,omitempty"`
	// HoldEvictedRan: the longest run of an attempt a node ended for its
	// class (proto.Requirements.HoldEvictedRan); an older origin sends
	// none, and sends no job ended that often on loan.
	HoldEvictedRan float64 `json:"hold_evicted_ran,omitempty"`
	// WaitedS: how long the job has waited at its origin (seconds): for a
	// job of the target's hold class, when a final loan there yields to it
	// (lend_yield_grace). An older origin sends none: the target counts
	// from its first refusal.
	WaitedS float64 `json:"waited_s,omitempty"`
	// Priority: the job's queue priority (proto.JobSpec.Priority). A node
	// in a memory squeeze ends only a low-priority job that may be started
	// again (SPEC §6.3). An older origin sends none: its jobs are never
	// ended so.
	Priority proto.Priority `json:"priority,omitempty"`
	// Needs: what the job --needs (proto.Requirements.Needs). The target
	// refuses a job of the rootless-engine class it does not offer (SPEC
	// §6.15). An older origin sends none and never places such a job.
	Needs []string `json:"needs,omitempty"`
}

type slotAcquireBody struct {
	RepoID  string            `json:"repo_id"`
	Hint    string            `json:"hint"`
	Runtime proto.RuntimeKind `json:"runtime"`
}

type slotBody struct {
	Slot proto.SlotRef `json:"slot"`
}

type blobHeader struct {
	Hash string `json:"hash"`
	Size int64  `json:"size"`
}

type blobAck struct {
	Hash  string `json:"hash"`
	Error string `json:"error,omitempty"`
}

type jobStartBody struct {
	Spec    proto.JobSpec     `json:"spec"`
	Slot    proto.SlotRef     `json:"slot"`
	Runtime proto.RuntimeKind `json:"runtime"`
	Alloc   proto.Resources   `json:"alloc"`
	Origin  string            `json:"origin"`
}

type jobAttachBody struct {
	Offset int64 `json:"offset"`
}

// jobCancelResult answers job.cancel. Released: the job never started
// here and no job.start can start it any more, so the origin may run it
// elsewhere. Started: it started here and is being stopped. Neither (an
// older target): nothing is certain.
type jobCancelResult struct {
	Released bool `json:"released,omitempty"`
	Started  bool `json:"started,omitempty"`
}

type jobSignalBody struct {
	Signal string `json:"signal"`
}

// peerStatus is what metrics.subscribe streams.
type peerStatus struct {
	Info     proto.NodeInfo    `json:"info"`
	Metrics  proto.NodeMetrics `json:"metrics"`
	Capacity proto.Resources   `json:"capacity"` // after reserve
	Reserve  proto.Resources   `json:"reserve"`
	Accepts  bool              `json:"accepts"`
	Draining bool              `json:"draining"`
	// Who drained it and when (proto.NodeState.DrainedBy).
	DrainedBy string    `json:"drained_by,omitempty"`
	DrainedAt time.Time `json:"drained_at,omitempty"`
	Degraded  string    `json:"degraded,omitempty"`
	// Who set Reserve and when (proto.NodeState.ReserveBy, SPEC §6.13).
	ReserveBy string    `json:"reserve_by,omitempty"`
	ReserveAt time.Time `json:"reserve_at,omitempty"`
	// AcceptRule: what this node takes from others (SPEC §6.11).
	AcceptRule *proto.AcceptRule `json:"accept_rule,omitempty"`
	MaxJobs    int               `json:"max_jobs,omitempty"`
	// HoldInUse: what the jobs of this node's hold class booked here
	// (SPEC §6.12).
	HoldInUse *proto.Resources `json:"hold_in_use,omitempty"`
	// Unread: what this daemon has not read once since it started
	// (proto.NodeState.Unread, SPEC §6.3, "the first reading").
	Unread []string `json:"unread,omitempty"`
	// The node's own scheduler totals (its local jobs and admitted
	// guests); AllocatedJobs lists what Allocated counts.
	Allocated     proto.Resources `json:"allocated"`
	AllocatedJobs []string        `json:"allocated_jobs"`
	Running       int             `json:"running"`
	Free          proto.Resources `json:"free"`
	// FreeByRuntime: the node's own room per runtime with memory of its
	// own (proto.NodeState.FreeByRuntime). An origin places by its own
	// view of the node; this is what the node would admit.
	FreeByRuntime map[proto.RuntimeKind]proto.Resources `json:"free_by_runtime,omitempty"`
	Guests        []proto.JobRef                        `json:"guests,omitempty"`
	// MeasuredBooking: proto.NodeState.MeasuredBooking (SPEC §6.6).
	MeasuredBooking bool `json:"measured_booking,omitempty"`
	// InUse: what this node's kran jobs use now (proto.NodeState.InUse);
	// absent from an older node.
	InUse *proto.Resources `json:"in_use,omitempty"`
	// Slots: the node's workspace slots (proto.NodeState.Slots, SPEC §6.7).
	Slots *proto.SlotState `json:"slots,omitempty"`
	// Lends, Booked, AskLimit: what this node lends, its jobs' bookings
	// and the bound on their asks (proto.NodeState, SPEC §6.3); absent from
	// an older node.
	Lends    []string         `json:"lends,omitempty"`
	Booked   *proto.Resources `json:"booked,omitempty"`
	AskLimit *proto.Resources `json:"ask_limit,omitempty"`
	// CPULend: proto.NodeState.CPULend (SPEC §6.3); absent from an older
	// node: the old figures.
	CPULend *proto.CPULend `json:"cpu_lend,omitempty"`
	// IOGate: proto.NodeState.IOGate (SPEC §6.3); absent from an older
	// node or one with the gate off: no limit.
	IOGate *proto.IOGate `json:"io_gate,omitempty"`
	// MemByUse: proto.NodeState.MemByUse (SPEC §6.3); absent from an
	// older node, whose memory lending no scheduler of this version uses.
	MemByUse bool `json:"mem_by_use,omitempty"`
	// BookedByAsk: proto.NodeState.BookedByAsk; absent from an older node.
	BookedByAsk *proto.Resources `json:"booked_by_ask,omitempty"`
	// EvictedToday, RuntimeOOMToday: proto.NodeState's.
	EvictedToday    int `json:"evicted_today,omitempty"`
	RuntimeOOMToday int `json:"runtime_oom_today,omitempty"`
	OwnCapToday     int `json:"own_cap_today,omitempty"`
	// LoopbackRefusal: proto.NodeState's (SPEC §6.14).
	LoopbackRefusal *proto.LoopbackRefusal `json:"loopback_refusal,omitempty"`
	// RootlessEngine: proto.NodeState's (SPEC §6.15); absent from an older
	// node or one whose owner did not opt in: it does not offer the need.
	RootlessEngine *proto.RootlessEngine `json:"rootless_engine,omitempty"`
	// HoldLoans, KnowsHoldLoans: proto.NodeState's (SPEC §6.12).
	HoldLoans      *proto.HoldLoans `json:"hold_loans,omitempty"`
	KnowsHoldLoans bool             `json:"knows_hold_loans,omitempty"`
	// Allocs are the remote jobs running here (for live usage).
	Allocs []allocInfo `json:"allocs,omitempty"`
}

type allocInfo struct {
	JobID   string           `json:"job_id"`
	Origin  string           `json:"origin"`
	Res     proto.Resources  `json:"res"`
	Running bool             `json:"running"`
	Live    *proto.Resources `json:"live,omitempty"` // current usage of a running job
}

// peerConn wraps a stream with a line reader and a write lock.
type peerConn struct {
	net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
	buf []byte
	// stdinWindow is what the target announced for a job stream (0: no
	// input flow control).
	stdinWindow int64
}

func newPeerConn(c net.Conn) *peerConn {
	return &peerConn{Conn: c, r: bufio.NewReaderSize(c, 64<<10)}
}

const maxLine = 64 << 20 // responses: a sync plan lists every missing hash

// maxRequestLine bounds a request envelope (job.start carries argv and env,
// which the OS caps at a few MiB anyway).
const maxRequestLine = 16 << 20

// maxPeerStreams bounds the streams one peer session has in service.
const maxPeerStreams = 512

func (c *peerConn) writeJSON(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.Conn.Write(append(b, '\n'))
	return err
}

func (c *peerConn) readJSON(v any) error { return c.readJSONLimit(v, maxLine) }

// readJSONLimit reads one JSON line of at most max bytes.
func (c *peerConn) readJSONLimit(v any, max int) error {
	var line []byte
	for {
		chunk, err := c.r.ReadSlice('\n')
		line = append(line, chunk...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
		if len(line) > max {
			return errors.New("peer line too long")
		}
	}
	return json.Unmarshal(line, v)
}

func (c *peerConn) writeFrame(t proto.FrameType, p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return proto.WriteFrame(c.Conn, t, p)
}

func (c *peerConn) writeJSONFrame(t proto.FrameType, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(t, b)
}

// readFrame returns a payload valid until the next readFrame.
func (c *peerConn) readFrame() (proto.FrameType, []byte, error) {
	t, p, err := proto.ReadFrame(c.r, c.buf)
	if err != nil {
		return 0, nil, err
	}
	if cap(p) > cap(c.buf) {
		c.buf = p[:0]
	}
	return t, p, nil
}

func (c *peerConn) respond(body any) error {
	return c.writeJSON(proto.PeerResponse{OK: true, Body: body})
}

func (c *peerConn) fail(code string, format string, args ...any) error {
	return c.writeJSON(proto.PeerResponse{OK: false, Code: code, Error: fmt.Sprintf(format, args...)})
}

// connDeadlineSlack is how much later than its context a call's stream
// deadline falls.
const connDeadlineSlack = 2 * time.Second

// call opens a stream, sends the request and reads the response. On success
// the stream is returned open (streaming methods continue on it); the caller
// closes it. ctx bounds the request/response exchange only.
func peerCall(ctx context.Context, s transport.Session, method, jobID string, body any, out any) (*peerConn, error) {
	c, err := s.Open(ctx)
	if err != nil {
		if ctx.Err() == nil {
			err = &transportError{err}
		}
		return nil, fmt.Errorf("%s: open stream: %w", method, err)
	}
	pc := newPeerConn(c)
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Unix(1, 0)) })
	defer stop()
	if dl, ok := ctx.Deadline(); ok {
		// A little after the context's own: a step that runs out its time
		// is then the context's deadline (typed so), never the stream's
		// timeout racing it.
		c.SetDeadline(dl.Add(connDeadlineSlack))
	} else {
		c.SetDeadline(time.Now().Add(30 * time.Second))
	}
	// The exchange runs aside so that the call ends with ctx even when a
	// write is stuck on a stalled link: yamux then waits for the
	// connection itself and ignores the stream's deadline.
	type answer struct {
		resp rawPeerResponse
		err  error
	}
	ch := make(chan answer, 1)
	go func() {
		var a answer
		if err := pc.writeJSON(proto.PeerRequest{Method: method, JobID: jobID, Body: body}); err != nil {
			a.err = fmt.Errorf("%s: send: %w", method, &transportError{err})
		} else if err := pc.readJSON(&a.resp); err != nil {
			a.err = fmt.Errorf("%s: read answer: %w", method, &transportError{err})
		}
		ch <- a
	}()
	var a answer
	select {
	case a = <-ch:
	case <-ctx.Done():
		go func() { <-ch; c.Close() }()
		c.Close()
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
	if a.err == nil {
		a.err = a.resp.decode(method, out)
	}
	if a.err != nil {
		c.Close()
		return nil, ctxErr(ctx, a.err)
	}
	if !stop() {
		c.Close()
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
	c.SetDeadline(time.Time{})
	return pc, nil
}

func (c *peerConn) readResponse(method string, out any) error {
	var resp rawPeerResponse
	if err := c.readJSON(&resp); err != nil {
		return fmt.Errorf("%s: read answer: %w", method, err)
	}
	return resp.decode(method, out)
}

// decode turns an answer into its error or fills out from its body.
func (resp rawPeerResponse) decode(method string, out any) error {
	if !resp.OK {
		return &peerError{Method: method, Code: resp.Code, Msg: resp.Error}
	}
	if out != nil && len(resp.Body) > 0 && string(resp.Body) != "null" {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return fmt.Errorf("%s: decode answer: %w", method, err)
		}
	}
	return nil
}

func ctxErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("%w (%v)", ctx.Err(), err)
	}
	return err
}

// oneShot performs a request without a stream phase.
func peerOneShot(ctx context.Context, s transport.Session, method, jobID string, body any, out any) error {
	pc, err := peerCall(ctx, s, method, jobID, body, out)
	if err != nil {
		return err
	}
	pc.Close()
	return nil
}

// frameWriter streams bytes as pfData frames.
type frameWriter struct{ c *peerConn }

func (w frameWriter) Write(p []byte) (int, error) {
	n := 0
	for len(p) > 0 {
		k := len(p)
		if k > 256<<10 {
			k = 256 << 10
		}
		if err := w.c.writeFrame(pfData, p[:k]); err != nil {
			return n, err
		}
		n += k
		p = p[k:]
	}
	return n, nil
}

// frameReader reads pfData frames until pfEnd.
type frameReader struct {
	c    *peerConn
	cur  []byte
	done bool
}

func (r *frameReader) Read(p []byte) (int, error) {
	for len(r.cur) == 0 {
		if r.done {
			return 0, io.EOF
		}
		t, b, err := r.c.readFrame()
		if err != nil {
			return 0, err
		}
		switch t {
		case pfData:
			r.cur = b
		case pfEnd:
			r.done = true
		default:
			return 0, fmt.Errorf("unexpected frame %d in data stream", t)
		}
	}
	n := copy(p, r.cur)
	r.cur = r.cur[n:]
	return n, nil
}

// drain consumes the rest of the data frames (after an early failure) so
// the stream stays in sync.
func (r *frameReader) drain() error {
	r.cur = nil
	for !r.done {
		t, _, err := r.c.readFrame()
		if err != nil {
			return err
		}
		switch t {
		case pfEnd:
			r.done = true
		case pfData:
		default:
			return fmt.Errorf("unexpected frame %d in data stream", t)
		}
	}
	return nil
}

func protocolString() string {
	return strconv.Itoa(proto.ProtocolMajor) + "." + strconv.Itoa(proto.ProtocolMinor)
}

// compatibleProtocol checks the major version of a peer's protocol string.
func compatibleProtocol(p string) bool {
	major, _, _ := strings.Cut(p, ".")
	return major == strconv.Itoa(proto.ProtocolMajor)
}
