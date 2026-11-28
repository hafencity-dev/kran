package metrics

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The containers kran jobs left in a runtime with memory of its own (SPEC
// §6.3): one a job created through kran's Docker proxy carries the
// kran.created_by label (a test database server left running for later
// jobs, a compose service), and it uses memory nobody books. kran counts
// each at the most it used since it started, at most its memory limit, so
// that admission and lending see it. Containers no kran job created (the
// machine's own services) are not counted so: their use is in the
// runtime's live reading, as before. The peak is what kran read (every
// docker stats, dockerStatsEvery) since the container started or since this
// daemon started, whichever is later: Docker reports no peak of its own on
// cgroup v2.

// othersInspectEvery is how often the start time of a known container is
// read again (a restart begins a new life: its peak starts again).
const othersInspectEvery = 30 * time.Second

type otherCtr struct {
	name      string
	createdBy string // its kran.created_by label: the job that created it through kran's proxy
	kran      bool   // carries kran.ns: one of kran's own
	started   string // State.StartedAt
	limit     int64  // HostConfig.Memory; 0: none
	peak      int64  // the most read since it started
	inspected time.Time
	seen      time.Time
}

// trackOthers updates the runtime's other containers from one docker stats
// read and sums them (othersBooked, othersUsed).
func (d *dockerProbe) trackOthers(ctx context.Context, info DockerInfo, stats []dockerStat, now time.Time) {
	d.mu.Lock()
	var ask []string
	for _, s := range stats {
		if s.id == "" {
			continue
		}
		o := d.others[s.id]
		if o == nil || now.Sub(o.inspected) >= othersInspectEvery {
			ask = append(ask, s.id)
		}
	}
	d.mu.Unlock()
	var got map[string]otherCtr
	if len(ask) > 0 {
		out, err := d.p.run(ctx, 10*time.Second, info.Binary, hostArgs(info.Host, append([]string{"inspect", "--format",
			`{{.Id}}{{"\t"}}{{index .Config.Labels "kran.ns"}}{{"\t"}}{{.State.StartedAt}}{{"\t"}}{{.HostConfig.Memory}}{{"\t"}}{{index .Config.Labels "kran.created_by"}}`}, ask...)...)...)
		if ctx.Err() != nil {
			return
		}
		// A container that went between the two reads makes inspect fail
		// for it alone; the others are in its output all the same.
		_ = err
		got = parseOthersInspect(string(out))
	}
	var active map[string]bool
	if f := d.p.opts.ActiveJobs; f != nil {
		ids := f()
		active = make(map[string]bool, len(ids))
		for _, id := range ids {
			active[id] = true
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.othersBooked, d.othersUsed, d.othersList = sumOthers(d.others, got, stats, now, active)
	d.othersAt = now
}

// sumOthers folds one stats read (and what inspect said, by ID) into the
// known containers, forgets those no longer listed, and returns Σ min(peak,
// limit) and Σ use now of the containers that are not kran's. A container
// whose creator is among the active jobs keeps its peak but is not counted:
// it is in its creator's reading and booked with it (SPEC §6.3), and from
// the creator's end on it counts at its peak again.
func sumOthers(known map[string]*otherCtr, inspected map[string]otherCtr, stats []dockerStat, now time.Time, active map[string]bool) (booked, used int64, list []proto.OtherContainer) {
	for id, c := range inspected {
		o := known[id]
		if o == nil || o.started != c.started {
			o = &otherCtr{} // new, or started again: a new life
			known[id] = o
		}
		o.kran, o.started, o.limit, o.createdBy, o.inspected = c.kran, c.started, c.limit, c.createdBy, now
	}
	for _, s := range stats {
		o := known[s.id]
		if o == nil {
			continue // not inspected yet: counted from the next read on
		}
		o.seen = now
		o.peak = max(o.peak, s.mem)
		if o.kran || o.createdBy == "" {
			// kran's own, or one no kran job created (the machine's own
			// services): its use is in the runtime's live reading, as it
			// always was; its kept peak, which only rises until it
			// restarts, would take room from every job there, the held
			// class's too (review, OOM round 2).
			continue
		}
		if active[o.createdBy] {
			continue // its creator's reading, booked with it
		}
		b := o.peak
		if lim := o.limit; lim > 0 && b > lim {
			b = lim
		} else if lim <= 0 && s.limit > 0 && b > s.limit {
			b = s.limit
		}
		booked += b
		used += s.mem
		list = append(list, proto.OtherContainer{Name: s.name, Counted: b, Used: s.mem, CreatedBy: o.createdBy})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Counted != list[j].Counted {
			return list[i].Counted > list[j].Counted
		}
		return list[i].Name < list[j].Name
	})
	for id, o := range known {
		if !o.seen.Equal(now) && now.Sub(o.seen) > othersInspectEvery {
			delete(known, id)
		}
	}
	return booked, used, list
}

// parseOthersInspect parses docker inspect lines
// "ID\tkran.ns\tStartedAt\tMemory[\tkran.created_by]".
func parseOthersInspect(s string) map[string]otherCtr {
	out := map[string]otherCtr{}
	for _, line := range strings.Split(s, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 4 || f[0] == "" {
			continue
		}
		by := ""
		if len(f) > 4 && strings.TrimSpace(f[4]) != "<no value>" {
			by = strings.TrimSpace(f[4])
		}
		lim, _ := strconv.ParseInt(strings.TrimSpace(f[3]), 10, 64)
		ns := strings.TrimSpace(f[1])
		out[f[0]] = otherCtr{kran: ns != "" && ns != "<no value>", started: strings.TrimSpace(f[2]), limit: lim, createdBy: by}
	}
	return out
}
