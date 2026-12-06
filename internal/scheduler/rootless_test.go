package scheduler

import (
	"errors"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

func needsRootless(r *proto.Requirements) { r.Needs = []string{proto.NeedRootlessEngine} }

// rootlessPC is a Linux machine like mariuspc: a container runtime and a
// native one, no GPU, with the given rootless-engine reading (nil: an older
// kran, or its owner did not opt in).
func rootlessPC(name string, r *proto.RootlessEngine) proto.NodeState {
	n := gx10(t0)
	n.Info.Name, n.Info.GPUs = name, nil
	n.Link = proto.LinkInfo{Connected: true, RTTMillis: 2, BandwidthBps: 1e9}
	n.RootlessEngine = r
	return n
}

// A job that --needs rootless-engine is placed only on a machine whose
// reading is "ok", in its container runtime: never on one without a
// reading (an older kran, not opted in), one that reads "blocked" or
// "unknown", nor on the origin's own machine, however much room they have
// (SPEC §6.15). Without the need the same job goes to the origin: the test
// bites.
func TestRootlessEngineNeedPlacesOnlyOnOK(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.RootlessEngine = &proto.RootlessEngine{State: proto.RootlessOK} // never counts for the origin
	older := rootlessPC("older", nil)
	blocked := rootlessPC("blocked", &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "userns: unshare failed: Operation not permitted"})
	unread := rootlessPC("unread", &proto.RootlessEngine{State: proto.RootlessUnknown, Why: "the runner image is not built yet"})
	ok := rootlessPC("pc", &proto.RootlessEngine{State: proto.RootlessOK})
	ok.Metrics.CPUBusy = 0.9 // the busiest machine: chosen only for the need
	s := newTestSched(t, clk, g, older, blocked, unread, ok)

	if pl := placed(t, s.Submit(newJob("plain", "a", 2, gib, 60))); pl.Node == "pc" {
		t.Fatalf("a job without --needs went to the machine with the need: %+v", pl)
	}
	s.Release("plain", nil)

	pl := placed(t, s.Submit(newJob("needs", "a", 2, gib, 60, withReq(needsRootless))))
	if pl.Node != "pc" || pl.Local || pl.Runtime != proto.RuntimeContainer {
		t.Fatalf("placed %+v, want pc in its container runtime", pl)
	}
	if w := "gx10: kran runs a job on its own machine as the caller's process, not in its container (--needs rootless-engine)"; !strings.Contains(pl.Reason, w) {
		t.Errorf("reason %q does not name %q", pl.Reason, w)
	}
	// Each machine without an "ok" says why when it is the one left.
	for name, w := range map[string]string{
		"blocked": "blocked: a rootless container engine cannot start in a job there: userns: unshare failed: Operation not permitted (--needs rootless-engine)",
		"unread":  "unread: its rootless-engine reading is not taken yet (the runner image is not built yet) (--needs rootless-engine)",
		"older":   "older: does not offer a rootless container engine to jobs (--needs rootless-engine; accept.rootless_engine is off there, or it runs an older kran)",
	} {
		v := s.view(name, clk.Now())
		if _, why := s.eligible(s.jobs["needs"], v, clk.Now()); why == nil || why.kind != whyNeeds || why.reason != w {
			t.Errorf("%s: %+v, want %q", name, why, w)
		}
	}
}

// An origin that knows the need places by a peer's state alone: an older
// peer sends no rootless_engine (it ignores --needs), so it never gets such
// a job, however free it is; the job waits while a machine that opted in
// has not read it yet, and goes there once it reads "ok".
func TestRootlessEngineNeedWaitsForAReadingAndNeverUsesAnOlderPeer(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	older := rootlessPC("older", nil)
	unread := rootlessPC("pc", &proto.RootlessEngine{State: proto.RootlessUnknown})
	s := newTestSched(t, clk, g, older, unread)

	tk := s.Submit(newJob("needs", "a", 2, gib, 60, withReq(needsRootless)))
	pending(t, tk)
	r := reason(s, "needs")
	for _, w := range []string{"older: does not offer a rootless container engine to jobs", "pc: its rootless-engine reading is not taken yet"} {
		if !strings.Contains(r, w) {
			t.Errorf("reason %q does not name %q", r, w)
		}
	}
	unread.RootlessEngine = &proto.RootlessEngine{State: proto.RootlessOK}
	s.UpdateNode(unread)
	if pl := placed(t, tk); pl.Node != "pc" {
		t.Fatalf("placed %+v", pl)
	}
}

