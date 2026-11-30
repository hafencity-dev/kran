package daemon

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The origin's spools within runtime.origin_spool_budget (SPEC §6.2).

type spoolFixture struct {
	t    *testing.T
	d    *Daemon
	dir  string
	now  time.Time
	size map[string]int64
}

func newSpoolFixture(t *testing.T, budget int64) *spoolFixture {
	st := newMemStore()
	d, err := New(Deps{Config: NodeConfig{Name: "a", OriginSpoolBudget: budget}, Store: st, Sched: newFakeSched("a", alwaysLocal),
		Est: &fakeEst{}, Prober: newFakeProber("a"), NoListen: true, Dirs: Dirs{State: t.TempDir()}})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	d.now = func() time.Time { return now }
	dir := d.deps.Dirs.spoolDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &spoolFixture{t: t, d: d, dir: dir, now: now, size: map[string]int64{}}
}

// job writes a spool of size bytes last written written ago, and a row in
// state that ended ended ago (zero: not ended).
func (f *spoolFixture) job(id string, size int64, written, ended time.Duration, state proto.JobState) {
	f.t.Helper()
	p := filepath.Join(f.dir, id)
	if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
		f.t.Fatal(err)
	}
	at := f.now.Add(-written)
	os.Chtimes(p, at, at)
	j := proto.Job{Spec: proto.JobSpec{ID: id}, State: state, Origin: "a", QueuedAt: f.now.Add(-ended - time.Minute)}
	if state.Terminal() {
		j.EndedAt = f.now.Add(-ended)
	}
	if err := f.d.deps.Store.PutJob(context.Background(), &j); err != nil {
		f.t.Fatal(err)
	}
	f.size[id] = size
}

func (f *spoolFixture) kept(id string) bool {
	_, err := os.Stat(filepath.Join(f.dir, id))
	return err == nil
}

// A spool the daemon still holds (its row already says final), a running
// job's, one younger than a day by its file or by its job's end, and one
// without a row all stay, whatever the budget; only the old final ones go.
// The last day over the budget is reported, not removed.
func TestOriginSpoolBudgetKeepsActiveAndYoungSpools(t *testing.T) {
	f := newSpoolFixture(t, 1000)
	f.job("held", 5000, 72*time.Hour, 72*time.Hour, proto.JobSucceeded) // final row, still in the daemon's table
	f.d.jobs.add(f.d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "held"}, State: proto.JobSucceeded}, nil))
	f.job("running", 5000, 72*time.Hour, 0, proto.JobRunning)
	f.job("youngfile", 3000, 2*time.Hour, 48*time.Hour, proto.JobFailed)
	f.job("youngend", 3000, 48*time.Hour, 23*time.Hour, proto.JobSucceeded)
	f.job("old", 4000, 72*time.Hour, 72*time.Hour, proto.JobCanceled)
	os.WriteFile(filepath.Join(f.dir, "norow"), make([]byte, 5000), 0o600)
	os.Chtimes(filepath.Join(f.dir, "norow"), f.now.Add(-96*time.Hour), f.now.Add(-96*time.Hour))
	r := f.d.trimOriginSpools(context.Background(), false)
	for _, id := range []string{"held", "running", "youngfile", "youngend", "norow"} {
		if !f.kept(id) {
			t.Errorf("%s was removed", id)
		}
	}
	if f.kept("old") || r.Removed != 1 || r.Freed != 4000 {
		t.Errorf("old kept=%t, result %+v: want only old removed", f.kept("old"), r)
	}
	if r.Before != 10000 || r.After != 6000 || r.YoungOver != 6000 || r.Day != 6000 {
		t.Errorf("result %+v: want before 10000 (final, not held), after 6000, all of it from the last day", r)
	}
	if at, ok := spoolGone(f.dir, "old"); !ok || !at.Equal(f.now.UTC().Truncate(time.Second)) {
		t.Errorf("tombstone %v %t", at, ok)
	}
}

