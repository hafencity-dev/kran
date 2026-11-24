package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/store"
)

// Measured on 2026-11-23: a job running on macbook-temp for hours fell out of
// `kran jobs` once enough newer jobs had been queued, while `kran status`
// still showed it. Non-terminal jobs are always listed; the limit only cuts
// the finished history.
func TestJobsListKeepsActiveJobsWhateverTheLimit(t *testing.T) {
	stores := map[string]func(t *testing.T) store.Store{
		"mem": func(t *testing.T) store.Store { return newMemStore() },
		"sqlite": func(t *testing.T) store.Store {
			st, err := store.Open(filepath.Join(t.TempDir(), "kran.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			return st
		},
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			st := mk(t)
			d, err := New(Deps{Config: NodeConfig{Name: "a"}, Store: st, Sched: newFakeSched("a", alwaysLocal),
				Est: &fakeEst{}, Prober: newFakeProber("a"), NoListen: true, Dirs: Dirs{State: t.TempDir()}})
			if err != nil {
				t.Fatal(err)
			}
			base := time.Now().Add(-time.Hour)
			put := func(id string, state proto.JobState, owner, node string, i int) {
				j := proto.Job{Spec: proto.JobSpec{ID: id, Owner: proto.Owner{ID: owner, Name: owner}},
					State: state, Node: node, Origin: "a", QueuedAt: base.Add(time.Duration(i) * time.Second)}
				if state.Terminal() {
					j.EndedAt = j.QueuedAt.Add(time.Second)
				}
				if err := st.PutJob(context.Background(), &j); err != nil {
					t.Fatal(err)
				}
			}
			put("old-running", proto.JobRunning, "me", "mbt", 0)
			put("old-queued", proto.JobQueued, "other", "", 1)
			for i := 0; i < 30; i++ {
				put(fmt.Sprintf("done%02d", i), proto.JobSucceeded, "me", "mbt", 10+i)
			}
			// The daemon holds the active rows it restored.
			for _, id := range []string{"old-running", "old-queued"} {
				j, err := st.GetJob(context.Background(), id)
				if err != nil {
					t.Fatal(err)
				}
				d.jobs.add(d.jobs.newEntry(*j, nil))
			}
			// A stored active row no live entry holds (restore skipped it, a
			// persist failed) is not listed: status and cancel do not know it.
			put("orphan", proto.JobRunning, "me", "mbt", 2)
			// A live entry the store has not seen yet.
			e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "live-only", Owner: proto.Owner{ID: "me", Name: "me"}},
				State: proto.JobSyncing, Origin: "a", QueuedAt: base.Add(time.Second)}, nil)
			d.jobs.add(e)

			list := func(query string) []proto.Job {
				rec := httptest.NewRecorder()
				d.handleJobs(rec, httptest.NewRequest("GET", "/api/v1/jobs?"+query, nil))
				var jobs []proto.Job
				if err := json.Unmarshal(rec.Body.Bytes(), &jobs); err != nil {
					t.Fatal(err)
				}
				return jobs
			}
			ids := func(jobs []proto.Job) map[string]int {
				m := map[string]int{}
				for _, j := range jobs {
					m[j.Spec.ID]++
				}
				return m
			}
			for _, lim := range []string{"", "limit=5", "limit=1000"} {
				jobs := list(lim)
				m := ids(jobs)
				if m["orphan"] != 0 {
					t.Errorf("%q: a stored row without a live entry is listed", lim)
				}
				for _, id := range []string{"old-running", "old-queued", "live-only"} {
					if m[id] != 1 {
						t.Errorf("%q: %s listed %d times", lim, id, m[id])
					}
				}
				for id, n := range m {
					if n > 1 {
						t.Errorf("%q: %s duplicated", lim, id)
					}
				}
				for i := 1; i < len(jobs); i++ {
					if jobs[i].QueuedAt.After(jobs[i-1].QueuedAt) {
						t.Errorf("%q: not newest first at %d", lim, i)
					}
				}
			}
			if n := len(list("limit=5")); n != 3+5 {
				t.Errorf("limit=5: %d jobs, want 3 active + 5 finished", n)
			}
			if m := ids(list("owner=other&limit=1")); len(m) != 1 || m["old-queued"] != 1 {
				t.Errorf("owner filter: %v", m)
			}
			if m := ids(list("node=mbt&limit=1")); m["old-running"] != 1 || m["old-queued"] != 0 || m["live-only"] != 0 {
				t.Errorf("node filter: %v", m)
			}
			if m := ids(list("node=a&limit=1")); m["old-queued"] != 1 || m["live-only"] != 1 || m["old-running"] != 0 {
				t.Errorf("origin node filter: %v", m)
			}
			if m := ids(list("state=running&limit=1")); len(m) != 1 || m["old-running"] != 1 {
				t.Errorf("state running: %v", m)
			}
			if m := ids(list("state=succeeded&limit=2")); len(m) != 2 || m["old-running"] != 0 {
				t.Errorf("state succeeded: %v", m)
			}
		})
	}
}
