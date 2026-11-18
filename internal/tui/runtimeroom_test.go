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
		Info: proto.NodeInfo{Name: "withvm", OS: "darwin", OSVersion: "macOS 26", Arch: "arm64", CPUs: 28, MemTotal: 96 * g, Runtimes: []proto.Runtime{
			{Kind: proto.RuntimeNative, OS: "darwin", CPUs: 28, Mem: 96 * g, Available: true},
			{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 24, Mem: 40 * g, Available: true},
		}},
		FreeByRuntime: map[proto.RuntimeKind]proto.Resources{proto.RuntimeContainer: {CPUs: 6, Mem: 21 * g}},
	}
	if got, want := m.nodeSpecs(n), "; Linux jobs in a 24-core 40 GiB Docker VM (6 cores, 21 GiB free)"; !strings.Contains(got, want) {
		t.Errorf("specs %q, want it to contain %q", got, want)
	}
	// An older daemon reports no room per runtime: the VM is named as before.
	n.FreeByRuntime = nil
	if got := m.nodeSpecs(n); !strings.Contains(got, "; Linux jobs in a 24-core 40 GiB Docker VM") || strings.Contains(got, "free)") {
		t.Errorf("specs without room per runtime: %q", got)
	}
	// A container runtime on the host's own kernel is no VM.
	n.Info.OS = "linux"
	n.Info.Runtimes[0].OS = "linux"
	n.Info.Runtimes[1].Mem = 96 * g
	if got := m.nodeSpecs(n); strings.Contains(got, "VM") {
		t.Errorf("specs of a node whose containers share the host: %q", got)
	}
	// A Linux host whose engine has another total than the host has one.
	n.Info.Runtimes[1].Mem = 16 * g
	if got := m.nodeSpecs(n); !strings.Contains(got, "16 GiB Docker VM") {
		t.Errorf("specs of a Linux host with an engine in a VM: %q", got)
	}
}
