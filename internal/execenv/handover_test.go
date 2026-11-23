package execenv

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func withHandoverTTL(d time.Duration) mgrOpt {
	return func(_ *Options, t *tunables) { t.handoverTTL = d }
}

// A daemon that stops gracefully marks the jobs it leaves behind: their
// supervisors then wait HandoverTTL, not LeaseTTL, for the next heartbeat,
// so a restart that takes longer than the lease (a slow upgrade, a WSL or
// Docker restart) does not kill a running job (2026-11-23: four jobs of 22
// to 93 minutes ended "lost contact ... its lease expired" on a restart).
// Without a heartbeat the job still ends, at HandoverTTL.
func TestHandoverMarkExtendsTheLeaseToHandoverTTL(t *testing.T) {
	te := newTestEnv(t, withHandoverTTL(7*time.Second))
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh("sleep 60"))
	p.Renew()
	t0 := time.Now()
	if n := te.m.HandOver([]string{p.JobID()}); n != 1 {
		t.Fatalf("HandOver marked %d jobs, want 1", n)
	}
	// Past LeaseTTL (3 s), before HandoverTTL (7 s): alive.
	time.Sleep(te.m.tun.leaseTTL + 2*time.Second)
	if p.(*process).js.isDone() {
		t.Fatalf("the job ended %s after the hand-over mark, before HandoverTTL", time.Since(t0))
	}
	exit := waitExit(t, p, 30*time.Second)
	el := time.Since(t0)
	if exit.State != proto.JobLost || !strings.Contains(exit.Reason, "heartbeat") {
		t.Fatalf("exit %+v", exit)
	}
	if el < 7*time.Second {
		t.Fatalf("ended after %s, before HandoverTTL", el)
	}
}

// A heartbeat after the mark means an origin is back: the lease is the
// short one again.
func TestRenewalAfterHandoverReturnsToTheNormalLease(t *testing.T) {
	te := newTestEnv(t, withHandoverTTL(30*time.Second))
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh("sleep 60"))
	te.m.HandOver([]string{p.JobID()})
	// The supervisor sees the mark first (it polls every 600 ms here)...
	time.Sleep(1500 * time.Millisecond)
	p.Renew()
	t0 := time.Now()
	exit := waitExit(t, p, 20*time.Second)
	if el := time.Since(t0); exit.State != proto.JobLost || el > 10*time.Second {
		t.Fatalf("exit %+v after %s: a renewal must return the job to LeaseTTL", exit, el)
	}
}

// The stopping daemon's own late heartbeats must not undo its mark.
func TestHandOverAllIgnoresLaterRenewals(t *testing.T) {
	te := newTestEnv(t, withHandoverTTL(30*time.Second))
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh("sleep 60"))
	if n := te.m.HandOverAll(); n != 1 {
		t.Fatalf("HandOverAll marked %d, want 1", n)
	}
	time.Sleep(1500 * time.Millisecond)
	p.Renew() // a heartbeat still in flight in the stopping daemon
	time.Sleep(te.m.tun.leaseTTL + 2*time.Second)
	if p.(*process).js.isDone() {
		t.Fatal("a late renewal of the stopping daemon ended the hand-over")
	}
}

// A job whose origin is an older kran (which gives up after 15 s and tells
// its caller to rerun) must not be held: its start opts out of the
// hand-over and carries the origin's own lease.
func TestHandoverMarkIsIgnoredByAJobThatOptedOut(t *testing.T) {
	te := newTestEnv(t, withHandoverTTL(30*time.Second))
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh("sleep 60"), func(r *StartRequest) { r.NoHandover = true; r.LeaseTTL = 2 * time.Second })
	te.m.HandOver([]string{p.JobID()})
	t0 := time.Now()
	exit := waitExit(t, p, 20*time.Second)
	if el := time.Since(t0); exit.State != proto.JobLost || el > 10*time.Second {
		t.Fatalf("exit %+v after %s: the mark must not hold a job that opted out, and its lease is the request's 2 s", exit, el)
	}
}

// Renew and HandOverAll exclude each other: after HandOverAll returned, no
// renewal that began before it touches the lease.
func TestHandOverAllWaitsForRenewalsInFlight(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	p := te.start(ref, sh("sleep 60"))
	m := te.m
	m.leaseMu.RLock() // a renewal in flight
	done := make(chan struct{})
	go func() { m.HandOverAll(); close(done) }()
	select {
	case <-done:
		t.Fatal("HandOverAll returned while a renewal was in flight")
	case <-time.After(200 * time.Millisecond):
	}
	m.leaseMu.RUnlock()
	<-done
	_ = p
}
