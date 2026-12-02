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
// what each one holds, the memory its kernel cannot take back (usage less
// the page cache on the file LRUs, dockercli.HeldMemory), so that
// admission and lending see it. Containers no kran job created (the
// machine's own services) are not counted so: their use is in the
// runtime's live reading, as before. The most each held is what kran read
// (otherread.go, with every docker stats) since the container started,
// kept across a daemon restart and an upgrade (persist.go); it is never
// lowered within one life of a container.

// othersInspectEvery is how often the start time of a known container is
// read again (a restart of the container begins a new life: its peak
// starts again; a restart of the daemon does not, persist.go).
const othersInspectEvery = 30 * time.Second

// A container at rest is booked by its use (SPEC §6.3): its creator
// has not run, and its readings came at most othersStaleKeep apart, for the
// window (Options.OthersWindow), and the most it held in it (its level) plus
// a margin (recentBooking) stays under its peak. It is then booked at that,
// and says in Lends what of its peak lies above; together the resting
// containers give back Σ Lends less the largest few (Options.OthersWakes,
// lentOf), kept for servers waking to their peaks before a reading shows it.
// The level only falls while it rests, and the first reading above its
// booking ends the rest: from that reading on it counts at its peak again,
// for a window at least. Nothing is given back on a stale reading.
const (
	// DefaultOthersWindow: twice the 5 minutes a job's booking and an idle
	// reading are judged by; a server used again within it never counts
	// below that use.
	DefaultOthersWindow = 10 * time.Minute
	// DefaultOthersWakes: the test servers come in pairs (one job leases
	// two at once), so room for two wakes stays.
	DefaultOthersWakes = 2
	// othersStaleKeep: how long what a container holds stands after its last
	// good reading (marked stale), and the longest gap between two readings
	// that keeps a container's recent behaviour: more than the 2 minutes the
	// stats reads back off to after a failure. Past it the figure is not
	// read.
	othersStaleKeep = 3 * time.Minute
	// othersBucket: the readings are kept as the most of each such bucket,
	// so a container keeps about window / othersBucket of them.
	othersBucket = 30 * time.Second
	// othersMargin is the least margin over the level: an idle database
	// server drifts by tens of MiB without waking.
	othersMargin = 256 << 20
)

// recentBooking is what a container resting at level is booked at: the level
// and a quarter of it, at least othersMargin more.
func recentBooking(level int64) int64 { return level + max(level/4, othersMargin) }

// span is the most a container held in one othersBucket.
type span struct {
	at time.Time // start of the bucket
	hi int64
}

type otherCtr struct {
	name      string // as the last stats read named it
	createdBy string // its kran.created_by label: the job that created it through kran's proxy
	kran      bool   // carries kran.ns: one of kran's own
	started   string // State.StartedAt
	limit     int64  // HostConfig.Memory; 0: none
	statLimit int64  // the limit the last stats read showed (0: none)
	statMem   int64  // what the last stats read showed it use, file cache in part included (0: nothing)
	inspected time.Time
	seen      time.Time

	peak int64 // the most it held since it started
	// carried: peak is an older kran's (it counted page cache: persist.go);
	// heldPeak is the most this build read it hold in this life, what the
	// room kept for its wake rests on where the host reads short (SPEC
	// §6.3). Without carried, heldPeak is peak.
	carried  bool
	heldPeak int64
	used     int64     // what it held at its last good reading
	readAt   time.Time // that reading; zero: never read
	// split: the figures leave the page cache out. false: the engine gave
	// no such reading, and they are docker stats', which count part of it.
	split bool

	// Its recent behaviour: since is when the unbroken stretch of readings
	// without its creator running began (zero: none), spans the most it
	// held per bucket within the last window of that stretch, and, while it
	// rests, level the level it rests at (it only falls).
	since time.Time
	spans []span
	rests bool
	level int64
}

// bound is its peak, at most its memory limit (the one inspect read, else
// the one the last stats read showed): the most it counts at.
func (o *otherCtr) bound() int64 {
	b := o.peak
	if lim := o.limit; lim > 0 && b > lim {
		b = lim
	} else if lim <= 0 && o.statLimit > 0 && b > o.statLimit {
		b = o.statLimit
	}
	return b
}

// forget ends its rest and drops its recent behaviour: it counts at its
// peak, and the window starts again at its next reading.
func (o *otherCtr) forget() { o.since, o.spans, o.rests, o.level = time.Time{}, nil, false, 0 }