// Over the budget the oldest final spools go first (by their job's end),
// and only until the rest fits.
func TestOriginSpoolBudgetRemovesOldestFirst(t *testing.T) {
	f := newSpoolFixture(t, 2500)
	f.job("d5", 1000, 30*time.Hour, 5*24*time.Hour, proto.JobSucceeded) // written late, ended first
	f.job("d4", 1000, 4*24*time.Hour, 4*24*time.Hour, proto.JobFailed)
	f.job("d3", 1000, 3*24*time.Hour, 3*24*time.Hour, proto.JobSucceeded)
	f.job("d2", 1000, 2*24*time.Hour, 2*24*time.Hour, proto.JobSucceeded)
	r := f.d.trimOriginSpools(context.Background(), false)
	got := []bool{f.kept("d5"), f.kept("d4"), f.kept("d3"), f.kept("d2")}
	if got[0] || got[1] || !got[2] || !got[3] || r.Removed != 2 || r.After != 2000 {
		t.Errorf("kept d5,d4,d3,d2 = %v, result %+v: want the two that ended first removed", got, r)
	}
	// Within the budget nothing goes; no bound: nothing goes.
	for _, b := range []int64{2000, -1} {
		f.d.cfg.OriginSpoolBudget = b
		if r := f.d.trimOriginSpools(context.Background(), false); r.Removed != 0 {
			t.Errorf("budget %d: removed %d", b, r.Removed)
		}
	}
}

// The dry run's numbers are the real pass's, and it removes nothing.
func TestOriginSpoolDryRunEqualsTheRealPass(t *testing.T) {
	f := newSpoolFixture(t, 3000)
	for i, id := range []string{"a1", "a2", "a3", "a4", "a5"} {
		f.job(id, int64(1000*(i+1)), time.Duration(48+i)*time.Hour, time.Duration(48+i)*time.Hour, proto.JobSucceeded)
	}
	f.job("y", 2000, time.Hour, time.Hour, proto.JobSucceeded)
	dry := f.d.trimOriginSpools(context.Background(), true)
	for id := range f.size {
		if !f.kept(id) {
			t.Fatalf("the dry run removed %s", id)
		}
	}
	real := f.d.trimOriginSpools(context.Background(), false)
	if dry != real || real.Removed == 0 {
		t.Errorf("dry %+v, real %+v", dry, real)
	}
}

// kran logs of a job whose spool the budget removed says so and when; one
// whose spool aged out says the old sentence.
func TestLogsOfARemovedSpoolSaySo(t *testing.T) {
	f := newSpoolFixture(t, 0)
	f.d.cfg.OriginSpoolBudget = 1
	f.job("gone", 5000, 72*time.Hour, 72*time.Hour, proto.JobSucceeded)
	f.job("aged", 10, 72*time.Hour, 72*time.Hour, proto.JobSucceeded)
	f.d.trimOriginSpools(context.Background(), false)
	os.Remove(filepath.Join(f.dir, "aged"))
	os.Remove(filepath.Join(f.dir, "aged"+spoolGoneSuffix))
	get := func(id string) (int, string) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/v1/jobs/"+id+"/log", nil)
		req.SetPathValue("id", id)
		f.d.handleLog(rec, req)
		return rec.Code, rec.Body.String()
	}
	code, body := get("gone")
	want := "the output of job gone was removed by the origin's spool budget on " + f.now.Local().Format("2006-01-02 15:04")
	if code != 404 || !strings.Contains(body, want) {
		t.Errorf("%d %s: want %q", code, body, want)
	}
	// Neither spool nor tombstone, a final row: the plain thing it knows.
	if code, body = get("aged"); code != 404 || !strings.Contains(body, "no output is kept for job aged any more") {
		t.Errorf("%d %s", code, body)
	}
	// Asking never recreates a removed spool (review N3).
	for _, id := range []string{"gone", "aged"} {
		if f.kept(id) {
			t.Errorf("kran logs recreated the spool of %s", id)
		}
	}
}

