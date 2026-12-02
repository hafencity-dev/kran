package scheduler

import (
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job that waits for a VM's disk below the floor is told what holds the
// disk where the node read it (SPEC §6.2): the three largest, by name and
// size, so that whoever reads kran status knows what to remove. Without
// the node's reading the reason is the old one, word for word.
func TestWaitingForDiskNamesTheLargestHolders(t *testing.T) {
	full := func(holders []proto.DiskHolder) proto.NodeState {
		n := macbookTemp(t0, proto.MemLevelNormal)
		rm := n.Metrics.Runtimes[proto.RuntimeContainer]
		in := *rm.Inside
		in.DiskFree, in.DiskTotal = 10416128000, 160*gib // 9.7 GiB
		rm.Inside = &in
		n.Metrics.Runtimes[proto.RuntimeContainer] = rm
		rts := append([]proto.Runtime(nil), n.Info.Runtimes...)
		for i := range rts {
			if rts[i].Kind == proto.RuntimeContainer {
				rts[i].DiskHolders = holders
			}
		}
		n.Info.Runtimes = rts
		return n
	}
	holders := []proto.DiskHolder{
		{Name: "Docker images", Bytes: 38_400_000_000, Items: 10},
		{Name: "kran-cache", Bytes: 24_720_000_000},
		{Name: "Docker build cache", Bytes: 21_300_000_000, Items: 179},
	}
	for _, tc := range []struct {
		name    string
		holders []proto.DiskHolder
		want    string
	}{
		{"with the node's reading", holders, "Linux VM's disk almost full (9.7 GiB free; the largest holders: Docker images 35.8 GiB (10), kran-cache 23.0 GiB, Docker build cache 19.8 GiB (179))"},
		{"without", nil, "Linux VM's disk almost full (9.7 GiB free)"},
	} {
		clk := &fakeClock{t0}
		s := schedAt(t, clk, "here", smallOrigin(t0), full(tc.holders))
		pending(t, s.Submit(newJob("c", "a", 2, 2*gib, 600, onNode("there"))))
		if r := reason(s, "c"); !strings.Contains(r, tc.want) {
			t.Errorf("%s: reason %q lacks %q", tc.name, r, tc.want)
		}
	}
	// The node's own admission says the same.
	st := full(holders)
	st.Info.Name = "there"
	ts := New(Options{Origin: "there", Now: (&fakeClock{t0}).Now, Logf: t.Logf}).(*sched)
	ts.UpdateNode(st)
	if _, err := ts.Admit(newJob("d", "a", 2, 2*gib, 600), proto.RuntimeContainer); err == nil || !strings.Contains(err.Error(), "the largest holders: Docker images") {
		t.Fatalf("admit: %v", err)
	}
}
