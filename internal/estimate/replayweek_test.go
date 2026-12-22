package estimate

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/replay"
)

// TestReplayWeekDurations puts a recorded history (KRAN_REPLAY_DB=<kran.db>)
// through a fresh estimator as it happened: a job is estimated when it was
// placed, from the runs that had ended by then, and observed when it ended.
// It reports how far the expected run on the node the job really went to
// (Estimate.Duration × Speed, the figure placement goes by) was from the
// run. The first day only teaches.
func TestReplayWeekDurations(t *testing.T) {
	path := os.Getenv(replay.Env)
	if path == "" {
		t.Skip("set " + replay.Env + " to a kran.db")
	}
	jobs, err := replay.Load(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) == 0 {
		t.Fatal("no finished jobs")
	}
	byEnd := make([]*proto.Job, 0, len(jobs))
	byPlaced := make([]*proto.Job, 0, len(jobs))
	for i := range jobs {
		j := &jobs[i]
		if !j.EndedAt.IsZero() {
			byEnd = append(byEnd, j)
		}
		if j.State == proto.JobSucceeded && !j.PlacedAt.IsZero() && j.Usage.WallSeconds >= 1 {
			byPlaced = append(byPlaced, j)
		}
	}
	sort.SliceStable(byEnd, func(a, b int) bool { return byEnd[a].EndedAt.Before(byEnd[b].EndedAt) })
	sort.SliceStable(byPlaced, func(a, b int) bool { return byPlaced[a].PlacedAt.Before(byPlaced[b].PlacedAt) })

	variants := []struct {
		name string
		edit func(*speedParams)
	}{
		{"default", func(*speedParams) {}},
	}
	if os.Getenv("KRAN_REPLAY_SWEEP") != "" {
		add := func(name string, f func(*speedParams)) {
			variants = append(variants, struct {
				name string
				edit func(*speedParams)
			}{name, f})
		}
		add("own runs there ignored", func(p *speedParams) { p.ownPrior = 1e12 })
		add("own runs there prior 1.5", func(p *speedParams) { p.ownPrior = 1.5 })
		add("alpha 0.2", func(p *speedParams) { p.alpha = 0.2 })
		add("alpha 0.45", func(p *speedParams) { p.alpha = 0.45 })
		add("rate 0.01", func(p *speedParams) { p.rate = 0.01 })
		add("rate 0.001", func(p *speedParams) { p.rate = 0.001 })
	}
	warm := jobs[0].QueuedAt.Add(24 * time.Hour)
	out := make([]string, len(variants))
	var wg sync.WaitGroup
	gate := make(chan struct{}, 5)
	for i, v := range variants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gate <- struct{}{}
			defer func() { <-gate }()
			e := NewWithOptions(nil, Options{Self: jobs[0].Origin}).(*estimator)
			v.edit(&e.sp)
			out[i] = v.name + "\n" + replayDurations(e, byEnd, byPlaced, warm, i == 0)
		}()
	}
	wg.Wait()
	for _, s := range out {
		t.Log(s)
	}
}

func replayDurations(e *estimator, byEnd, byPlaced []*proto.Job, warm time.Time, perNode bool) string {
	own, first, nodes := &errStat{}, &errStat{}, map[string]*errStat{}
	next := 0
	for _, j := range byPlaced {
		for next < len(byEnd) && !byEnd[next].EndedAt.After(j.PlacedAt) {
			e.Observe(byEnd[next])
			next++
		}
		est := e.Estimate(&j.Spec, j.Fingerprint, 20)
		if j.PlacedAt.Before(warm) {
			continue
		}
		want := est.Duration * e.Speed(j.Fingerprint, j.Node)
		s := first
		if est.DurationSource == "learned" {
			s = own
			if nodes[j.Node] == nil {
				nodes[j.Node] = &errStat{}
			}
			nodes[j.Node].add(want, j.Usage.WallSeconds)
		}
		s.add(want, j.Usage.WallSeconds)
	}
	s := fmt.Sprintf("  runs before: %s\n  first runs:  %s", own, first)
	if perNode {
		for _, n := range sortedNames(nodes) {
			s += fmt.Sprintf("\n    %-17s ×%.2f of the origin  %s", n, math.Exp(e.offsetLocked(n)-e.offsetLocked(e.selfName())), nodes[n])
		}
	}
	return s
}

// errStat collects ln(expected/actual) run times.
type errStat struct{ v []float64 }

func (s *errStat) add(want, got float64) {
	s.v = append(s.v, math.Log(math.Max(want, 0.1)/got))
}

func (s *errStat) String() string {
	if len(s.v) == 0 {
		return "no runs"
	}
	abs := make([]float64, len(s.v))
	in := 0
	for i, x := range s.v {
		abs[i] = math.Abs(x)
		if abs[i] <= math.Log(1.5) {
			in++
		}
	}
	return fmt.Sprintf("%5d runs, off by ×%.2f (median), ×%.2f (p90), %2.0f%% within ×1.5, expected/actual %.2f (median)",
		len(s.v), math.Exp(quantile(abs, 0.5)), math.Exp(quantile(abs, 0.9)), 100*float64(in)/float64(len(s.v)), math.Exp(quantile(s.v, 0.5)))
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
