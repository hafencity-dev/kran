package scheduler

import (
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// gx10Reserved is gx10 as on 2026-11-27: a 40 GiB reserve for its
// interactive agent sessions, 31 GiB available.
func gx10Reserved(avail int64) proto.NodeState {
	g := self(gx10(t0))
	g.Reserve = proto.Resources{CPUs: 10, Mem: 40 * gib}
	g.Metrics.MemAvailable = avail
	return g
}

// local is `kran run --local` of a kran run that runs a job placed under
// the reserve in a scope of its own.
func local(r *proto.Requirements) { r.Prefer, r.UnderReserveOK = proto.PreferLocal, true }

// TestSmallLocalJobStartsUnderTheReserve: a lokalaise agent's `kran run
// --local -- go test ./internal/land/` of 0.6 GiB on gx10 with 31 GiB
// available under its 40 GiB reserve (as seen 2026-11-27) waited for good,
// although without kran it would just have run in the agent's shell. A small origin-only job (at
// most proto.SmallHereMem and proto.SmallHereCPUs) starts under the reserve as long as
// more than half the reserve stays available after it; the status line
// says so, and the placement carries it for the job's own cap.
func TestSmallLocalJobStartsUnderTheReserve(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, gx10Reserved(31*gib), devmac(t0))
	pl := placed(t, s.Submit(newJob("l", "a", 1, fgib(0.6), 60, withReq(local))))
	if pl.Node != "gx10" || !pl.UnderReserve {
		t.Fatalf("%+v", pl)
	}
	if want := "here (--local); runs here under the reserve: small --local job (leaves 30.4 GiB available, above half the 40.0 GiB reserve)"; pl.Reason != want {
		t.Errorf("reason %q\nwant   %q", pl.Reason, want)
	}
	pl = placed(t, s.Submit(newJob("o", "a", 1, fgib(0.6), 60, withReq(func(r *proto.Requirements) {
		r.OriginOnly, r.OriginOnlyReason, r.UnderReserveOK = true, "it runs bin/lk from the workspace, which git ignores", true
	}))))
	if !pl.UnderReserve || !strings.Contains(pl.Reason, "runs here under the reserve: small origin-only job") {
		t.Errorf("%+v", pl)
	}
	// A job that may leave is not the caller's own shell's: it goes to
	// devmac, never under gx10's reserve.
	if pl := placed(t, s.Submit(newJob("auto", "a", 1, fgib(0.6), 60))); pl.Node != "devmac" || pl.UnderReserve {
		t.Errorf("%+v", pl)
	}
}

// TestUnderTheReserveEdges: the ask's bounds (2 GiB, 2 CPUs) and the
// half-reserve line, each just inside and just outside.
func TestUnderTheReserveEdges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		avail int64
		cpus  float64
		mem   int64
		want  bool
	}{
		{"largest small ask", 31 * gib, proto.SmallHereCPUs, proto.SmallHereMem, true},
		{"memory above the bound", 31 * gib, 1, proto.SmallHereMem + 1, false},
		{"CPUs above the bound", 31 * gib, proto.SmallHereCPUs + 0.5, gib, false},
		{"half the reserve left exactly", 22 * gib, 1, 2 * gib, true},
		{"less than half the reserve left", 22*gib - 1<<20, 1, 2 * gib, false},
		{"room above the reserve", 43 * gib, 1, 2 * gib, true}, // fits the ordinary way
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			s := newTestSched(t, clk, gx10Reserved(tc.avail))
			tk := s.Submit(newJob("l", "a", tc.cpus, tc.mem, 60, withReq(local)))
			pl, ok := isPlaced(tk)
			if ok != tc.want {
				t.Fatalf("placed %v (%+v; waiting: %q), want %v", ok, pl, reason(s, "l"), tc.want)
			}
			if ok && pl.UnderReserve != (tc.avail < 40*gib+tc.mem) {
				t.Errorf("under the reserve %v: %s", pl.UnderReserve, pl.Reason)
			}
			if !ok && !strings.Contains(reason(s, "l"), "reserve") {
				t.Errorf("waiting %q", reason(s, "l"))
			}
		})
	}
}

// TestUnderTheReserveNeedsAKranRunThatKnowsIt: a kran run from before the
// rule (it does not say UnderReserveOK) would run such a job inside
// kran.slice, whose limit keeps the whole reserve: its job waits as before.
func TestUnderTheReserveNeedsAKranRunThatKnowsIt(t *testing.T) {
	clk := &fakeClock{t0}
	s := newTestSched(t, clk, gx10Reserved(31*gib))
	pending(t, s.Submit(newJob("old", "a", 1, fgib(0.6), 60, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
	if r := reason(s, "old"); !strings.Contains(r, "less the 40.0 GiB reserve") {
		t.Errorf("reason %q", r)
	}
}

// TestUnderTheReserveCPUsOnly: a small --local job whose memory fits beside
// the reserve but whose CPUs the machine's own load takes runs on the
// reserve's CPUs, inside kran.slice as any job whose memory fits: it is
// not marked for a scope of its own.
func TestUnderTheReserveCPUsOnly(t *testing.T) {
	clk := &fakeClock{t0}
	g := gx10Reserved(60 * gib)
	g.Metrics.CPUBusy = 0.95 // 19 of 20 CPUs busy outside kran
	s := newTestSched(t, clk, g)
	pl := placed(t, s.Submit(newJob("l", "a", 2, gib, 600, withReq(local))))
	if pl.UnderReserve || !strings.HasSuffix(pl.Reason, "runs here under the reserve: small --local job (on the reserve's CPUs)") {
		t.Errorf("%+v", pl)
	}
}