// read folds one good reading of mem at now into the container: its peak,
// what it holds, and its rest. A gap over othersStaleKeep, its creator
// running, or a reading above its rest booking ends the stretch; after a
// window of it with room under its peak it rests at the most it held in that
// window; while it rests the level follows that most down, never up.
func (o *otherCtr) read(mem int64, now time.Time, creatorRuns bool, window time.Duration) {
	gap := !o.readAt.IsZero() && now.Sub(o.readAt) > othersStaleKeep
	woke := o.rests && mem > recentBooking(o.level)
	o.peak = max(o.peak, mem)
	o.heldPeak = max(o.heldPeak, mem)
	o.used, o.readAt = mem, now
	if creatorRuns || gap || woke {
		o.forget()
	}
	if creatorRuns {
		return // in its creator's reading (countOthers)
	}
	if o.since.IsZero() {
		o.since = now
	}
	if n := len(o.spans); n > 0 && now.Sub(o.spans[n-1].at) < othersBucket {
		o.spans[n-1].hi = max(o.spans[n-1].hi, mem)
	} else {
		o.spans = append(o.spans, span{at: now, hi: mem})
	}
	// A bucket counts while any part of it is within the last window.
	for len(o.spans) > 0 && now.Sub(o.spans[0].at) > window+othersBucket {
		o.spans = o.spans[1:]
	}
	top := int64(0)
	for _, s := range o.spans {
		top = max(top, s.hi)
	}
	switch {
	case o.rests:
		o.level = min(o.level, top)
	case now.Sub(o.since) >= window && recentBooking(top) < o.bound():
		o.rests, o.level = true, top
	}
}

// trackOthers updates the runtime's other containers from one docker stats
// read and sums them (othersBooked, othersUsed).
func (d *dockerProbe) trackOthers(ctx context.Context, info DockerInfo, stats []dockerStat, now time.Time) {
	d.mu.Lock()
	d.loadOthers()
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
	stats = d.readHeld(ctx, info, stats, got)
	if ctx.Err() != nil {
		return
	}
	active, running := d.activeJobs(), d.runningJobs()
	d.mu.Lock()
	d.adoptRestored(got)
	d.othersBooked, d.othersUsed, d.othersList = sumOthers(d.others, got, stats, now, active, running, d.window())
	d.othersLent = lentOf(d.othersList, d.wakes())
	d.othersLentMeasured = lentMeasured(d.othersList, d.wakes())
	d.othersAt = now
	d.settleRestored(stats)
	st := d.snapshotOthers()
	d.mu.Unlock()
	d.saveOthers(st, now)
}

// lentOf is what the containers of a count give back together
// (RuntimeMetrics.OthersLent): Σ Lends less the wakes largest, the room
// kept for servers waking before a reading shows it (SPEC §6.3), which it
// marks Kept. Wakes come together: the jobs placed on that room are the
// ones whose tests wake the servers, and a gate starts its lanes at once.
func lentOf(list []proto.OtherContainer, wakes int) int64 {
	var lenders []int
	var sum int64
	for i := range list {
		list[i].Kept = false
		if list[i].Lends > 0 {
			lenders = append(lenders, i)
			sum += list[i].Lends
		}
	}
	sort.SliceStable(lenders, func(a, b int) bool { return list[lenders[a]].Lends > list[lenders[b]].Lends })
	for _, i := range lenders[:min(max(0, wakes), len(lenders))] {
		list[i].Kept = true
		sum -= list[i].Lends
	}
	return sum
}

// lentMeasured is lentOf where the room kept for a wake is only what this
// build measured (RuntimeMetrics.OthersLentMeasured, SPEC §6.3, "a
// container at rest on a short host"): a resting container whose peak an
// older kran recorded keeps for its wake only what it was read to hold
// above its booking since (Measured), never that older figure; the wakes
// largest such parts stay counted. It is never below lentOf's figure.
func lentMeasured(list []proto.OtherContainer, wakes int) int64 {
	var keeps []int64
	var sum int64
	for _, c := range list {
		if c.Lends <= 0 {
			continue
		}
		sum += c.Lends
		keep := c.Lends
		if c.Carried {
			keep = max(0, min(c.Lends, c.Measured-(c.Counted-c.Lends)))
		}
		keeps = append(keeps, keep)
	}
	sort.Slice(keeps, func(a, b int) bool { return keeps[a] > keeps[b] })
	for _, k := range keeps[:min(max(0, wakes), len(keeps))] {
		sum -= k
	}
	return sum
}

