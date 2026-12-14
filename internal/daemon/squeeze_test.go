package daemon

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A memory squeeze (SPEC §6.3): b lends memory and runs three jobs of a,
// one of normal priority and two of low priority that may be started
// again. Its available memory falls below the headroom its system keeps:
// b ends the youngest low-priority job (KILL), whose exit says why, and a
// starts it again; the older low-priority job and the normal one are
// never signalled once the squeeze is over, and both finish as they would.
func TestSqueezeEndsTheYoungestLowPriorityJobAndItStartsAgain(t *testing.T) {
	_, a, b := twoNodesWith(t, func(a, b *testNode) {
		lend := []string{proto.LendCPUs, proto.LendMem}
		b.cfg.Accept.Lend = &lend
		b.prober.mu.Lock()
		b.prober.info.OS = "linux"
		b.prober.mu.Unlock()
	})
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	run := func(script string, prio proto.Priority) chan *cliResult {
		spec := rerunSpec(ws, script, true)
		spec.Priority = prio
		done := make(chan *cliResult, 1)
		go func() {
			res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
			if err != nil {
				t.Errorf("%q: %v", script, err)
			}
			done <- res
		}()
		return done
	}
	normal := run(`echo old-normal; sleep 6; echo normal-done`, proto.PriorityNormal)
	waitFor(t, 20*time.Second, "b runs the normal job", func() bool { return b.exec.startedCount() == 1 })
	oldLow := run(`echo old-low; sleep 6; echo old-low-done`, proto.PriorityLow)
	waitFor(t, 20*time.Second, "b runs the older low job", func() bool { return b.exec.startedCount() == 2 })
	// The young job's second attempt (its ID ends in -r2) finishes at once.
	young := run(`case "$KRAN_JOB_ID" in *-r2) echo young-second;; *) echo young-first; sleep 60;; esac`, proto.PriorityLow)
	var youngID string
	waitFor(t, 20*time.Second, "b runs the young low job", func() bool {
		if b.exec.startedCount() != 3 {
			return false
		}
		for _, g := range viewOf(b, "b").Guests {
			if strings.Contains(strings.Join(g.Argv, " "), "young-first") {
				youngID = g.ID
			}
		}
		return youngID != ""
	})

	setAvail := func(v int64) {
		b.prober.mu.Lock()
		b.prober.m.MemAvailable = v
		b.prober.mu.Unlock()
	}
	setAvail(1 << 30) // below 5 % of its 64 GiB
	waitFor(t, 20*time.Second, "b ends the young job", func() bool {
		s := b.exec.signalsTo(youngID)
		return len(s) > 0 && s[0] == "KILL"
	})
	setAvail(48 << 30) // the squeeze is over: nothing else is ended

	var yr *cliResult
	select {
	case yr = <-young:
	case <-ctx.Done():
		t.Fatal("the young job did not finish")
	}
	if yr == nil || yr.exit == nil || yr.exit.Code != 0 {
		t.Fatalf("the young job's end: %+v", yr)
	}
	ns := rerunNotices(yr)
	if len(ns) != 1 || !strings.Contains(ns[0].Message, "kran ended it under memory pressure on b") ||
		!strings.Contains(ns[0].Message, "attempt 2 starts") {
		t.Fatalf("notices %+v", ns)
	}
	if out := yr.out(); !strings.Contains(out, "kran: attempt 1 ended here: kran ended it under memory pressure on b") || !strings.Contains(out, "young-second") {
		t.Fatalf("output %q", out)
	}
	j := waitJobState(t, a, yr.jobID, proto.JobSucceeded)
	if j.Attempt != 2 || !reflect.DeepEqual(j.EvictedBy, []string{proto.EndPressure}) || !j.Spec.Req.Firm ||
		len(j.Evicted) != 1 || !strings.Contains(j.Evicted[0], "the youngest low-priority job there") {
		t.Fatalf("the young job's record: attempt %d, evicted by %q, firm %v, evicted %q", j.Attempt, j.EvictedBy, j.Spec.Req.Firm, j.Evicted)
	}
	for name, ch := range map[string]chan *cliResult{"normal": normal, "older low": oldLow} {
		var r *cliResult
		select {
		case r = <-ch:
		case <-ctx.Done():
			t.Fatalf("the %s job did not finish", name)
		}
		if r == nil || r.exit == nil || r.exit.Code != 0 || r.exit.Node != "b" || len(rerunNotices(r)) != 0 {
			t.Fatalf("the %s job's end: %+v", name, r)
		}
		if s := b.exec.signalsTo(r.jobID); len(s) != 0 {
			t.Fatalf("the %s job got signals %v: only the youngest low-priority job is ended", name, s)
		}
	}
	waitFor(t, 10*time.Second, "b counts the squeeze end", func() bool { return viewOf(b, "b").EvictedToday == 1 })
}

