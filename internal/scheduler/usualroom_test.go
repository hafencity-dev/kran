package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// busyPeer is a 64 GiB peer whose owner's programs leave kran 12 GiB of live
// memory (20 GiB available less the 8 GiB reserve); avail is what its
// reading says.
func busyPeer(now time.Time, avail int64) proto.NodeState {
	n := linuxPeer(now)
	n.Metrics.MemAvailable = avail
	n.Metrics.Runtimes[proto.RuntimeContainer] = proto.RuntimeMetrics{CPUBusy: 0.03, MemAvailable: avail}
	return n
}

// 2026-11-27: a pinned job of 12.0 GiB waited 2 h 48 min on a machine that
// never had it free, and every smaller pinned job waited behind it.
func TestBackfillPassesAHeldJobThatNeverFits(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), busyPeer(t0, 20*gib))
	step := func(d time.Duration, avail int64) {
		clk.Advance(d)
		s.UpdateNode(busyPeer(clk.Now(), avail))
		s.Tick(clk.Now())
	}
	placed(t, s.Submit(newJob("run", "r", 2, 2*gib, 7200, onNode("there"))))
	s.UpdateJobUsage("run", proto.Resources{CPUs: 2, Mem: 2 * gib})
	// The machine never runs empty: the room it had when it was last seen
	// empty is old by now.
	for range 25 {
		step(time.Minute, 20*gib)
	}
	big := s.Submit(newJob("big", "x", 2, 16*gib, 700, onNode("there")))
	pending(t, big)
	step(4*time.Minute, 20*gib) // starved: it holds "there"
	if r := reason(s, "big"); !strings.Contains(r, "next in line on there") {
		t.Fatalf("big does not hold there: %q", r)
	}
	// Big asks for more than the 14 GiB kran could book there in the last
	// hour, and no job's end makes it fit: small starts beside it.
	small := s.Submit(newJob("small", "y", 1, gib, 7200, onNode("there")))
	pl := placed(t, small)
	if pl.Node != "there" {
		t.Fatalf("small: %+v", pl)
	}
	pending(t, big)
	r := reason(s, "big")
	for _, want := range []string{"next in line on there", "there has had at most 14.0 GiB free in the last hour"} {
		if !strings.Contains(r, want) {
			t.Errorf("big's reason lacks %q: %q", want, r)
		}
	}
	// Not delayed: the owner's programs end, 32 GiB are free, big starts
	// beside the jobs that passed it.
	step(time.Minute, 40*gib)
	if pl := placed(t, big); pl.Node != "there" {
		t.Fatalf("big: %+v", pl)
	}
}

// A peak is trusted only after the machine has been watched for a while.
func TestUsualRoomPeak(t *testing.T) {
	var u usualRoom
	if _, ok := u.peak(t0); ok {
		t.Fatal("nothing seen, yet a peak")
	}
	u.see(t0, 10*gib)
	u.see(t0.Add(6*time.Minute), 14*gib)
	if _, ok := u.peak(t0.Add(9 * time.Minute)); ok {
		t.Fatal("peak trusted after 9 minutes")
	}
	if p, ok := u.peak(t0.Add(11 * time.Minute)); !ok || p != 14*gib {
		t.Fatalf("peak %d %v", p, ok)
	}
	// It forgets after the hour.
	u.see(t0.Add(70*time.Minute), 8*gib)
	if p, _ := u.peak(t0.Add(71 * time.Minute)); p != 8*gib {
		t.Fatalf("peak after the hour %d", p)
	}
}

// A job that asks for what the machine has had in the last hour still holds
// it, and nothing passes it into the room it waits for.
func TestBackfillHoldBindsWhileTheRoomWasThere(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), busyPeer(t0, 40*gib))
	step := func(d time.Duration, avail int64) {
		clk.Advance(d)
		s.UpdateNode(busyPeer(clk.Now(), avail))
		s.Tick(clk.Now())
	}
	placed(t, s.Submit(newJob("run", "r", 2, 2*gib, 7200, onNode("there"))))
	s.UpdateJobUsage("run", proto.Resources{CPUs: 2, Mem: 2 * gib})
	for range 25 {
		step(time.Minute, 40*gib) // 32 GiB free
	}
	for range 6 {
		step(time.Minute, 20*gib) // the owner's programs came back
	}
	big := s.Submit(newJob("big", "x", 2, 16*gib, 700, onNode("there")))
	pending(t, big)
	step(4*time.Minute, 20*gib)
	small := s.Submit(newJob("small", "y", 1, 10*gib, 7200, onNode("there")))
	pending(t, small)
	if r := reason(s, "small"); !strings.Contains(r, "held for a job that has waited longer") {
		t.Fatalf("small passed a job the machine had room for an hour ago: %q", r)
	}
}

func TestPinnedJobAboveWhatTheNodeCanEverOfferIsRefused(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), busyPeer(t0, 60*gib))
	tk := s.Submit(newJob("huge", "x", 2, 100*gib, 60, onNode("there")))
	_, err := tk.Wait(context.Background())
	var un *UnplaceableError
	if !errors.As(err, &un) {
		t.Fatalf("err %v", err)
	}
	for _, want := range []string{"needs 100.0 GiB", "there can never offer more than 56.0 GiB"} {
		if !strings.Contains(un.Reason, want) {
			t.Errorf("reason lacks %q: %q", want, un.Reason)
		}
	}
	// A pinned job that fits the machine's size waits as before.
	placed(t, s.Submit(newJob("fits", "x", 2, 50*gib, 60, onNode("there"))))
}