// A job the daemon takes up between the listing and the delete keeps its
// spool: the delete looks again (review mutation C).
func TestOriginSpoolKeepsAJobHeldBetweenListingAndDelete(t *testing.T) {
	f := newSpoolFixture(t, 1)
	f.job("flip", 5000, 72*time.Hour, 72*time.Hour, proto.JobSucceeded)
	f.job("other", 5000, 73*time.Hour, 73*time.Hour, proto.JobSucceeded)
	calls := 0
	p := originSpoolPass{dir: f.dir, budget: 1, now: f.now,
		active: func(id string) bool {
			if id != "flip" {
				return false
			}
			calls++
			return calls > 1 // not held at the listing, held at the delete
		},
		final: func(id string) (time.Time, bool) { return f.now.Add(-72 * time.Hour), true },
	}
	r := p.run()
	if !f.kept("flip") || f.kept("other") || r.Removed != 1 || calls < 2 {
		t.Errorf("flip kept %t, other kept %t, %+v, active asked %d times: the job held at the delete must keep its spool", f.kept("flip"), f.kept("other"), r, calls)
	}
}

// On a disk too full for the tombstone the spool still goes (the case the
// budget exists for), and the pass counts the missing note (review N1).
func TestOriginSpoolRemovesWhenTheTombstoneCannotBeWritten(t *testing.T) {
	f := newSpoolFixture(t, 1)
	f.job("full", 5000, 72*time.Hour, 72*time.Hour, proto.JobSucceeded)
	if err := os.Mkdir(filepath.Join(f.dir, "full"+spoolGoneSuffix), 0o700); err != nil { // the write fails as on ENOSPC
		t.Fatal(err)
	}
	r := f.d.trimOriginSpools(context.Background(), false)
	if f.kept("full") || r.Removed != 1 || r.TombFailed != 1 {
		t.Errorf("kept %t, %+v: want removed with one missing tombstone", f.kept("full"), r)
	}
}

// Two passes that pick the same spool (the janitor and kran trim): the
// second finds it gone and leaves the first's tombstone (review N2).
func TestOriginSpoolSecondPassKeepsTheFirstsTombstone(t *testing.T) {
	f := newSpoolFixture(t, 1)
	f.job("twice", 5000, 72*time.Hour, 72*time.Hour, proto.JobSucceeded)
	first := originSpoolPass{dir: f.dir, budget: 1, now: f.now, active: func(string) bool { return false },
		final: func(string) (time.Time, bool) { return f.now.Add(-72 * time.Hour), true }}
	if removed, _ := first.removeSpool("twice"); !removed {
		t.Fatal("the first pass did not remove it")
	}
	second := first
	second.now = f.now.Add(time.Minute)
	if removed, _ := second.removeSpool("twice"); removed {
		t.Error("the second pass claims a spool the first removed")
	}
	if at, ok := spoolGone(f.dir, "twice"); !ok || !at.Equal(f.now.UTC().Truncate(time.Second)) {
		t.Errorf("tombstone %v %t: want the first pass's", at, ok)
	}
}

// The node's state carries the last pass's count (kran doctor reads it).
func TestTheNodeStateCarriesTheOriginSpoolCount(t *testing.T) {
	f := newSpoolFixture(t, 1000)
	if ns := f.d.selfNodeState(f.d.deps.Sched.Snapshot()); ns.OriginSpool != nil {
		t.Fatalf("a count before any pass: %+v", ns.OriginSpool)
	}
	want := &proto.OriginSpoolStatus{Kept: 6000, Budget: 1000, Day: 6000, At: f.now.UTC()}
	f.d.originSpool.Store(want)
	if ns := f.d.selfNodeState(f.d.deps.Sched.Snapshot()); ns.OriginSpool == nil || *ns.OriginSpool != *want {
		t.Errorf("node state %+v", ns.OriginSpool)
	}
}