// squeezedPools: a VM's good reading below its headroom is a squeeze of
// that runtime; a Linux machine below its own, of the machine; readings
// from before the last end, a stale or missing reading, and a Mac's own
// memory are none.
func TestSqueezedPools(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	vm := proto.Runtime{Kind: proto.RuntimeContainer, OS: "linux", CPUs: 8, Mem: 16 << 30, Available: true}
	info := func(os string) proto.NodeInfo {
		return proto.NodeInfo{Name: "n", OS: os, MemTotal: 48 << 30, Runtimes: []proto.Runtime{vm}}
	}
	metrics := func(hostAvail, vmAvail int64, at time.Time) proto.NodeMetrics {
		return proto.NodeMetrics{Time: at, MemAvailable: hostAvail, Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{
			proto.RuntimeContainer: {Inside: &proto.RuntimeInside{Time: at, MemTotal: 16 << 30, MemAvailable: vmAvail, MemFree: vmAvail}}}}
	}
	for _, tc := range []struct {
		name  string
		info  proto.NodeInfo
		m     proto.NodeMetrics
		since time.Time
		want  []proto.RuntimeKind
	}{
		{"VM fine", info("darwin"), metrics(10<<30, 4<<30, now), time.Time{}, nil},
		{"VM below its headroom", info("darwin"), metrics(10<<30, 600<<20, now), time.Time{}, []proto.RuntimeKind{proto.RuntimeContainer}},
		{"a Mac's own memory is not judged", info("darwin"), metrics(1<<30, 4<<30, now), time.Time{}, nil},
		{"a Linux machine below its headroom", info("linux"), metrics(1<<30, 4<<30, now), time.Time{}, []proto.RuntimeKind{""}},
		{"a reading from before the last end", info("darwin"), metrics(10<<30, 600<<20, now), now, nil},
		{"a stale reading", info("linux"), metrics(1<<30, 600<<20, now.Add(-10*time.Minute)), time.Time{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []proto.RuntimeKind
			for _, sc := range squeezedPools(tc.info, tc.m, now, tc.since) {
				got = append(got, sc.kind)
				if !strings.Contains(sc.why, "available, below the") {
					t.Errorf("why %q", sc.why)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("squeezed %q, want %q", got, tc.want)
			}
		})
	}
}

// youngestSqueezable picks the last started job that is of low priority,
// may be started again, is neither firm nor kept, not already ending, and
// in the pool; never one of normal or high priority.
func TestYoungestSqueezable(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	mk := func(id string, prio proto.Priority, startedMin int, mut func(j *tjob)) *tjob {
		j := &tjob{ID: id, Priority: prio, Rerun: true, started: true, Runtime: proto.RuntimeContainer,
			startedAt: t0.Add(time.Duration(startedMin) * time.Minute)}
		if mut != nil {
			mut(j)
		}
		return j
	}
	jobs := map[string]*tjob{
		"old-low":    mk("old-low", proto.PriorityLow, 0, nil),
		"young-norm": mk("young-norm", proto.PriorityNormal, 9, nil),
		"young-high": mk("young-high", proto.PriorityHigh, 9, nil),
		"no-rerun":   mk("no-rerun", proto.PriorityLow, 8, func(j *tjob) { j.Rerun = false }),
		"firm":       mk("firm", proto.PriorityLow, 8, func(j *tjob) { j.Firm = true }),
		"kept":       mk("kept", proto.PriorityLow, 8, func(j *tjob) { j.Kept = true }),
		"ending":     mk("ending", proto.PriorityLow, 8, func(j *tjob) { j.holdEnd = "for the class" }),
		"native":     mk("native", proto.PriorityLow, 7, func(j *tjob) { j.Runtime = proto.RuntimeNative }),
		"mid-low":    mk("mid-low", proto.PriorityLow, 5, nil),
	}
	if j := youngestSqueezable(jobs, proto.RuntimeContainer); j == nil || j.ID != "mid-low" {
		t.Fatalf("picked %+v in the VM, want mid-low", j)
	}
	if j := youngestSqueezable(jobs, ""); j == nil || j.ID != "native" {
		t.Fatalf("picked %+v on the machine, want native (the youngest of all pools)", j)
	}
	for _, id := range []string{"old-low", "mid-low", "native"} {
		jobs[id].Priority = proto.PriorityNormal
	}
	if j := youngestSqueezable(jobs, ""); j != nil {
		t.Fatalf("picked %s with no low-priority job left that may be ended", j.ID)
	}
}

// squeezeExit: kran's end (exit 125, evicted, pressure_evicted), never the
// command's; a job that finished by itself keeps its own exit.
func TestSqueezeExit(t *testing.T) {
	j := &tjob{squeezeEnd: "b ended it under memory pressure (…): it was the youngest low-priority job there; kran's doing, not the command's"}
	ex := j.squeezeExit(proto.Exit{State: proto.JobFailed, Code: 137, OwnCap: true})
	if ex.State != proto.JobInfraErr || ex.Code != proto.ExitInfra || !ex.Evicted || !ex.PressureEvicted || ex.OwnCap || ex.Reason != j.squeezeEnd {
		t.Fatalf("exit %+v", ex)
	}
	if ok := j.squeezeExit(proto.Exit{State: proto.JobSucceeded}); ok.State != proto.JobSucceeded || ok.Evicted {
		t.Fatalf("a finished job's exit %+v", ok)
	}
}

// Once a squeezed victim has exited and a fresh reading taken after its exit
// still shows available memory below headroom, squeezeLocked reclaims the next
// youngest low-priority job after the short 3s settle window (not stalling 15s
// while the kernel OOM killer fires).
func TestSqueezeReclaimsAgainAfterShortSettleAndFreshReading(t *testing.T) {
	c := newCluster(t, "b")
	b := c.nodes["b"]
	lend := []string{proto.LendCPUs, proto.LendMem}
	b.cfg.Accept.Lend = &lend
	b.prober.mu.Lock()
	b.prober.info.OS = "linux"
	b.prober.mu.Unlock()
	d := b.start()

	t0 := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	d.target.mu.Lock()
	defer d.target.mu.Unlock()
	j1 := &tjob{ID: "low-old", Origin: "a", Priority: proto.PriorityLow, Rerun: true, started: true, startedAt: t0}
	j2 := &tjob{ID: "low-new", Origin: "a", Priority: proto.PriorityLow, Rerun: true, started: true, startedAt: t0.Add(time.Minute)}
	d.target.jobs[j1.ID] = j1
	d.target.jobs[j2.ID] = j2

	setReading := func(at time.Time, avail int64) {
		b.prober.mu.Lock()
		b.prober.m.Time = at
		b.prober.m.MemAvailable = avail
		b.prober.mu.Unlock()
	}

	// First squeeze kills low-new at t0+2m.
	now := t0.Add(2 * time.Minute)
	setReading(now, 1<<30)
	d.target.squeezeLocked(now)
	if j2.squeezeEnd == "" || j1.squeezeEnd != "" {
		t.Fatalf("first squeeze: j2=%q j1=%q", j2.squeezeEnd, j1.squeezeEnd)
	}

	// Victim j2 exits at +1s; at +2s (before 3s settle) j1 must NOT be killed yet.
	j2.ended = true
	j2.endedAt = now.Add(time.Second)
	setReading(now.Add(2*time.Second), 1<<30)
	d.target.squeezeLocked(now.Add(2 * time.Second))
	if j1.squeezeEnd != "" {
		t.Fatalf("killed second victim before squeezeSettle: %q", j1.squeezeEnd)
	}

	// At +4s (> 3s settle, < 15s old settle) with a reading taken AFTER j2.endedAt:
	// j1 must be reclaimed promptly!
	setReading(now.Add(4*time.Second), 1<<30)
	d.target.squeezeLocked(now.Add(4 * time.Second))
	if j1.squeezeEnd == "" {
		t.Fatalf("expected second squeeze after 4s settle + fresh post-exit reading, got none")
	}
}
