package scheduler

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The hold in live use (SPEC §6.12). "box" is a Linux peer with 22 CPUs
// kran may book (24, a reserve of 2) and 60 GiB, idle, holding 12 CPUs and
// 4 GiB for class=ci.

func holdBox(now time.Time, cpus float64, mem int64) proto.NodeState {
	n := linuxPeer(now)
	n.Info.Name = "box"
	n.Info.CPUs, n.Info.PerfCPUs = 24, 24
	for i := range n.Info.Runtimes {
		n.Info.Runtimes[i].CPUs = 24
	}
	n.Reserve = proto.Resources{CPUs: 2, Mem: 4 * gib}
	n.Metrics.CPUBusy = 0
	n.Metrics.MemAvailable = 60 * gib
	return holdOn(n, cpus, mem)
}

func onBox() jobOpt { return withReq(func(r *proto.Requirements) { r.Node = "box" }) }

// heldPath decides, the way one path decides it, whether a job of cpus
// fits on box now.
type heldPath struct {
	name   string
	self   bool    // box is the deciding scheduler's own node
	beside float64 // how many CPUs may be booked beside the hold there
	fits   func(s *sched, j *proto.Job) bool
}

func (s *sched) boxCand(j *proto.Job) (*sjob, *cand) {
	est := j.Estimate
	normalizeEstimate(&est)
	sj := &sjob{id: j.Spec.ID, est: est, repo: j.Spec.Workspace.RepoID, req: j.Spec.Req,
		accept: proto.AcceptJob{Node: j.Spec.Req.Node, Labels: j.Spec.Labels, Owner: j.Spec.Owner}}
	now := s.opts.Now()
	v := s.view("box", now)
	return sj, s.candidate(sj, v, v.rts[0], now)
}

var heldPaths = []heldPath{
	{name: "placement", beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		_, ok := isPlaced(s.Submit(j))
		return ok
	}},
	{name: "the machine's own admission", self: true, beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		_, err := s.Admit(j, proto.RuntimeNative)
		return err == nil
	}},
	{name: "the wait estimate", beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, c := s.boxCand(j)
		return c.v.waitFor(c.rt, c.cpu, c.mem, c.hold, c.ak, s.opts.Now()) == 0
	}},
	{name: "passing a held job (fits, the hold of a waiting job not counted)", beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, c := s.boxCand(j)
		return c.fitsNoHold
	}},
	{name: "the reason's shortage", beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		_, c := s.boxCand(j)
		return c.v.shortage(c.rt, c.needCPU, c.needMem, c.ak, true).p == nil
	}},
	// A 3-second job on the holding machine itself (review round 2 (ii)):
	// the short-job rule's double CPU overcommit never applies to a job
	// the machine holds room back from, so it gets what every path gives.
	{name: "the short-job rule", self: true, beside: 12.5, fits: func(s *sched, j *proto.Job) bool {
		pl, ok := isPlaced(s.Submit(j))
		return ok && pl.Node == "box"
	}},
}

// TestHeldRoomIsExactInEveryPath (the live finding): the CPU overcommit
// applies to a job's own CPUs, never to the held room. Beside 12 held of 22
// free, a job outside the class gets (22 − 12) × 1.25 = 12.5 CPUs in every
// path, the short-job rule's too: exactly that fits, half a CPU more does
// not, though the old rules let in up to 15.5 (own + held ≤ free × 1.25)
// and 32 (the short-job rule's 2 × capacity). A job of the class gets the
// whole machine with its overcommit.
func TestHeldRoomIsExactInEveryPath(t *testing.T) {
	for _, p := range heldPaths {
		for _, tc := range []struct {
			name  string
			cpus  float64
			class bool
			want  bool
		}{
			{"outside, at the room beside the hold", p.beside, false, true},
			{"outside, half a CPU more", p.beside + 0.5, false, false},
			{"the class, the whole machine", 22, true, true},
		} {
			t.Run(fmt.Sprintf("%s/%s", p.name, tc.name), func(t *testing.T) {
				clk := &fakeClock{t0}
				box := holdBox(t0, 12, 4*gib)
				var s *sched
				if p.self {
					s = schedAt(t, clk, "box", self(box))
				} else {
					s = schedAt(t, clk, "here", origin(t0), box)
				}
				opts := []jobOpt{onBox()}
				dur := 600.0
				if p.name == "the short-job rule" {
					opts, dur = nil, 3 // unpinned, measured (newJob's source is "test")
				}
				if tc.class {
					opts = append(opts, classJob())
				}
				if got := p.fits(s, newJob("j", "x", tc.cpus, gib, dur, opts...)); got != tc.want {
					t.Fatalf("%.1f CPUs fit: %v, want %v", tc.cpus, got, tc.want)
				}
			})
		}
	}
}

