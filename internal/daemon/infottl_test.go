package daemon

import (
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// An unavailable runtime is usually fixed from outside (Docker started, the
// Linux binary pushed by kran link): it is probed again soon, not in 10
// min. So is a runtime whose size disagrees with the reading inside it.
func TestInfoTTLShortWhileARuntimeIsUnavailable(t *testing.T) {
	ok := proto.Runtime{Kind: proto.RuntimeNative, Available: true}
	down := proto.Runtime{Kind: proto.RuntimeContainer, Reason: "Linux kran binary is missing"}
	var m proto.NodeMetrics
	if got := infoTTL([]proto.Runtime{ok}, m); got != 10*time.Minute {
		t.Errorf("all available: %v", got)
	}
	if got := infoTTL([]proto.Runtime{ok, down}, m); got != 30*time.Second {
		t.Errorf("one unavailable: %v", got)
	}
}

// A VM resized while kran ran (live: 39.1 GiB in the info, 54.8 GiB inside
// for 10 to 20 minutes): while the reading inside the runtime reports
// another memory total, the info is probed again every 30 s; a total within
// 5 % (the kernel's own share) is the same size.
func TestInfoTTLShortWhileTheSizeDisagreesWithTheInsideReading(t *testing.T) {
	now := time.Now()
	vm := proto.Runtime{Kind: proto.RuntimeContainer, Available: true, Mem: 39 << 30}
	inside := func(total int64) proto.NodeMetrics {
		return proto.NodeMetrics{Time: now, Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{
			proto.RuntimeContainer: {Inside: &proto.RuntimeInside{Time: now, MemTotal: total, MemAvailable: total / 2}}}}
	}
	if got := infoTTL([]proto.Runtime{vm}, inside(55<<30)); got != 30*time.Second {
		t.Errorf("39 GiB in the info, 55 inside: %v", got)
	}
	if got := infoTTL([]proto.Runtime{vm}, inside(38<<30)); got != 10*time.Minute {
		t.Errorf("39 GiB in the info, 38 inside (the kernel's share): %v", got)
	}
	stale := inside(55 << 30)
	stale.Runtimes[proto.RuntimeContainer].Inside.Time = now.Add(-time.Minute)
	if got := infoTTL([]proto.Runtime{vm}, stale); got != 10*time.Minute {
		t.Errorf("a stale inside reading: %v", got)
	}
}

// When a runtime comes back (unavailable when the info was probed,
// available now in the executor's view), the info is probed again at once,
// not when its 30 s run out: a resized VM is booked at its new size from
// then on.
func TestInfoReadAgainWhenARuntimeComesBack(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	native := proto.Runtime{Kind: proto.RuntimeNative, OS: "linux", Arch: "arm64", CPUs: 8, Mem: 16 << 30, Available: true}
	vm := proto.Runtime{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 8, Mem: 39 << 30, Reason: "the VM is stopped"}
	a.exec.mu.Lock()
	a.exec.runtimes = []proto.Runtime{native, vm}
	a.exec.mu.Unlock()
	d := a.start()
	d.refreshInfo(true)
	vm.Available, vm.Reason, vm.Mem = true, "", 55<<30
	a.exec.mu.Lock()
	a.exec.runtimes = []proto.Runtime{native, vm}
	a.exec.mu.Unlock()
	info := d.refreshInfo(false)
	d.infoMu.Lock()
	probed := d.info.Runtimes
	d.infoMu.Unlock()
	if len(probed) != 2 || !probed[1].Available || probed[1].Mem != 55<<30 {
		t.Fatalf("the info after the VM came back: %+v (returned %+v)", probed, info.Runtimes)
	}
}
