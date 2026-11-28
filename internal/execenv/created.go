package execenv

import (
	"context"
	"time"
)

// A container job's reading includes the containers it created through
// kran's Docker proxy (SPEC §6.3): an e2e stack it brought up with compose,
// a test runner it started in a container, a BuildKit builder. Their work
// is the job's work; without them an orchestrator reads 0 CPUs and a few
// MiB, is "idle" by its readings and keeps its whole ask for its whole run,
// and in a runtime with memory of its own its containers were counted at
// their peaks besides. Only the live reading for the books includes them:
// the job's peak, need and memory by age stay its own container's, so its
// cap, its cap's judgement and its estimates do not change with this.

const (
	// createdListEvery: how often the containers labelled with the job are
	// listed again; createdReadEvery: how often each is read.
	createdListEvery = 10 * time.Second
	createdReadEvery = 5 * time.Second
	// createdBudget bounds one list or read of them all, so a slow engine
	// delays the job's own sample by at most this much.
	createdBudget = 5 * time.Second
	// createdReadMax bounds the read of one container, so one that hangs
	// (stuck in its removal) leaves time for the others.
	createdReadMax = 2 * time.Second
	// createdStale: a container whose last reading is older is no longer
	// known well enough to leave its peak uncounted (measures).
	createdStale = time.Minute
)

// createdCtr is the last reading of one container the job created.
type createdCtr struct {
	need int64   // memory the kernel cannot take back (statsSample.need)
	cpu  float64 // cumulative CPU seconds at at
	at   time.Time
	rate float64 // CPUs between the last two readings (0 after the first)
}

// createdReader measures the running containers labelled
// kran.created_by=<job>. It belongs to the job's sampling goroutine alone.
type createdReader struct {
	// list returns the IDs of the job's running containers; read returns
	// one stats sample of one of them.
	list func(ctx context.Context) ([]string, error)
	read func(ctx context.Context, id string) (statsSample, error)
	// budget and readMax: createdBudget and createdReadMax (tests: less).
	budget, readMax time.Duration

	listedAt, readAt time.Time
	listedOK         time.Time // the last list that succeeded
	ids              []string
	next             int // where the next read round starts in ids
	last             map[string]createdCtr
}

// newCreatedReader reads the job's containers over the Docker API.
func newCreatedReader(api *dockerAPI, job string) *createdReader {
	return &createdReader{
		list: func(ctx context.Context) ([]string, error) {
			cs, err := api.containers(ctx, createdByLabel+"="+job)
			if err != nil {
				return nil, err
			}
			var ids []string
			for _, c := range cs {
				// A container that ended (a compose run's finished step) or
				// was never started uses nothing.
				// A paused one keeps its memory; a restarting one is
				// about to use it again.
				if createdLive(c.State) && c.Labels[createdByLabel] == job {
					ids = append(ids, c.ID)
				}
			}
			return ids, nil
		},
		read:   api.stats,
		budget: createdBudget, readMax: createdReadMax,
	}
}

// use is what the job's created containers use now: Σ their memory without
// reclaimable page cache and Σ their CPU rates. Between lists and reads it
// returns the last figures. A container that cannot be read keeps its last
// reading until a list no longer names it; a list that fails keeps the
// containers known.
func (r *createdReader) use(now time.Time) (mem int64, cpus float64) {
	if r.last == nil {
		r.last = map[string]createdCtr{}
	}
	if r.listedAt.IsZero() || now.Sub(r.listedAt) >= createdListEvery {
		ctx, cancel := context.WithTimeout(context.Background(), r.budgetOr())
		ids, err := r.list(ctx)
		cancel()
		r.listedAt = now
		if err == nil {
			r.listedOK = now
			r.ids = ids
			keep := make(map[string]bool, len(ids))
			for _, id := range ids {
				keep[id] = true
			}
			for id := range r.last {
				if !keep[id] {
					delete(r.last, id)
				}
			}
			r.readAt = time.Time{} // read the new set at once
		}
	}
	if len(r.ids) > 0 && (r.readAt.IsZero() || now.Sub(r.readAt) >= createdReadEvery) {
		r.readAt = now
		ctx, cancel := context.WithTimeout(context.Background(), r.budgetOr())
		// Each round starts where the last one stopped, so a slow engine
		// that cuts a round short still reads every container in turn.
		n := len(r.ids)
		start := r.next % n
		for k := 0; k < n; k++ {
			if ctx.Err() != nil {
				break
			}
			id := r.ids[(start+k)%n]
			r.next = (start + k + 1) % n
			rctx, rcancel := context.WithTimeout(ctx, r.readMaxOr())
			st, err := r.read(rctx, id)
			rcancel()
			if err != nil {
				continue
			}
			c := createdCtr{need: st.need, cpu: st.cpu, at: now}
			if prev, ok := r.last[id]; ok && st.cpu >= prev.cpu && now.After(prev.at) {
				c.rate = (st.cpu - prev.cpu) / now.Sub(prev.at).Seconds()
			}
			r.last[id] = c
		}
		cancel()
	}
	for _, id := range r.ids {
		if c, ok := r.last[id]; ok {
			mem += c.need
			cpus += c.rate
		}
	}
	return mem, cpus
}

// measures reports whether the reader knows the job's containers now: a list
// succeeded within the last three list intervals. Only then does the node
// leave those containers out of the runtime's other containers
// (liveSample.Created): a reader that cannot list them would leave them
// counted nowhere but in the live memory.
//
// And every container listed has been read within createdStale: one that
// never was, or not lately, is not in the job's reading as it is now, so
// the node keeps counting the job's containers at their peaks.
func (r *createdReader) measures(now time.Time) bool {
	if r.listedOK.IsZero() || now.Sub(r.listedOK) > 3*createdListEvery {
		return false
	}
	for _, id := range r.ids {
		if c, ok := r.last[id]; !ok || now.Sub(c.at) > createdStale {
			return false
		}
	}
	return true
}

// createdLive reports a container state that holds memory: running, paused
// or restarting (not created, exited, dead or being removed).
func createdLive(state string) bool {
	switch state {
	case "running", "paused", "restarting":
		return true
	}
	return false
}

func (r *createdReader) budgetOr() time.Duration {
	if r.budget > 0 {
		return r.budget
	}
	return createdBudget
}

func (r *createdReader) readMaxOr() time.Duration {
	if r.readMax > 0 {
		return r.readMax
	}
	return createdReadMax
}
