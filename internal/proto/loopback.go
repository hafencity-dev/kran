package proto

import "time"

// The readings of how a closed loopback port answers (SPEC §6.14).
const (
	LoopbackOK      = "ok"      // the connect was refused
	LoopbackHangs   = "hangs"   // no answer within the probe's deadline
	LoopbackUnknown = "unknown" // anything else, no reading yet, or an older node
)

// LoopbackRecheck bounds a reading taken on demand (PeerNodeLoopback, the
// origin's own): the probe's two connects of at most 2 s each, and room.
const LoopbackRecheck = 10 * time.Second

// LoopbackRefusal is how a closed port on a node's own loopback answered
// the daemon's probe (NodeState.LoopbackRefusal, SPEC §6.14): State and MS
// are 127.0.0.1's, IPv6 is ::1's. Only a job that asks for it (kran run
// --needs loopback-refusal) is placed by it: never where State is "hangs".
type LoopbackRefusal struct {
	State string          `json:"state"`
	MS    float64         `json:"ms"` // how long the answer, or the wait for one, took
	IPv6  LoopbackReading `json:"ipv6"`
	// WSL: the node's Linux kernel is a WSL one.
	WSL bool      `json:"wsl,omitempty"`
	At  time.Time `json:"at"` // when it was read, by the node's clock
}

// LoopbackWords is the node's reading in words, as the answering machine
// shows it: "here" on its own line, the node's name on any other.
func (n NodeState) LoopbackWords() string {
	where := "on " + n.Info.Name
	if n.Self {
		where = "here"
	}
	return n.LoopbackRefusal.Words(where)
}

// LoopbackReading is one address's answer.
type LoopbackReading struct {
	State string  `json:"state"`
	MS    float64 `json:"ms"`
}

// Reading is 127.0.0.1's state; unknown without a reading.
func (r *LoopbackRefusal) Reading() string {
	if r == nil || r.State == "" {
		return LoopbackUnknown
	}
	return r.State
}

// Words is the one clause kran says about a node whose closed 127.0.0.1
// ports do not refuse, with where naming the node ("here", "on pc"); ""
// for every other reading. On a WSL kernel it says so and that mirrored
// networking does this: an inference, the networking mode is not read. It
// says of ::1 only what was read.
func (r *LoopbackRefusal) Words(where string) string {
	if r.Reading() != LoopbackHangs {
		return ""
	}
	s := "closed 127.0.0.1 ports do not refuse " + where
	if r.WSL {
		s += " (a WSL kernel; this is what mirrored networking does)"
	}
	s += ": tests that expect a refusal wait about two minutes"
	switch r.IPv6.State {
	case LoopbackOK:
		s += "; ::1 refuses"
	case LoopbackHangs:
		s += "; ::1 does not refuse either"
	}
	return s
}
