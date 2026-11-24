package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// What the host holds for a VM (SPEC §6.3): a VM that never gives memory
// back holds every page it touched, so a job in it can newly take from the
// host only pages it never touched and those the host compressed. The node
// "there" is a small Mac: 10 CPUs and 16 GiB, a Linux VM of 8 CPUs whose
// kernel sees 6196555776 bytes (a VM of 6 GiB), the owner's reserve 2 CPUs
// and 2 GiB. The VM's headroom is 512 MiB.

const smallVMTotal = int64(6196555776)

// smallMac is "there" with the host's available memory avail and the VM's
// reading: free inside, and what the host holds of it (touched 0: not read,
// with why).
func smallMac(now time.Time, avail, free, touched, compressed int64, why string) proto.NodeState {
	n := proto.NodeState{
		Info: proto.NodeInfo{
			Name: "there", OS: "darwin", Arch: "arm64", CPUs: 10, PerfCPUs: 4, MemTotal: 16 * gib,
			DiskTotal: 500 * gib, SingleCoreScore: 1000,
			Runtimes: []proto.Runtime{
				{Kind: proto.RuntimeNative, OS: "darwin", Arch: "arm64", CPUs: 10, Mem: 16 * gib, Available: true},
				{Kind: proto.RuntimeContainer, OS: "linux", Arch: "arm64", CPUs: 8, Mem: smallVMTotal, Available: true, Docker: true},
			},
		},
		Status:  proto.NodeOnline,
		Accepts: true,
		Reserve: proto.Resources{CPUs: 2, Mem: 2 * gib},
		Link:    proto.LinkInfo{Connected: true, RTTMillis: 4, BandwidthBps: 100e6},
		Metrics: proto.NodeMetrics{Time: now, MemAvailable: avail, CPUBusy: 0.05, DiskFree: 150 * gib,
			MemPressure: 16, MemPressureMeasured: true, MemCompressed: new(int64)},
	}
	n.Metrics.Runtimes = map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {CPUBusy: 0.01, MemAvailable: smallVMTotal - 100*mib,
		Inside: &proto.RuntimeInside{Time: now, MemTotal: smallVMTotal, MemAvailable: free + 250*mib, MemFree: free,
			VMTouched: touched, VMCompressed: compressed, VMWhy: why}}}
	return n
}

// grown is the small Mac with its VM fully grown (touched 6410902992 bytes,
// as read on such a VM) and its last job ended: 5.4 GiB free inside, the
// host 5.8 GiB available, so 3.8 GiB above its reserve.
func grown(now time.Time, compressed int64) proto.NodeState {
	return smallMac(now, fgib(5.8), fgib(5.4), 6410902992, compressed, "")
}

// A fully grown VM serves a job from memory it holds: the job is charged
// with the headroom only, and jobs keep being placed one after another.
// The rule before charged the VM's 5.4 GiB free as new and kept a 4 GiB job
// out of a host with 3.8 GiB above its reserve.
func TestVMHeldGrownVMTakesJobs(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), grown(t0, 0))
	if g := s.Snapshot().Guard["there"]; len(g) != 0 {
		t.Errorf("guarded: %v", g)
	}
	for _, id := range []string{"j1", "j2", "j3"} {
		pl := placed(t, s.Submit(newJob(id, "a", 4, 4*gib, 600, onNode("there"))))
		if pl.Runtime != proto.RuntimeContainer {
			t.Fatalf("%s: %+v", id, pl)
		}
		s.UpdateJobUsage(id, proto.Resources{CPUs: 4, Mem: 3 * gib})
		clk.Advance(time.Minute)
		s.UpdateNode(grown(clk.Now(), 0))
		s.Release(id, nil)
	}
	// The same node without the reading: the rule before.
	s = schedAt(t, clk, "here", origin(t0), smallMac(t0, fgib(5.8), fgib(5.4), 0, 0, "no hypervisor process runs on this machine"))
	pending(t, s.Submit(newJob("old", "a", 4, 4*gib, 600, onNode("there"))))
}

