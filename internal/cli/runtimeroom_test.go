package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status says what a job of each kind gets on a node whose container
// runtime has memory of its own, and stays as it was for every other node.
func TestStatusShowsRoomPerRuntime(t *testing.T) {
	const gib = int64(1) << 30
	st := &proto.State{Nodes: []proto.NodeState{
		{Status: proto.NodeOnline, Accepts: true, Self: true, Running: 1,
			Info: proto.NodeInfo{Name: "plain", OS: "linux", CPUs: 20, MemTotal: 128 * gib, Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "linux", CPUs: 20, Mem: 128 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 20, Mem: 128 * gib, Available: true},
			}},
			Free: proto.Resources{CPUs: 12, Mem: 40 * gib}},
		{Status: proto.NodeOnline, Accepts: true, Running: 2,
			Info: proto.NodeInfo{Name: "withvm", OS: "darwin", CPUs: 28, MemTotal: 96 * gib, Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", CPUs: 28, Mem: 96 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 24, Mem: 40 * gib, Available: true},
			}},
			Free:          proto.Resources{CPUs: 8, Mem: 600 << 20},
			FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 6, Mem: 21 * gib}}},
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	var plain, withvm string
	for _, l := range strings.Split(out.String(), "\n") {
		switch {
		case strings.HasPrefix(l, "plain"):
			plain = l
		case strings.HasPrefix(l, "withvm"):
			withvm = l
		}
	}
	if want := "12 of 20 cpus free · 40.0 GiB of 128.0 GiB mem free · 1 running"; !strings.Contains(plain, want) || strings.Contains(plain, "VM") {
		t.Errorf("a node without a runtime of its own memory must read as before\n got %q\nwant it to contain %q and no VM", plain, want)
	}
	if want := "8 of 28 cpus free · 600.0 MiB of 96.0 GiB mem free · Linux VM: 6 of 24 cpus, 21.0 GiB of 40.0 GiB mem free · 2 running"; !strings.Contains(withvm, want) {
		t.Errorf("room per runtime missing\n got %q\nwant it to contain %q", withvm, want)
	}
}