// sumOthers folds one stats read (and what inspect said, by ID) into the
// known containers, forgets those no longer listed, and returns what
// countOthers counts of them. A reading that leaves the page cache out
// (dockerStat.split) is folded in; docker stats' own figure only for a
// container never read so; anything else keeps the last good one. A
// container whose own reads have failed for longer than that one is kept
// still has its peak raised by docker stats' figure, which holds at least
// what it holds.
func sumOthers(known map[string]*otherCtr, inspected map[string]otherCtr, stats []dockerStat, now time.Time, active, running map[string]bool, window time.Duration) (booked, used int64, list []proto.OtherContainer) {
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
		o.name, o.statLimit, o.statMem = s.name, s.limit, s.mem
		if o.kran || o.createdBy == "" {
			continue
		}
		creatorRuns := active[o.createdBy] || running[o.createdBy]
		switch {
		case s.split:
			if !o.split {
				// Its recent behaviour was read with page cache in it: that
				// starts again. Its peak stays: such a figure is never below
				// what it held.
				o.forget()
				o.split = true
			}
			o.read(s.held, now, creatorRuns, window)
		case !o.split && s.mem > 0:
			o.read(s.mem, now, creatorRuns, window)
		case o.split && now.Sub(o.readAt) > othersStaleKeep:
			o.peak = max(o.peak, s.mem)
			o.heldPeak = max(o.heldPeak, s.mem)
		}
	}
	booked, used, list = countOthers(known, now, active, running)
	for id, o := range known {
		if !o.seen.Equal(now) && now.Sub(o.seen) > othersInspectEvery {
			delete(known, id)
		}
	}
	return booked, used, list
}

// countOthers returns Σ min(peak, limit) and Σ held of the known containers
// the stats read at at showed that are not kran's. A container whose
// creator is among the active jobs keeps its peak but is not counted: it is
// in its creator's reading and booked with it (SPEC §6.3), and from the
// creator's end on it counts at its peak again. The probe counts again
// between stats reads (recountOthers), so a creator's end is seen within a
// probe tick, also while a stressed machine reads stats only every 30 s.
// A container at rest (otherCtr.read) says in Lends what of its count lies
// above its booking, if this stats read read it: on an older reading it
// gives nothing back. A creator seen running ends its rest. One whose last
// good reading is stale says its age (AgeS). One never read and with no peak
// from the state file is not listed: nothing is known of it, and 0 would be
// a figure; one with such a peak counts at it, its use not read.
func countOthers(known map[string]*otherCtr, at time.Time, active, running map[string]bool) (booked, used int64, list []proto.OtherContainer) {
	for _, o := range known {
		if !o.seen.Equal(at) {
			continue
		}
		if o.kran || o.createdBy == "" {
			// kran's own, or one no kran job created (the machine's own
			// services): its use is in the runtime's live reading, as it
			// always was; its kept peak, which only rises until it
			// restarts, would take room from every job there, the held
			// class's too (review, OOM round 2).
			continue
		}
		if active[o.createdBy] {
			o.forget()
			continue // its creator's reading, booked with it
		}
		if running[o.createdBy] {
			// Its creator runs but does not read it (an older supervisor, or
			// a lapsed reading): counted at its peak, never by its recent use.
			o.forget()
		}
		if o.peak <= 0 {
			continue
		}
		b := o.bound()
		c := proto.OtherContainer{Name: o.name, Counted: b, Used: o.used, CreatedBy: o.createdBy}
		if o.carried {
			c.Carried, c.Measured = true, min(o.heldPeak, b)
		}
		if !o.readAt.IsZero() {
			age := at.Sub(o.readAt)
			if age > dockerStatsFresh {
				c.AgeS = int64(age / time.Second)
			}
			// docker stats' figure holds all it may hold now and more:
			// the lower of the two never overstates what is already taken.
			if age > othersStaleKeep && o.statMem > 0 {
				c.Used = min(c.Used, o.statMem)
			}
		}
		if o.rests && o.readAt.Equal(at) {
			c.Lends = max(0, b-max(recentBooking(o.level), o.used))
		}
		booked += b
		used += c.Used
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Counted != list[j].Counted {
			return list[i].Counted > list[j].Counted
		}
		return list[i].Name < list[j].Name
	})
	return booked, used, list
}

// window is Options.OthersWindow, or its default.
func (d *dockerProbe) window() time.Duration {
	if w := d.p.opts.OthersWindow; w > 0 {
		return w
	}
	return DefaultOthersWindow
}

// wakes is Options.OthersWakes, or its default.
func (d *dockerProbe) wakes() int {
	if n := d.p.opts.OthersWakes; n != nil {
		return *n
	}
	return DefaultOthersWakes
}

// recountOthers counts the containers of the last stats read again with
// the jobs active now (countOthers), between stats reads.
func (d *dockerProbe) recountOthers() {
	active, running := d.activeJobs(), d.runningJobs()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.othersAt.IsZero() {
		return
	}
	d.othersBooked, d.othersUsed, d.othersList = countOthers(d.others, d.othersAt, active, running)
	d.othersLent = lentOf(d.othersList, d.wakes())
	d.othersLentMeasured = lentMeasured(d.othersList, d.wakes())
}

// activeJobs is the set Options.ActiveJobs lists (nil: none).
func (d *dockerProbe) activeJobs() map[string]bool { return jobSet(d.p.opts.ActiveJobs) }

// runningJobs is the set Options.RunningJobs lists (nil: none).
func (d *dockerProbe) runningJobs() map[string]bool { return jobSet(d.p.opts.RunningJobs) }

func jobSet(f func() []string) map[string]bool {
	if f == nil {
		return nil
	}
	ids := f()
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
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
