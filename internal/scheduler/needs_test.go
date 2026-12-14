package scheduler

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func needsRefusal(r *proto.Requirements) { r.Needs = []string{proto.NeedLoopbackRefusal} }

// pc is a Linux machine like gx10, without a GPU, whose closed 127.0.0.1
// ports do not refuse (SPEC §6.14).
func hangingPC() proto.NodeState {
	n := gx10(t0)
	n.Info.Name, n.Info.GPUs = "pc", nil
	n.Link = proto.LinkInfo{Connected: true, RTTMillis: 2, BandwidthBps: 1e9}
	n.LoopbackRefusal = &proto.LoopbackRefusal{State: proto.LoopbackHangs, WSL: true}
	return n
}

// A job that --needs loopback-refusal is never placed on the machine whose
// closed ports hang, and every other machine is placed on as usual: the
// origin, which refuses, and devmac, which has no reading (SPEC §6.3,
// §6.14).
func TestNeedsLoopbackRefusalSkipsOnlyTheHangingMachine(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.LoopbackRefusal = &proto.LoopbackRefusal{State: proto.LoopbackOK}
	g.Metrics.MemAvailable = 10 * gib // 2 GiB above the reserve: a 4 GiB job goes elsewhere
	pc := hangingPC()
	mac := devmac(t0) // no reading: not probed yet, or an older kran
	mac.Status = proto.NodeDraining
	s := newTestSched(t, clk, g, pc, mac)

	// Without the need the hanging machine is a fine place for the job:
	// the test bites.
	if pl := placed(t, s.Submit(newJob("plain", "a", 8, 4*gib, 300))); pl.Node != "pc" {
		t.Fatalf("a job without --needs: %+v", pl)
	}
	s.Release("plain", nil)

	tk := s.Submit(newJob("needs", "a", 8, 4*gib, 300, withReq(needsRefusal)))
	pending(t, tk)
	want := "waiting: needs 4.0 GiB, gx10 has 2.0 GiB free of its live memory (10.0 GiB available, less the 8.0 GiB reserve); " +
		"devmac: draining; pc: closed 127.0.0.1 ports do not refuse there (--needs loopback-refusal)"
	if r := reason(s, "needs"); r != want {
		t.Fatalf("reason\n got %q\nwant %q", r, want)
	}

	// The machine without a reading takes it once it is back.
	mac.Status = proto.NodeOnline
	s.UpdateNode(mac)
	if pl := placed(t, tk); pl.Node != "devmac" {
		t.Fatalf("with devmac back: %+v", pl)
	}

	// The origin, which refuses, takes one when it has room; its reason
	// names the machine it skipped.
	g.Metrics.MemAvailable = 120 * gib
	s.UpdateNode(g)
	pl := placed(t, s.Submit(newJob("here", "b", 8, 4*gib, 60, withReq(needsRefusal))))
	if pl.Node != "gx10" || !pl.Local {
		t.Fatalf("here: %+v", pl)
	}
}

// From a machine whose closed ports hang, a job that needs a refusal goes
// to another machine; one its flags keep on that machine fails at once
// with the reason, instead of waiting for a reading that does not change
// by itself (SPEC §6.14).
func TestNeedsLoopbackRefusalFromAHangingOrigin(t *testing.T) {
	clk := &fakeClock{t0}
	pc := self(hangingPC())
	fine := gx10(t0)
	fine.LoopbackRefusal = &proto.LoopbackRefusal{State: proto.LoopbackOK}
	s := New(Options{Origin: "pc", Now: clk.Now, Logf: t.Logf}).(*sched)
	s.UpdateNode(pc)
	s.UpdateNode(fine)

	pl := placed(t, s.Submit(newJob("j", "a", 1, gib, 3, withReq(needsRefusal))))
	if pl.Node != "gx10" || pl.Local {
		t.Fatalf("a short job that may not run here: %+v", pl)
	}
	if want := "gx10: 18 CPUs free, est. 22s; pc: closed 127.0.0.1 ports do not refuse there (--needs loopback-refusal)"; pl.Reason != want {
		t.Errorf("reason\n got %q\nwant %q", pl.Reason, want)
	}

	cases := map[string]struct {
		req  func(r *proto.Requirements)
		want string
	}{
		"local": {func(r *proto.Requirements) { r.Prefer = proto.PreferLocal },
			"closed 127.0.0.1 ports do not refuse on pc, the only machine the job's flags allow, and --needs loopback-refusal keeps it off such a machine"},
		"pinned": {func(r *proto.Requirements) { r.Node = "pc" },
			"closed 127.0.0.1 ports do not refuse on pc, the only machine the job's flags allow, and --needs loopback-refusal keeps it off such a machine"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := resolvedErr(t, s.Submit(newJob(name, "a", 1, gib, 60, withReq(func(r *proto.Requirements) {
				needsRefusal(r)
				c.req(r)
			}))))
			if err.Error() != c.want {
				t.Fatalf("err\n got %q\nwant %q", err, c.want)
			}
			// The daemon reads these machines once more before it gives
			// the job up.
			var ue *UnplaceableError
			if !errors.As(err, &ue) || !reflect.DeepEqual(ue.Hanging, []string{"pc"}) {
				t.Fatalf("hanging machines %+v", ue)
			}
		})
	}
	// The same job without the need runs here as before.
	if pl := placed(t, s.Submit(newJob("plain", "a", 1, gib, 60, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal })))); pl.Node != "pc" {
		t.Fatalf("%+v", pl)
	}
}

