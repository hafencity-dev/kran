package proto

import "testing"

// The way out is said only for a node that reads short, runs nothing and
// counts containers jobs created, while jobs wait for memory.
func TestShortHostWayOut(t *testing.T) {
	node := func() NodeState {
		return NodeState{Info: NodeInfo{Name: "mbt"}, Status: NodeOnline,
			RuntimeGuard: map[RuntimeKind]string{RuntimeContainer: GuardHostShort},
			Metrics: NodeMetrics{Runtimes: map[RuntimeKind]RuntimeMetrics{RuntimeContainer: {OthersUsed: 2400 << 20,
				Others: []OtherContainer{{Name: "pg-a", Counted: 1 << 30}, {Name: "pg-b", Counted: 3 << 30}, {Name: "pg-c", Counted: 2 << 30}, {Name: "pg-d", Counted: 500 << 20}}}}}}
	}
	waiting := State{Jobs: []Job{{State: JobQueued, WaitFor: WaitMemory}, {State: JobQueued, WaitFor: WaitMemory}, {State: JobQueued, WaitFor: WaitCPUs}}}
	want := "runs no job and reads short of memory while 2 jobs wait for memory; 4 containers jobs created hold 2.3 GiB there and count up to their peaks (pg-b, pg-c, pg-a and 1 more): the tool that created them collects them, or stopping them frees that room (kran forgets a stopped container within 30 s)"
	if got := waiting.ShortHostWayOut(node()); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	for _, c := range []struct {
		name string
		st   State
		mut  func(*NodeState)
	}{
		{"a job runs there", waiting, func(n *NodeState) { n.Running = 1 }},
		{"not short", waiting, func(n *NodeState) {
			n.RuntimeGuard = map[RuntimeKind]string{RuntimeContainer: "not measured from inside"}
		}},
		{"no containers", waiting, func(n *NodeState) { n.Metrics.Runtimes = nil }},
		{"offline", waiting, func(n *NodeState) { n.Status = NodeOffline }},
		{"nothing waits for memory", State{Jobs: []Job{{State: JobQueued, WaitFor: WaitCPUs}}}, func(*NodeState) {}},
	} {
		n := node()
		c.mut(&n)
		if got := c.st.ShortHostWayOut(n); got != "" {
			t.Errorf("%s: %q, want nothing", c.name, got)
		}
	}
}
