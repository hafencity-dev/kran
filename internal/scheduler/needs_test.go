package scheduler

import (
	"errors"
	"reflect"
	"testing"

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