// A VM that just started holds little: a job takes new pages from the host,
// all of its size, as before.
func TestVMHeldFreshVMIsChargedInFull(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), smallMac(t0, fgib(5.8), fgib(5.0), 1399900968, 0, ""))
	pending(t, s.Submit(newJob("j", "a", 4, 4*gib, 600, onNode("there"))))
	if r := reason(s, "j"); !strings.HasSuffix(r, "and its Linux VM would take 4.0 GiB more of it") {
		t.Errorf("reason %q", r)
	}
	// Exactly: untouched 5333525720 bytes (6196555776 - 1399900968 + the
	// 512 MiB headroom) against F = 5 GiB - 512 MiB = 4831838208 free for
	// a job: U is cut to F, so a 2 GiB job is charged its 2 GiB and the
	// hypervisor's 2 GiB / 128, in bytes.
	s = schedAt(t, clk, "here", origin(t0), smallMac(t0, 8*gib, fgib(5.0), 1399900968, 0, ""))
	placed(t, s.Submit(newJob("k", "a", 2, 2*gib, 600, onNode("there"))))
	if got, want := s.Snapshot().Free["there"].Mem, int64(4278190080); got != want {
		t.Errorf("host free = %d, want %d", got, want)
	}
}

// What the host compressed of the VM comes back when a job touches it: it
// is charged, and the reserve bounds the charge.
func TestVMHeldCompressedPagesAreCharged(t *testing.T) {
	clk := &fakeClock{t0}
	// 3 GiB compressed: 0.5 + 3 GiB to take, 3.8 GiB above the reserve.
	s := schedAt(t, clk, "here", origin(t0), grown(t0, 3*gib))
	placed(t, s.Submit(newJob("fits", "a", 4, 4*gib, 600, onNode("there"))))
	// 3.5 GiB compressed: 4 GiB to take, more than the host has above it.
	s = schedAt(t, clk, "here", origin(t0), grown(t0, fgib(3.5)))
	pending(t, s.Submit(newJob("waits", "a", 4, 4*gib, 600, onNode("there"))))
	// 3.5 GiB compressed in full, and the job's share of the 0.5 GiB never
	// touched: ceil(4 GiB * U / F) with U = 512 MiB (the VM touched all its
	// 6196555776 bytes; the headroom is untouched) and F = 5.4 GiB free less
	// the 512 MiB headroom = 5261334937 bytes: 438261970 bytes; with the
	// compressed 3758096384 that is 4196358354 bytes (3.91 GiB, the cap of
	// the old rule less half the 2 GiB reserve, 3 GiB, is below it).
	sh := vmShare{untouched: 536870912, free: 5261334937, compressed: 3758096384, slack: gib}
	if got, want := sh.charge(4*gib), int64(4196358354); got != want {
		t.Errorf("charge of the 4 GiB job = %d, want %d", got, want)
	}
	if r := reason(s, "waits"); !strings.HasSuffix(r, "and its Linux VM would take 3.9 GiB more of it") {
		t.Errorf("reason %q", r)
	}
	// The room is the host's 3.8 GiB above its reserve, less the
	// hypervisor's share for the pages a job of that size would add.
	if by, want := s.Snapshot().FreeByRuntime["there"][proto.RuntimeContainer], fgib(3.8)-(fgib(3.8)+128)/129; by.Mem != want {
		t.Errorf("room = %d, want %d", by.Mem, want)
	}
}

// A VM's new pages cost the host the hypervisor's share beside them: a job
// that a freshly started VM serves with new pages is charged with it.
func TestVMHeldNewPagesCarryTheHypervisorsShare(t *testing.T) {
	clk := &fakeClock{t0}
	n := smallMac(t0, fgib(5.8), fgib(5.0), 1399900968, 0, "")
	n.Reserve.Mem = fgib(1.8) // 4 GiB above it: exactly the job, not its share
	s := schedAt(t, clk, "here", origin(t0), n)
	pending(t, s.Submit(newJob("j", "a", 4, 4*gib, 600, onNode("there"))))
	if r := reason(s, "j"); !strings.HasSuffix(r, "and its Linux VM would take 4.0 GiB more of it") {
		t.Errorf("reason %q", r)
	}
	n.Reserve.Mem = fgib(1.7)
	s = schedAt(t, clk, "here", origin(t0), n)
	placed(t, s.Submit(newJob("k", "a", 4, 4*gib, 600, onNode("there"))))
}