// Where no machine the job's flags allow offers the need or may soon, the
// job fails at once with a reason that names each machine (the daemon ends
// it with 125 and never runs it here), not after a wait that ends nowhere.
func TestRootlessEngineNeedNowhereFailsWithTheReason(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	older := rootlessPC("older", nil)
	blocked := rootlessPC("blocked", &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "procfs: mount failed"})
	s := newTestSched(t, clk, g, older, blocked)

	err := resolvedErr(t, s.Submit(newJob("needs", "a", 2, gib, 60, withReq(needsRootless))))
	var ue *UnplaceableError
	if !errors.As(err, &ue) || len(ue.Hanging) != 0 {
		t.Fatalf("err %v", err)
	}
	want := "no machine the job's flags allow offers --needs rootless-engine (" +
		"blocked: a rootless container engine cannot start in a job there: procfs: mount failed; " +
		"gx10: kran runs a job on its own machine as the caller's process, not in its container; " +
		"older: does not offer a rootless container engine to jobs (--needs rootless-engine; accept.rootless_engine is off there, or it runs an older kran))"
	if err.Error() != want {
		t.Fatalf("err\n got %q\nwant %q", err, want)
	}

	// Pinned to the origin: nowhere, also when it reads "ok" itself.
	g.RootlessEngine = &proto.RootlessEngine{State: proto.RootlessOK}
	s.UpdateNode(g)
	err = resolvedErr(t, s.Submit(newJob("here", "a", 2, gib, 60, withReq(func(r *proto.Requirements) {
		needsRootless(r)
		r.Prefer = proto.PreferLocal
	}))))
	if !strings.Contains(err.Error(), "gx10: kran runs a job on its own machine") {
		t.Fatalf("err %v", err)
	}
}

// The class runs only in kran's container: a machine that offers it but
// whose container runtime is gone is skipped for that, by name.
func TestRootlessEngineNeedTakesOnlyTheContainerRuntime(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	pc := rootlessPC("pc", &proto.RootlessEngine{State: proto.RootlessOK})
	pc.Info.Runtimes = pc.Info.Runtimes[:1] // native only
	if pc.Info.Runtimes[0].Kind != proto.RuntimeNative {
		t.Fatal("fixture: the first runtime is not the native one")
	}
	s := newTestSched(t, clk, g, pc)
	tk := s.Submit(newJob("needs", "a", 2, gib, 60, withReq(needsRootless)))
	pending(t, tk)
	if r := reason(s, "needs"); !strings.Contains(r, "pc: no container runtime (--needs rootless-engine runs only in kran's Linux container)") {
		t.Fatalf("reason %q", r)
	}
}

// A job that waits for a machine to read the need fails once that machine
// reads "blocked" and no other may offer it, with the reason, instead of
// waiting for a reading that does not come.
func TestRootlessEngineNeedFailsWhenTheLastCandidateIsBlocked(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	unread := rootlessPC("pc", &proto.RootlessEngine{State: proto.RootlessUnknown})
	s := newTestSched(t, clk, g, unread)
	tk := s.Submit(newJob("needs", "a", 2, gib, 60, withReq(needsRootless)))
	pending(t, tk)
	unread.RootlessEngine = &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "procfs: mount failed"}
	s.UpdateNode(unread)
	err := resolvedErr(t, tk)
	if !strings.Contains(err.Error(), "pc: a rootless container engine cannot start in a job there: procfs: mount failed") {
		t.Fatalf("err %v", err)
	}
}
