package scheduler

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A node whose daemon has not read its host's memory once since it started
// takes no job: the view has no live figure, and a job would be admitted on
// the ledger alone (SPEC §6.3, "the first reading"; macbook-main,
// 2026-12-01). It answers busy, so the origin places the job elsewhere or
// asks again, and admits at its first reading.
func TestAdmitWaitsForTheFirstHostReading(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.Info.StartedAt = t0
	g.Unread = []string{proto.UnreadHost}
	s := newTestSched(t, clk, g)
	var ae *AdmitError
	_, err := s.Admit(newJob("f1", "remote", 1, gib, 60), proto.RuntimeNative)
	if !errors.As(err, &ae) || ae.Code != "busy" || ae.Reason != "gx10: has not read its memory since its daemon started, and takes no job before it has" {
		t.Fatalf("before the first reading: %v", err)
	}
	if _, err := s.Admit(newJob("f2", "remote", 1, gib, 60), proto.RuntimeContainer); !errors.As(err, &ae) || ae.Code != "busy" {
		t.Fatalf("a container job before the first reading: %v", err)
	}
	g.Unread = nil
	s.UpdateNode(g)
	if pl, err := s.Admit(newJob("f3", "remote", 1, gib, 60), proto.RuntimeNative); err != nil || pl.Node != "gx10" {
		t.Fatalf("at its first reading: %+v %v", pl, err)
	}
}

// Past FirstReadingBound the busy answer says how long the node has gone
// without its first reading; it still takes nothing.
func TestAdmitPastTheFirstReadingBoundStillTakesNothing(t *testing.T) {
	clk := &fakeClock{t0}
	g := self(gx10(t0))
	g.Info.StartedAt = t0.Add(-proto.FirstReadingBound - time.Minute)
	g.Unread = []string{proto.UnreadHost}
	s := newTestSched(t, clk, g)
	var ae *AdmitError
	_, err := s.Admit(newJob("f1", "remote", 1, gib, 60), proto.RuntimeNative)
	if !errors.As(err, &ae) || ae.Code != "busy" || !strings.HasSuffix(ae.Reason, "takes no job before it has (3m0s so far; kran doctor there says more)") {
		t.Fatalf("past the bound: %v", err)
	}
}

// A job in a Mac's Linux VM waits for the first reading from inside the VM;
// a native job beside it, judged by the host's reading, does not.
func TestAdmitIntoAVMWaitsForTheFirstReadingInside(t *testing.T) {
	clk := &fakeClock{t0}
	d := self(devmac(t0))
	d.Info.StartedAt = t0
	d.Unread = []string{proto.UnreadInside(proto.RuntimeContainer)}
	s := New(Options{Origin: "devmac", Now: clk.Now}).(*sched)
	s.UpdateNode(d)
	var ae *AdmitError
	_, err := s.Admit(newJob("c1", "x", 2, 4*gib, 60), proto.RuntimeContainer)
	if !errors.As(err, &ae) || ae.Code != "busy" || ae.Reason != "devmac: has not read the memory inside its Linux VM since its daemon started, and takes no job before it has" {
		t.Fatalf("a VM job before the reading inside: %v", err)
	}
	if _, err := s.Admit(newJob("n1", "x", 2, 4*gib, 60), proto.RuntimeNative); err != nil {
		t.Fatalf("a native job, judged by the host's reading: %v", err)
	}
	d.Unread = nil
	s.UpdateNode(d)
	if _, err := s.Admit(newJob("c2", "x", 2, 4*gib, 60), proto.RuntimeContainer); err != nil {
		t.Fatalf("a VM job after the reading inside: %v", err)
	}
}

// Origin↔target parity: the origin scheduler skips a remote peer whose daemon
// has not yet taken its first host/VM memory reading (st.Unread) rather than
// placing onto it only to bounce off Admit with busy. On a Mac with only
// UnreadInside, native jobs are still eligible while container jobs skip it.
func TestOriginSkipsUnreadPeerAndPlacesOnReadyPeer(t *testing.T) {
	clk := &fakeClock{t0}
	origin := smallOrigin(t0)
	origin.Info.CPUs = 2
	origin.Capacity = proto.Resources{CPUs: 2, Mem: 2 * gib}
	origin.Metrics.MemAvailable = 2 * gib

	peerA := gx10(t0)
	peerA.Info.Name = "peer-a"
	peerA.Info.StartedAt = t0
	peerA.Unread = []string{proto.UnreadHost}

	peerB := gx10(t0)
	peerB.Info.Name = "peer-b"
	peerB.Info.StartedAt = t0
	peerB.Unread = nil

	s := schedAt(t, clk, "here", origin, peerA, peerB)
	pl := placed(t, s.Submit(newJob("j1", "x", 4, 8*gib, 120)))
	if pl.Node != "peer-b" {
		t.Fatalf("placed on %s, want peer-b (peer-a has UnreadHost)", pl.Node)
	}
	// Pinning explicitly to peer-a queues with a clear reason naming the missing reading.
	tk := s.Submit(newJob("j2", "x", 4, 8*gib, 120, onNode("peer-a")))
	pending(t, tk)
	if r := reason(s, "j2"); !strings.Contains(r, "has not read its memory since its daemon started") {
		t.Fatalf("reason for unread peer-a = %q", r)
	}
	// Once peer-a finishes its first reading, j2 places immediately.
	peerA.Unread = nil
	clk.Advance(time.Second)
	s.UpdateNode(peerA)
	if pl2 := placed(t, tk); pl2.Node != "peer-a" {
		t.Fatalf("after first reading: placed on %s, want peer-a", pl2.Node)
	}
}