// TestHoldLiveCaseOutsideJobsStopBesideTheHold: the live sequence. With 12
// of 22 CPUs held, jobs outside the class of 2, 2, 2, 4 and 2 CPUs came
// in; through the overcommit on the held room they booked 14 CPUs, and a
// job of the class asking 12 then waited 3 min 42 s with 8 free. Now they
// book at most what is beside the hold: the first four (10 CPUs), the
// fifth waits and names the hold, and the class's job starts at once.
func TestHoldLiveCaseOutsideJobsStopBesideTheHold(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), holdBox(t0, 12, 4*gib))
	booked := 0.0
	for i, cpus := range []float64{2, 2, 2, 4} {
		pl := placed(t, s.Submit(newJob(fmt.Sprintf("o%d", i), "x", cpus, gib, 600, onBox())))
		booked += pl.Alloc.CPUs
	}
	fifth := s.Submit(newJob("o4", "x", 2, gib, 600, onBox()))
	pending(t, fifth)
	if r := reason(s, "o4"); !strings.Contains(r, "holds 12 CPUs and 4.0 GiB back for jobs with class=ci") {
		t.Fatalf("the fifth's reason: %q", r)
	}
	if booked != 10 {
		t.Fatalf("outside the class booked %.0f CPUs beside a 12-CPU hold of 22, want 10", booked)
	}
	if pl := placed(t, s.Submit(newJob("gate", "y", 12, 4*gib, 600, onBox(), classJob()))); pl.Alloc.CPUs != 12 {
		t.Fatalf("the class's job: %+v", pl)
	}
}

// TestHoldCountsTheClassBookings (SPEC §6.12): while a job of the class
// runs, the hold is held only beyond what it booked, so the hold and the
// class keep max(hold, class bookings) from other jobs, not the sum. box
// holds 16 CPUs and 20 GiB; the class's job books 12 CPUs and 10 GiB. 10
// CPUs are free, 4 still held: an outside job gets (10 − 4) × 1.25 = 7.5,
// never 0. When the class's job ends, the hold is held in full again.
func TestHoldCountsTheClassBookings(t *testing.T) {
	for _, tc := range []struct {
		name   string
		self   bool
		report bool // a peer that reports its class bookings (another origin's job)
	}{
		{"the machine's own admission", true, false},
		{"an origin with the class's job its own", false, false},
		{"an origin told by the node's report", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := &fakeClock{t0}
			box := holdBox(t0, 16, 20*gib)
			var s *sched
			fits := func(id string, cpus float64) bool {
				j := newJob(id, "z", cpus, gib, 600, onBox())
				if tc.self {
					_, err := s.Admit(j, proto.RuntimeNative)
					if err == nil {
						s.Release(id, nil)
					}
					return err == nil
				}
				_, ok := isPlaced(s.Submit(j))
				s.Release(id, nil) // placed or still queued: gone again
				return ok
			}
			switch {
			case tc.self:
				s = schedAt(t, clk, "box", self(box))
				if _, err := s.Admit(newJob("gate", "y", 12, 10*gib, 600, classJob()), proto.RuntimeNative); err != nil {
					t.Fatal(err)
				}
			case tc.report:
				// Another origin's class job: the node lists it and says
				// what the class booked.
				box.Allocated = proto.Resources{CPUs: 12, Mem: 10 * gib}
				box.AllocatedJobs, box.Running = []string{"theirs"}, 1
				box.HoldInUse = &proto.Resources{CPUs: 12, Mem: 10 * gib}
				s = schedAt(t, clk, "here", origin(t0), box)
			default:
				s = schedAt(t, clk, "here", origin(t0), box)
				placed(t, s.Submit(newJob("gate", "y", 12, 10*gib, 600, onBox(), classJob())))
			}
			if !fits("o1", 7.5) || fits("o2", 8) {
				t.Fatalf("beside a class job of 12 CPUs under a 16-CPU hold, 7.5 CPUs must fit and 8 not")
			}
			if u := s.Snapshot().HoldInUse["box"]; u != (proto.Resources{CPUs: 12, Mem: 10 * gib}) {
				t.Fatalf("hold in use %+v", u)
			}
		})
	}
	// Against a node that does not report its class bookings (older), a
	// scheduler counts only its own: another origin's class job there
	// leaves the whole hold held.
	clk := &fakeClock{t0}
	box := holdBox(t0, 16, 20*gib)
	box.Allocated = proto.Resources{CPUs: 12, Mem: 10 * gib}
	box.AllocatedJobs, box.Running = []string{"theirs"}, 1
	s := schedAt(t, clk, "here", origin(t0), box)
	pending(t, s.Submit(newJob("o", "z", 1, gib, 600, onBox())))
}

