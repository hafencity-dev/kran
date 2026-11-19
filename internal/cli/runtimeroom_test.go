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
	vm := func(name string) proto.NodeState {
		return proto.NodeState{Status: proto.NodeOnline, Accepts: true, Running: 2,
			Info: proto.NodeInfo{Name: name, OS: "darwin", CPUs: 16, MemTotal: 64 * gib, Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", CPUs: 16, Mem: 64 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 8, Mem: 16 * gib, Available: true},
			}},
			Free:          proto.Resources{CPUs: 4, Mem: 2 * gib},
			FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 6, Mem: 12 * gib}}}
	}
	guarded := vm("guarded")
	guarded.FreeByRuntime = map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 4, Mem: 2 * gib}}
	guarded.RuntimeGuard = map[proto.RuntimeKind]string{proto.RuntimeContainer: "not measured from inside"}
	st := &proto.State{Nodes: []proto.NodeState{
		{Status: proto.NodeOnline, Accepts: true, Self: true, Running: 1,
			Info: proto.NodeInfo{Name: "plain", OS: "linux", CPUs: 16, MemTotal: 64 * gib, Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "linux", CPUs: 16, Mem: 64 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 16, Mem: 64 * gib, Available: true},
			}},
			Free: proto.Resources{CPUs: 12, Mem: 40 * gib}},
		vm("withvm"), guarded,
	}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	line := map[string]string{}
	for _, l := range strings.Split(out.String(), "\n") {
		if name, _, ok := strings.Cut(l, " "); ok {
			line[name] = l
		}
	}
	if want := "12 of 16 cpus free · 40.0 GiB of 64.0 GiB mem free · 1 running"; !strings.Contains(line["plain"], want) || strings.Contains(line["plain"], "VM") {
		t.Errorf("a node without a runtime of its own memory must read as before\n got %q\nwant it to contain %q and no VM", line["plain"], want)
	}
	if want := "4 of 16 cpus free · 2.0 GiB of 64.0 GiB mem free · Linux VM: 6 of 8 cpus, 12.0 GiB of 16.0 GiB mem free · 2 running"; !strings.Contains(line["withvm"], want) {
		t.Errorf("room per runtime missing\n got %q\nwant it to contain %q", line["withvm"], want)
	}
	// A guarded runtime says in a few words why the machine itself gates its jobs.
	if want := "Linux VM: 4 of 8 cpus, 2.0 GiB of 16.0 GiB mem free (bound by the machine: not measured from inside) · 2 running"; !strings.Contains(line["guarded"], want) {
		t.Errorf("guard reason missing\n got %q\nwant it to contain %q", line["guarded"], want)
	}
}

// While what the VM holds is not measured and the machine's live memory
// bounds the VM, kran status says so, with the node's reason.
func TestStatusSaysWhatTheVMHoldsIsNotMeasured(t *testing.T) {
	const gib = int64(1) << 30
	n := proto.NodeState{Status: proto.NodeOnline, Accepts: true,
		Info: proto.NodeInfo{Name: "small", OS: "darwin", CPUs: 10, MemTotal: 16 * gib, Runtimes: []proto.Runtime{
			{Kind: proto.RuntimeNative, OS: "darwin", CPUs: 10, Mem: 16 * gib, Available: true},
			{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 8, Mem: 6 * gib, Available: true},
		}},
		Free:          proto.Resources{CPUs: 8, Mem: 2 * gib},
		FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 8, Mem: 2 * gib}},
		RuntimeGuard:  map[proto.RuntimeKind]string{proto.RuntimeContainer: "what its VM holds is not measured: no hypervisor process runs on this machine"}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(&proto.State{Nodes: []proto.NodeState{n}}, time.Now())
	want := "Linux VM: 8 of 8 cpus, 2.0 GiB of 6.0 GiB mem free (bound by the machine: what its VM holds is not measured: no hypervisor process runs on this machine)"
	if !strings.Contains(out.String(), want) {
		t.Errorf("status\n got %q\nwant it to contain %q", out.String(), want)
	}
}
