package daemon

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// nodeWatch writes one log line for every change of a node's runtime
// availability or link state, and keeps the last change of each kind per
// node (NodeState.RuntimeChanged, NodeState.LinkChanged). It is fed the
// node states the daemon already builds (every peer poll and status, this
// node's own every metrics interval), so a state that stays the same writes
// nothing however often it is read.
//
// Without it a node dropping out of placement for a quarter of an hour
// left no trace in the log: nobody could say afterwards whether the
// machine's own probe of Docker flipped or the link did.
//
// A first reading is only a baseline. The exceptions: a runtime that is
// unavailable on first reading says so once (the reason it is not offered
// is the line to read after a daemon start), and the first reading of a
// link says nothing (every peer starts not connected; the peers: lines
// already say why one never connects).
type nodeWatch struct {
	logf func(format string, args ...any)
	now  func() time.Time

	mu    sync.Mutex
	nodes map[string]*watchedNode
}

type watchedNode struct {
	runtimes map[string]*watchedRuntime // by kind/os/arch
	link     *watchedLink
	// lastRuntime, lastLink: the last change, as NodeState carries it.
	lastRuntime, lastLink *proto.StateChange
}

type watchedRuntime struct {
	label     string // "runtime container/linux"
	available bool
	reason    string // the latest reason read; the line of a recovery quotes it
	since     time.Time
	// gone: the node's list of runtimes no longer has it (a Linux node
	// leaves a container runtime it never used out of the list while
	// Docker is down); since is when it left.
	gone bool
}

type watchedLink struct {
	connected bool
	since     time.Time
	address   string // the address of the last session (kept after it ends)
	reason    string // why it is not connected, the latest read
}

func newNodeWatch(logf func(string, ...any), now func() time.Time) *nodeWatch {
	return &nodeWatch{logf: logf, now: now, nodes: map[string]*watchedNode{}}
}

// observe takes one reading of a node. addrs are the addresses the daemon
// dials it at (the failed ones of a link that was never up).
func (w *nodeWatch) observe(ns proto.NodeState, addrs []string) {
	name := ns.Info.Name
	if name == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// Read under the lock: readings of one node arrive in the order they
	// take it, so a duration is never negative.
	now := w.now()
	n := w.nodes[name]
	if n == nil {
		n = &watchedNode{runtimes: map[string]*watchedRuntime{}}
		w.nodes[name] = n
	}
	w.observeRuntimes(n, ns, now)
	if !ns.Self {
		w.observeLink(n, ns, addrs, now)
	}
}

func (w *nodeWatch) observeRuntimes(n *watchedNode, ns proto.NodeState, now time.Time) {
	name := ns.Info.Name
	if len(ns.Info.Runtimes) == 0 {
		return // no status yet: nothing is said about the runtimes
	}
	seen := map[string]bool{}
	for _, rt := range ns.Info.Runtimes {
		// By kind and OS, not arch: while Docker is down the container
		// runtime's arch falls back to the daemon's own, so a key with it
		// would read the drop as a new runtime and the recovery as another.
		key := fmt.Sprintf("%s/%s", rt.Kind, rt.OS)
		seen[key] = true
		reason := oneLine(rt.Reason)
		st := n.runtimes[key]
		label := "runtime " + key
		switch {
		case st == nil:
			n.runtimes[key] = &watchedRuntime{label: label, available: rt.Available, reason: reason, since: now}
			if !rt.Available {
				w.runtimeChange(n, name, now, "%s available false on first reading%s", label, because(reason))
			}
		case st.gone:
			was := now.Sub(st.since)
			st.gone, st.available, st.reason, st.since = false, rt.Available, reason, now
			w.runtimeChange(n, name, now, "%s reported again, available %v%s (was not reported for %s)", label, rt.Available, because(reason), dur(was))
		case st.available != rt.Available:
			was := now.Sub(st.since)
			prev := st.reason
			st.available, st.reason, st.since = rt.Available, reason, now
			if rt.Available {
				w.runtimeChange(n, name, now, "%s available false -> true (was unavailable for %s%s)", label, dur(was), because(prev))
			} else {
				w.runtimeChange(n, name, now, "%s available true -> false%s (was available for %s)", label, because(reason), dur(was))
			}
		default:
			// The reason alone changing (another words of the same Docker
			// error) is no change of state: no line.
			st.reason = reason
		}
	}
	for key, st := range n.runtimes {
		if seen[key] || st.gone {
			continue
		}
		state := "unavailable"
		if st.available {
			state = "available"
		}
		was := now.Sub(st.since)
		st.gone, st.since = true, now
		w.runtimeChange(n, name, now, "%s no longer reported (was %s for %s)", st.label, state, dur(was))
	}
}

func (w *nodeWatch) observeLink(n *watchedNode, ns proto.NodeState, addrs []string, now time.Time) {
	name := ns.Info.Name
	up := ns.Link.Connected
	reason := oneLine(ns.Reason)
	if !up && ns.Status != proto.NodeOffline {
		reason = ""
	}
	l := n.link
	if l == nil {
		n.link = &watchedLink{connected: up, since: now, address: ns.Link.Address, reason: reason}
		return
	}
	if up {
		l.address = ns.Link.Address
	}
	if l.connected == up {
		if !up && reason != "" {
			l.reason = reason
		}
		return
	}
	was := now.Sub(l.since)
	if up {
		prev := l.reason
		l.connected, l.since, l.reason = true, now, ""
		w.linkChange(n, name, now, "link not connected -> connected, address %s (was not connected for %s%s)", l.address, dur(was), because(prev))
		return
	}
	l.connected, l.since, l.reason = false, now, reason
	addr := l.address
	if addr == "" {
		addr = strings.Join(addrs, ", ")
	}
	w.linkChange(n, name, now, "link connected -> not connected, address %s%s (was connected for %s)", addr, because(reason), dur(was))
}

func (w *nodeWatch) runtimeChange(n *watchedNode, node string, now time.Time, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	n.lastRuntime = &proto.StateChange{At: now.UTC(), Why: msg}
	w.logf("nodes: %s: %s", node, msg)
}

func (w *nodeWatch) linkChange(n *watchedNode, node string, now time.Time, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	n.lastLink = &proto.StateChange{At: now.UTC(), Why: msg}
	w.logf("nodes: %s: %s", node, msg)
}

// last returns the last runtime and link change seen of a node (nil: none).
func (w *nodeWatch) last(node string) (runtime, link *proto.StateChange) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.nodes[node]
	if n == nil {
		return nil, nil
	}
	return n.lastRuntime, n.lastLink
}

// forget drops everything known of a node (a peer that was unlinked): a
// node linked again later starts from a first reading.
func (w *nodeWatch) forget(node string) {
	w.mu.Lock()
	delete(w.nodes, node)
	w.mu.Unlock()
}

// annotate sets NodeState.RuntimeChanged and LinkChanged.
func (w *nodeWatch) annotate(ns *proto.NodeState) {
	ns.RuntimeChanged, ns.LinkChanged = w.last(ns.Info.Name)
}

// because is ": <reason>" or "" for none.
func because(reason string) string {
	if reason == "" {
		return ""
	}
	return ": " + reason
}

// maxWhy bounds a reason in a log line and in NodeState (a Docker error
// can run to a whole paragraph).
const maxWhy = 300

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxWhy {
		s = string(r[:maxWhy-1]) + "…"
	}
	return s
}

// dur is a duration as the log shows it ("16m35s", "3h12m5s", "250ms").
func dur(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}