// Regression test for shapeKey() memoization: a queued job with --needs
// loopback-refusal that cannot fit on a hanging node must NOT poison the memo
// cache for a subsequent queued job with identical resource shape but without
// that need (and likewise for UnderReserveOK).
func TestShapeKeyDistinguishesNeedsAndUnderReserve(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.LoopbackRefusal = &proto.LoopbackRefusal{State: proto.LoopbackOK}
	// Exhaust gx10 memory so jobs must go to pc (hanging).
	g.Metrics.MemAvailable = 9 * gib // 1 GiB free above 8 GiB reserve
	pc := hangingPC()
	pc.Status = proto.NodeDraining
	s := newTestSched(t, clk, g, pc)

	// Queue two jobs with identical CPU/Mem/Duration/Repo while pc is draining:
	// j1 requires loopback-refusal, j2 does not.
	tk1 := s.Submit(newJob("j1-needs", "a", 2, 4*gib, 60, withReq(needsRefusal)))
	tk2 := s.Submit(newJob("j2-plain", "a", 2, 4*gib, 60))
	pending(t, tk1)
	pending(t, tk2)

	// Bring pc online: j1 still cannot fit (pc hangs), so memo caches j1's shape.
	// j2 has no --needs and MUST be placed on pc in the same dispatch pass.
	pc.Status = proto.NodeOnline
	s.UpdateNode(pc)
	pending(t, tk1)
	if pl := placed(t, tk2); pl.Node != "pc" {
		t.Fatalf("j2-plain should be placed on pc despite j1-needs ahead of it: %+v", pl)
	}

	// Same check for UnderReserveOK on origin: two small --local jobs where
	// the first lacks UnderReserveOK (cannot fit under reserve) and the second
	// sets UnderReserveOK (CAN fit under reserve).
	g.Metrics.MemAvailable = 7 * gib // 1 GiB below 8 GiB reserve (4 GiB free under half-reserve)
	s.UpdateNode(g)
	u1 := s.Submit(newJob("u1-no-under", "a", 1, 1*gib, 60, withReq(func(r *proto.Requirements) {
		r.Prefer = proto.PreferLocal
		r.OriginOnly = true
	})))
	u2 := s.Submit(newJob("u2-under-ok", "a", 1, 1*gib, 60, withReq(func(r *proto.Requirements) {
		r.Prefer = proto.PreferLocal
		r.OriginOnly = true
		r.UnderReserveOK = true
	})))
	pending(t, u1)
	if pl := placed(t, u2); !pl.Local || !pl.UnderReserve {
		t.Fatalf("u2-under-ok should be placed under reserve despite u1 ahead of it: %+v", pl)
	}
}

// Review BUG 5: an automatic --needs rootless-engine job with only ONE capable
// remote peer must NOT permanently fail (UnplaceableError) when that peer
// returns a transient busy error. It must stay queued through the short
// busy cooldown, and separate busyFails from real start failures.
func TestSingleCapablePeerBusyDoesNotFailJob(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	peer := gx10(t0)
	peer.Info.Name = "rootless-peer"
	peer.Self = false
	peer.Info.Runtimes = []proto.Runtime{
		{Kind: proto.RuntimeContainer, OS: "linux", Arch: "amd64", CPUs: 16, Mem: 32 * gib, Available: true},
	}
	peer.RootlessEngine = &proto.RootlessEngine{State: proto.RootlessOK, At: t0}
	s := newTestSched(t, clk, g, peer)

	j := newJob("rl1", "a", 2, 2*gib, 60, withReq(func(r *proto.Requirements) {
		r.Needs = []string{proto.NeedRootlessEngine}
	}))
	pl := placed(t, s.Submit(j))
	if pl.Node != "rootless-peer" {
		t.Fatalf("initial placement = %+v, want rootless-peer", pl)
	}
	// Transient busy from the only capable peer must queue, NOT fail!
	tk := s.Reject("rl1", "rootless-peer", &AdmitError{Code: "busy", Reason: "rootless-peer: busy"})
	pending(t, tk)
	// Advance past short busy cooldown (500ms) -> re-places cleanly!
	clk.Advance(busyBackoffBase + 10*time.Millisecond)
	s.Tick(clk.Now())
	if pl2 := placed(t, tk); pl2.Node != "rootless-peer" {
		t.Fatalf("after busy cooldown: placed = %+v, want rootless-peer", pl2)
	}
}