// A host that is short because other programs took its memory is guarded
// as before, whatever its VM holds.
func TestVMHeldTrulyShortHostWaits(t *testing.T) {
	clk := &fakeClock{t0}
	for name, mut := range map[string]func(n *proto.NodeState){
		"below its reserve": func(n *proto.NodeState) { n.Metrics.MemAvailable = fgib(1.8) },
		"memory pressure":   func(n *proto.NodeState) { n.Metrics.MemPressure = 80 },
	} {
		n := grown(t0, 0)
		mut(&n)
		s := schedAt(t, clk, "here", origin(t0), n)
		pending(t, s.Submit(newJob("j", "a", 4, 4*gib, 600, onNode("there"))))
		if r := reason(s, "j"); !strings.Contains(r, "(there is short of memory, so the job must fit it too)") {
			t.Errorf("%s: reason %q", name, r)
		}
	}
}

// Without the reading the rule before applies; the wait reason and the
// status say why.
func TestVMHeldUnmeasuredSaysWhy(t *testing.T) {
	const why = "2 hypervisor processes run on this machine, and kran cannot tell which holds its runtime"
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), smallMac(t0, fgib(5.8), fgib(5.4), 0, 0, why))
	pending(t, s.Submit(newJob("j", "a", 4, 4*gib, 600, onNode("there"))))
	if r := reason(s, "j"); !strings.HasSuffix(r, "and its Linux VM would take 4.0 GiB more of it (what the VM holds is not measured: "+why+")") {
		t.Errorf("reason %q", r)
	}
	if g, want := s.Snapshot().Guard["there"][proto.RuntimeContainer], "what its VM holds is not measured: "+why; g != want {
		t.Errorf("guard\n got %q\nwant %q", g, want)
	}
	// A node of an older kran sends no reason.
	n := smallMac(t0, fgib(5.8), fgib(5.4), 0, 0, "")
	s = schedAt(t, clk, "here", origin(t0), n)
	if g, want := s.Snapshot().Guard["there"][proto.RuntimeContainer], "what its VM holds is not measured: the node does not report it"; g != want {
		t.Errorf("guard\n got %q\nwant %q", g, want)
	}
	// Where the VM's own room binds, nothing is said.
	s = schedAt(t, clk, "here", origin(t0), smallMac(t0, 15*gib, fgib(5.4), 0, 0, why))
	if g := s.Snapshot().Guard["there"]; len(g) != 0 {
		t.Errorf("guard %v on a host with room", g)
	}
}

// A node without a VM is not touched: a container job on the host's own
// kernel takes the host's memory, whatever a stray reading says.
func TestVMHeldNoVMUnchanged(t *testing.T) {
	clk := &fakeClock{t0}
	n := linuxPeer(t0)
	n.Metrics.MemAvailable = 10 * gib // 2 above the 8 GiB reserve
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	rm.Inside = &proto.RuntimeInside{Time: t0, MemTotal: 64 * gib, MemAvailable: 50 * gib, MemFree: 40 * gib, VMTouched: 64 * gib}
	n.Metrics.Runtimes[proto.RuntimeContainer] = rm
	n.Metrics.MemPressureMeasured = true
	s := schedAt(t, clk, "here", origin(t0), n)
	pending(t, s.Submit(newJob("j", "a", 2, 4*gib, 600, onNode("there"))))
	if r, want := reason(s, "j"), "waiting: needs 4.0 GiB, there has 2.0 GiB free of its live memory (10.0 GiB available, less the 8.0 GiB reserve)"; r != want {
		t.Errorf("reason\n got %q\nwant %q", r, want)
	}
	if _, ok := s.Snapshot().FreeByRuntime["there"]; ok {
		t.Error("a node without a VM reports a VM room")
	}
}

// The hypervisor's share of a placed job's new pages is charged in every
// pass until its pages show, not only in the pass that placed it.
func TestVMHeldShareChargedInEveryPass(t *testing.T) {
	clk := &fakeClock{t0}
	fresh := func(now time.Time) proto.NodeState {
		return smallMac(now, 8*gib, fgib(5.0), 1399900968, 0, "")
	}
	s := schedAt(t, clk, "here", origin(t0), fresh(t0))
	placed(t, s.Submit(newJob("j", "a", 2, 2*gib, 600, onNode("there"))))
	want := 8*gib - 2*gib - (2*gib + 2*gib/128) // available, reserve, the job and its share
	if got := s.Snapshot().Free["there"].Mem; got != want {
		t.Errorf("host free in the placing pass = %d, want %d", got, want)
	}
	clk.Advance(2 * time.Second)
	s.UpdateNode(fresh(clk.Now())) // the next sample: the job has not touched its pages yet
	if got := s.Snapshot().Free["there"].Mem; got != want {
		t.Errorf("host free in the next pass = %d, want %d", got, want)
	}
}
