package metrics

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/dockercli"
)

// What each container a job left running holds is asked of the Engine API,
// one container at a time: docker stats shows usage less the inactive page
// cache only, so a database server that once read its files counts them.
const (
	// othersReadBudget bounds one round of reads and othersReadMax each of
	// them: a round the budget cuts short keeps the last good figures of the
	// rest, and the next one starts where it stopped.
	othersReadBudget = 3 * time.Second
	othersReadMax    = time.Second
)

// heldReader reads what the container id holds (dockercli.HeldMemory) from
// the engine at endpoint. false: the engine tells no page cache apart.
type heldReader func(ctx context.Context, endpoint, id string) (int64, bool, error)

// dockerAPIHeld is heldReader over the Engine API on a unix socket.
func dockerAPIHeld(ctx context.Context, endpoint, id string) (int64, bool, error) {
	var st struct {
		MemoryStats struct {
			Usage int64            `json:"usage"`
			Stats map[string]int64 `json:"stats"`
		} `json:"memory_stats"`
	}
	if err := dockerAPIGet(ctx, endpoint, "/containers/"+url.PathEscape(id)+"/stats?stream=false&one-shot=true", &st); err != nil {
		return 0, false, err
	}
	// No usage at all is no reading (a container between two lives).
	if st.MemoryStats.Usage <= 0 {
		return 0, false, nil
	}
	held, ok := dockercli.HeldMemory(st.MemoryStats.Usage, st.MemoryStats.Stats)
	return held, ok && held > 0, nil
}

// readHeld returns stats with held and split set for the containers kran
// jobs created that it could read. Without a reader or a unix socket none
// is set, and docker stats' figures stand (sumOthers).
func (d *dockerProbe) readHeld(ctx context.Context, info DockerInfo, stats []dockerStat, inspected map[string]otherCtr) []dockerStat {
	if d.held == nil || !strings.HasPrefix(info.Endpoint, "unix://") {
		return stats
	}
	out := append([]dockerStat(nil), stats...)
	var ask []int // indexes into out, by container ID
	d.mu.Lock()
	for i, s := range out {
		c, ok := inspected[s.id]
		if !ok {
			o := d.others[s.id]
			if o == nil {
				continue
			}
			c = *o
		}
		if !c.kran && c.createdBy != "" {
			ask = append(ask, i)
		}
	}
	start := d.heldNext
	d.mu.Unlock()
	if len(ask) == 0 {
		return out
	}
	sort.Slice(ask, func(a, b int) bool { return out[ask[a]].id < out[ask[b]].id })
	round, cancel := context.WithTimeout(ctx, othersReadBudget)
	defer cancel()
	next := 0
	for k := 0; k < len(ask) && round.Err() == nil; k++ {
		at := (start + k) % len(ask)
		i := ask[at]
		next = at + 1
		one, done := context.WithTimeout(round, othersReadMax)
		held, split, err := d.held(one, info.Endpoint, out[i].id)
		done()
		if err == nil && split {
			out[i].held, out[i].split = held, true
		}
	}
	d.mu.Lock()
	d.heldNext = next
	d.mu.Unlock()
	return out
}