// TestHoldWaitEstimateGivesTheHoldBack: the wait estimate counts the hold
// back in as the class's jobs end. box holds 16 CPUs; a class job of 20
// CPUs ends in 10 minutes. Nothing is held while the class uses more than
// the hold, but only 2 CPUs are free. After the class job ends, the hold is
// held again: an outside job of 8 CPUs never fits there by known ends
// (8 > (22 − 16) × 1.25), one of 5 fits at that end.
func TestHoldWaitEstimateGivesTheHoldBack(t *testing.T) {
	clk := &fakeClock{t0}
	s := schedAt(t, clk, "here", origin(t0), holdBox(t0, 16, 0))
	placed(t, s.Submit(newJob("gate", "y", 20, gib, 600, onBox(), classJob())))
	s.mu.Lock()
	defer s.mu.Unlock()
	_, c := s.boxCand(newJob("o", "z", 8, gib, 600, onBox()))
	if c.held.CPUs != 0 {
		t.Fatalf("held now %+v, want nothing (the class uses 20 of a 16-CPU hold)", c.held)
	}
	if w := c.v.waitFor(c.rt, c.cpu, c.mem, c.hold, c.ak, clk.Now()); w < 1e9 {
		t.Fatalf("the outside job waits %.0f s, want never by known ends (the hold comes back with the class job's end)", w)
	}
	// 5 CPUs fit once the class job ended: 22 − 16 = 6 beside the hold.
	_, c = s.boxCand(newJob("o2", "z", 5, gib, 600, onBox()))
	if w := c.v.waitFor(c.rt, c.cpu, c.mem, c.hold, c.ak, clk.Now()); w < 500 || w > 700 {
		t.Fatalf("5 CPUs wait %.0f s, want the class job's end (~600 s)", w)
	}
}

// TestUnknownIsNotShort (SPEC §6.6): only a measured duration qualifies for
// the local fitsShort shortcut when origin is CPU-loaded; a 3 s family default
// (unknown) does not get the shortcut and offloads to a free peer.
func TestUnknownIsNotShort(t *testing.T) {
	for _, tc := range []struct {
		source string
		short  bool
	}{{"learned", true}, {"repo:other", true}, {"family:other", false}} {
		t.Run(tc.source, func(t *testing.T) {
			clk := &fakeClock{t0}
			busy := origin(t0)
			busy.Metrics.MemAvailable = 30 * gib
			// Fill origin CPUs (above normal 1.25x overcommit, within 2.0x fitsShort):
			// a measured short job runs locally via fitsShort; an unknown job offloads.
			s := schedAt(t, clk, "here", busy, holdBox(t0, 0, 0))
			placed(t, s.Submit(newJob("fill", "y", 18, gib, 600, withReq(func(r *proto.Requirements) { r.Prefer = proto.PreferLocal }))))
			j := newJob("w", "x", 1, gib, 3)
			j.Estimate.DurationSource = tc.source
			pl := placed(t, s.Submit(j))
			if tc.short {
				if pl.Node != "here" || !strings.Contains(pl.Reason, "too short to send elsewhere") {
					t.Fatalf("measured short job should run locally via fitsShort: %+v", pl)
				}
				return
			}
			if pl.Node != "box" {
				t.Fatalf("family default should not use short shortcut: %+v", pl)
			}
		})
	}
}
