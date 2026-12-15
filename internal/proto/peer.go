package proto

// Peer protocol (SPEC §8.3). Every yamux stream starts with one JSON line:
// a PeerRequest. The responder answers with one JSON line PeerResponse, after
// which the stream carries method-specific data (documented per method in
// internal/transport and internal/daemon). The details live there; the
// types here are the stable envelope.

type PeerRequest struct {
	Method string `json:"method"`
	JobID  string `json:"job_id,omitempty"`
	Body   any    `json:"body,omitempty"`
}

type PeerResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"` // machine-readable error code, e.g. "disk_floor", "slot_busy", "version"
	Body  any    `json:"body,omitempty"`
}

type Hello struct {
	Node     NodeInfo `json:"node"`
	Protocol string   `json:"protocol"` // "major.minor"
	Peers    []string `json:"peers,omitempty"`
	// ConfirmPromotion reports that this daemon holds same-run replacement
	// inbound sessions pending until the peer sends its first post-hello
	// stream, so a dialer may safely validate a direct-LAN candidate while
	// keeping the existing link alive. Older peers omit this (false).
	ConfirmPromotion bool `json:"confirm_promotion,omitempty"`
}

// Peer method names.
const (
	PeerHello            = "hello"
	PeerMetricsSubscribe = "metrics.subscribe"
	PeerSlotAcquire      = "slot.acquire"
	PeerSlotDiff         = "slot.diff"
	PeerBlobPut          = "blob.put"
	PeerSlotCommit       = "slot.commit"
	PeerSlotRelease      = "slot.release"
	PeerJobStart         = "job.start"
	PeerJobAttach        = "job.attach"
	PeerJobHeartbeat     = "job.heartbeat"
	PeerJobSignal        = "job.signal"
	PeerJobResize        = "job.resize"
	PeerJobCancel        = "job.cancel"
	PeerMeshPeers        = "mesh.peers"
	PeerAdmit            = "admit" // ask target to reserve resources for a job (two-phase admission)
	// PeerNodeDrain asks the peer to drain or resume ITSELF (body
	// {"on": bool}); it answers {"draining", "drained_by", "drained_at"}.
	// Any linked machine may ask. An older peer answers code bad_request
	// (unknown method).
	PeerNodeDrain = "node.drain"
	// PeerMeshNodes asks the peer for the machines it links directly, as
	// it sees them ([]NodeState; never the machines it sees through
	// others). PeerMeshDrain (body {"on", "node"}) asks it to drain or
	// resume one of them on the asker's behalf (one hop, never further).
	// An older peer answers code bad_request (unknown method) to both.
	PeerMeshNodes = "mesh.nodes"
	PeerMeshDrain = "mesh.drain"
	// PeerMeshJobs asks the peer for its own running and waiting jobs, as
	// its kran status shows them, and for those of the origins it links
	// directly as it shows them (MeshJobsAnswer.Linked; never what it sees
	// through others, never the jobs it runs as a target from its own
	// records). The asker only shows them. An older peer answers code
	// bad_request (unknown method).
	PeerMeshJobs = "mesh.jobs"
	// PeerNodeReserve asks the peer to set ITS OWN reserve (body {"cpus",
	// "mem", "clear"}, SPEC §6.13); it answers with its ReserveResult.
	// PeerMeshReserve (body {"node", "cpus", "mem", "clear"}) asks it to
	// do that for a machine it links, on the asker's behalf (one hop). Who
	// may is accept.pause_from, as for a drain. An older peer answers code
	// bad_request (unknown method).
	PeerNodeReserve = "node.reserve"
	// PeerNodeTrim asks the peer to run its own trim pass now (body
	// TrimRequest; it answers a TrimResult): its idle workspaces, finished
	// job spool over its budget and blobs over their cap, never a volume
	// or an image (SPEC §6.2). Who may is accept.pause_from, as for a
	// drain. An older peer answers code bad_request (unknown method).
	PeerNodeTrim = "node.trim"
	// PeerNodeLoopback asks the peer to read its closed loopback ports
	// again now (no body; it answers its LoopbackRefusal, SPEC §6.14),
	// bounded by LoopbackRecheck: the origin asks before it fails a job
	// that --needs loopback-refusal on the peer's last reading. An older
	// peer answers code bad_request (unknown method).
	PeerNodeLoopback = "node.loopback"
	// PeerNodeTrimLeft asks the peer to remove the containers jobs left
	// behind there (body TrimLeftRequest; it answers a TrimLeftResult; SPEC
	// §6.8). Who may is accept.pause_from, as for a drain. An older peer
	// answers code bad_request (unknown method), so it never runs another
	// trim in its place.
	PeerNodeTrimLeft = "node.trim_left"
	PeerMeshReserve  = "mesh.reserve"
	// the peer's current time (body {"time"}), to measure the
	// clock offset over the live session.
	PeerClock = "clock"
	// PeerNodeRestarting: a daemon that stops on purpose (a restart, an
	// upgrade) tells each connected peer, before it closes the session,
	// that it will be back (body NodeRestarting). The peer does not count
	// it lost for the hold, and holds the leases of the jobs it runs for
	// it (SPEC §6.2). An older peer answers code bad_request (unknown
	// method), which the sender ignores.
	PeerNodeRestarting = "node.restarting"
)

// NodeRestarting is the body of PeerNodeRestarting: the daemon is back
// within HoldMillis, or its jobs are given up.
type NodeRestarting struct {
	HoldMillis int64 `json:"hold_ms"`
}

// MeshJobsMax bounds the jobs one mesh.jobs answer carries: the placed
// ones first, then the waiting ones in their queue order.
const MeshJobsMax = 1000

// MeshJobsAnswer answers mesh.jobs. More counts the active jobs left out
// over MeshJobsMax.
//
// Linked are the running and waiting jobs of the origins the answering
// machine links directly, as it shows them itself (its own mesh_jobs that
// carry no Via; never what it sees through others), so an asker sees the
// jobs of every machine it sees, one hop further, as with mesh.nodes. At
// most MeshJobsMax; LinkedMore counts, per origin, the ones left out
// there. An older peer sends neither; an older asker ignores them.
type MeshJobsAnswer struct {
	Jobs       []Job          `json:"jobs"`
	More       int            `json:"more,omitempty"`
	Linked     []MeshJob      `json:"linked,omitempty"`
	LinkedMore map[string]int `json:"linked_more,omitempty"`
}
