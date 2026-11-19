package tui

import (
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The machine's spec line says what a container job gets in a runtime
// with memory of its own, and nothing new for other machines.
func TestSpecsShowRoomPerRuntime(t *testing.T) {
	m, _ := newTest(t, 160, 40)
	const g = int64(1) << 30
	n := proto.NodeState{
		Info: proto.NodeInfo{Name: "withvm", OS: "darwin", OSVersion: "macOS 26", Arch: "arm64", CPUs: 16, MemTotal: 64 * g, Runtimes: []proto.Runtime{
			{Kind: proto.RuntimeNative, OS: "darwin", CPUs: 16, Mem: 64 * g, Available: true},
			{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 8, Mem: 16 * g, Available: true},
		}},
		FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 6, Mem: 12 * g}},
	}
	if got, want := m.nodeSpecs(n), "; Linux jobs in a 8-core 16 GiB Docker VM (6 cores, 12 GiB free)"; !strings.Contains(got, want) {
		t.Errorf("specs %q, want it to contain %q", got, want)
	}
	// An older daemon reports no room per runtime: the VM is named as before.
	n.FreeByRuntime = nil
	if got := m.nodeSpecs(n); !strings.Contains(got, "; Linux jobs in a 8-core 16 GiB Docker VM") || strings.Contains(got, "free)") {
		t.Errorf("specs without room per runtime: %q", got)
	}
	// A container runtime on the host's own kernel is no VM.
	n.Info.OS = "linux"
	n.Info.Runtimes[0].OS = "linux"
	n.Info.Runtimes[1].Mem = 64 * g
	if got := m.nodeSpecs(n); strings.Contains(got, "VM") {
		t.Errorf("specs of a node whose containers share the host: %q", got)
	}
	// A Linux host whose engine has another total than the host has one.
	n.Info.Runtimes[1].Mem = 8 * g
	if got := m.nodeSpecs(n); !strings.Contains(got, "8 GiB Docker VM") {
		t.Errorf("specs of a Linux host with an engine in a VM: %q", got)
	}
}

// The selected machine's detail line says what its jobs booked and use, and what it keeps free, with who set it (SPEC §6.3, §6.13).
func TestDetailShowsBookingsAndReserve(t *testing.T) {
	m, sim := newTest(t, 200, 40)
	name := sim.State().Nodes[1].Info.Name
	c, g := 4.0, int64(12)<<30
	if _, err := sim.SetReserve(name, proto.ReserveRequest{CPUs: &c, Mem: &g}); err != nil {
		t.Fatal(err)
	}
	m.d.applyState(sim.State())
	m.pane = paneMachines
	m.sel[paneMachines] = 1
	text := strings.Join(m.detail(400), " ")
	if !strings.Contains(text, "keeps 4 cpus, 12.0 GiB free (set from") || !strings.Contains(text, "kran reserve "+name+" --clear") {
		t.Fatalf("detail %q", text)
	}
	n := sim.State().Nodes[1]
	n.Allocated, n.InUse = proto.Resources{CPUs: 12, Mem: 48 << 30}, &proto.Resources{CPUs: 1, Mem: 4 << 30}
	m.d.applyState(&proto.State{Self: sim.State().Self, Nodes: append([]proto.NodeState{sim.State().Nodes[0]}, n)})
	if text := strings.Join(m.detail(400), " "); !strings.Contains(text, "booked 12 cpus, 48.0 GiB · using 1 cpus, 4.0 GiB") {
		t.Fatalf("detail %q", text)
	}
}
