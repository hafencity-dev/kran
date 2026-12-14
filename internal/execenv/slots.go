package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// slotLoc is where a slot's files live.
type slotLoc string

const (
	locHost   slotLoc = "host"   // a directory under slots/ on this machine
	locVolume slotLoc = "volume" // a subpath of the kran-slots Docker volume
)

// SlotsPerRepo is the default maximum number of slots one repository may have
// per location on a node with cpus CPUs (SPEC §6.7): scales with CPUs (at
// least 8), while slots beyond proto.BaseSlotsPerRepo are still strictly gated
// by disk headroom (guest reserve and Mac VM host disk floor).
func SlotsPerRepo(cpus int) int { return max(8, cpus) }

// maxSlotIndex bounds the slot indexes read from disk.
const maxSlotIndex = 1024

// extraSlotIdle: slots beyond the first proto.BaseSlotsPerRepo of a
// repository that nobody used this long are deleted (the first ones after
// the manager's slotMaxIdle).
const extraSlotIdle = 24 * time.Hour

type slotMeta struct {
	Hint string `json:"hint"` // worktree that used the slot last
	// LastUsed is the last acquisition or release. Zero in metadata an
	// older kran wrote at acquisition: see lastUsed.
	LastUsed time.Time `json:"last_used"`
	// NoFsyncBoot is the boot ID of the kernel the slot's files live on
	// (the host's, or the Docker VM's) when a job with fsync off last ran
	// in it; "" when none did. A slot whose mark differs from the boot ID
	// now was written through a crash or reboot that no sync protected: its
	// files are deleted before it is handed out again (SPEC §6.8).
	NoFsyncBoot string `json:"nofsync_boot,omitempty"`
	// LastBytes is the byte size of the last manifest committed into this
	// slot, persisted so disk-aware slot growth knows the repository's size
	// immediately after a daemon restart instead of capping at BaseSlotsPerRepo.
	LastBytes int64 `json:"last_bytes,omitempty"`
}

type slot struct {
	repo    string
	index   int
	loc     slotLoc
	busy    bool
	job     string    // job running in it, if any
	touched time.Time // last acquire/diff/commit/start (detects abandoned acquisitions)
	meta    slotMeta
	// manifest is the last manifest committed into the slot (memory only):
	// it keys the setup step without reading files from the slot.
	manifest *proto.Manifest
	// synced is the manifest Diff already committed for the current
	// holder, so its Commit has nothing left to do.
	synced *proto.Manifest
	// created is when this pool made the slot (zero: read from disk);
	// fresh: made here and no files committed into it yet. The disk bound
	// charges such slots as full (roomLocked).
	created time.Time
	fresh   bool
	// gen is this acquisition's number (proto.SlotRef.Gen); 0: from before
	// this process (re-established after a restart), not checked.
	gen uint64
	// crossed: another worktree (hint) than the one before acquired it, so
	// with no manifest known (after a restart) a file whose size and mtime
	// match is not trusted (quickCheck).
	crossed bool
	// removing: the reaper took the slot to delete its files. It stays in
	// the pool, never handed out, its index taken, until forget drops it
	// (or unremove gives it back when the deletion failed).
	removing bool
	// unusable: a sync found entries in the slot that another user owns and
	// kran could neither give back nor delete (slotowner.go). It is never
	// handed out and does not count against the per-repo cap; the reaper
	// deletes it as soon as it can (stale).
	unusable bool
}

// slotPool hands out slots per repo and location (SPEC §6.7).
type slotPool struct {
	l    layout
	node string
	now  func() time.Time
	max  int // slots per repository and location
	// room says, for a location, the free space of the disk its slots
	// live on, the reserve kran keeps there and when that free space was
	// read; ok is false when unknown. nil: no disk bound (tests).
	room func(loc slotLoc) (free, reserve int64, at time.Time, ok bool)

	mu       sync.Mutex
	repos    map[string][]*slot // key: repo + "|" + loc
	loaded   map[string]bool
	gens     uint64        // the last acquisition's number (slot.gen)
	takenOut int           // slots quarantined since this pool was made
	free     chan struct{} // closed and replaced whenever a slot is released
}

func newSlotPool(l layout, node string, now func() time.Time, perRepo int) *slotPool {
	return &slotPool{l: l, node: node, now: now, max: max(1, perRepo),
		repos: map[string][]*slot{}, loaded: map[string]bool{}, free: make(chan struct{})}
}

func poolKey(repo string, loc slotLoc) string { return repo + "|" + string(loc) }

func (p *slotPool) metaPath(s *slot) string {
	name := strconv.Itoa(s.index)
	if s.loc == locVolume {
		name = "v" + name
	}
	return filepath.Join(p.l.repoSlots(s.repo), name+".json")
}

// setupKeyPath records the setup key that last succeeded in the slot.
func (p *slotPool) setupKeyPath(s *slot) string {
	return strings.TrimSuffix(p.metaPath(s), ".json") + ".setup"
}

func (p *slotPool) hostPath(s *slot) string {
	return filepath.Join(p.l.repoSlots(s.repo), strconv.Itoa(s.index))
}

func (p *slotPool) ref(s *slot) proto.SlotRef {
	r := proto.SlotRef{Node: p.node, RepoID: s.repo, Index: s.index, Gen: s.gen}
	if s.loc == locHost {
		r.Path = p.hostPath(s)
	} else {
		r.Path = s.repo + "/" + strconv.Itoa(s.index)
	}
	return r
}

// load reads the persisted slots of a repo (caller holds mu).
func (p *slotPool) load(repo string) {
	if p.loaded[repo] {
		return
	}
	p.loaded[repo] = true
	ents, err := os.ReadDir(p.l.repoSlots(repo))
	if err != nil {
		return
	}
	seen := map[string]bool{}
	add := func(idx int, loc slotLoc) {
		k := fmt.Sprintf("%s%d", loc, idx)
		if seen[k] || idx < 0 || idx >= maxSlotIndex {
			return
		}
		seen[k] = true
		s := &slot{repo: repo, index: idx, loc: loc}
		readJSON(p.metaPath(s), &s.meta)
		key := poolKey(repo, loc)
		p.repos[key] = append(p.repos[key], s)
	}
	for _, e := range ents {
		name := e.Name()
		if base, ok := strings.CutSuffix(name, ".json"); ok {
			if v, ok := strings.CutPrefix(base, "v"); ok {
				if n, err := strconv.Atoi(v); err == nil {
					add(n, locVolume)
				}
			} else if n, err := strconv.Atoi(base); err == nil {
				add(n, locHost)
			}
		} else if e.IsDir() {
			if n, err := strconv.Atoi(name); err == nil {
				add(n, locHost)
			}
		}
	}
	for _, loc := range []slotLoc{locHost, locVolume} {
		ss := p.repos[poolKey(repo, loc)]
		sort.Slice(ss, func(i, j int) bool { return ss[i].index < ss[j].index })
	}
}

// acquire blocks until a slot is free. Preference: the slot last used by
// the same worktree (warm build caches, identical files), then the most
// recently used free slot, then a new slot while under the per-repo cap.
func (p *slotPool) acquire(ctx context.Context, repo, hint string, loc slotLoc) (*slot, error) {
	if err := validRepoID(repo); err != nil {
		return nil, err
	}
	for {
		p.mu.Lock()
		p.load(repo)
		key := poolKey(repo, loc)
		var pick *slot
		for _, s := range p.repos[key] {
			if s.busy || s.removing || s.unusable {
				continue
			}
			if hint != "" && s.meta.Hint == hint {
				pick = s
				break
			}
			if pick == nil || s.meta.LastUsed.After(pick.meta.LastUsed) {
				pick = s
			}
		}
		if pick == nil && p.mayAddLocked(key, loc) {
			used := map[int]bool{}
			for _, s := range p.repos[key] {
				used[s.index] = true
			}
			idx := 0
			for used[idx] {
				idx++
			}
			// The lowest index nobody holds, a slot being removed included:
			// its files are still being deleted at that path.
			pick = &slot{repo: repo, index: idx, loc: loc, created: p.now(), fresh: true}
			p.repos[key] = append(p.repos[key], pick)
		}
		if pick != nil {
			pick.busy = true
			pick.job = ""
			pick.synced = nil
			pick.touched = p.now()
			// Stamped now, not only at release: a slot whose holder never
			// releases it (daemon restart, crash) must not look unused
			// since year one to the next reaper.
			pick.meta.LastUsed = pick.touched
			pick.crossed = pick.meta.Hint != hint
			p.gens++
			pick.gen = p.gens
			if hint != "" {
				pick.meta.Hint = hint
			}
			meta := pick.meta
			p.mu.Unlock()
			if err := os.MkdirAll(p.l.repoSlots(repo), 0o700); err != nil {
				p.release(pick)
				return nil, fmt.Errorf("slot dir: %w", err)
			}
			writeSlotMeta(p.metaPath(pick), meta)
			return pick, nil
		}
		wait := p.free
		n := p.countLocked(key)
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for a free slot (all %d slots of this repo are busy): %w", n, ctx.Err())
		case <-wait:
		}
	}
}

// mayAddLocked reports whether the pool may make one more slot for key
// (caller holds mu): below the per-repository count, and beyond the base
// only while the disk keeps its reserve free after it (roomLocked; SPEC
// §6.7). Slots being removed do not count.
func (p *slotPool) mayAddLocked(key string, loc slotLoc) bool {
	n := p.countLocked(key)
	if n >= p.max {
		return false
	}
	return n < proto.BaseSlotsPerRepo || p.roomLocked(key, loc)
}

// sizeLocked is the size of a slot of key as far as known: the largest
// manifest committed into one of its slots (in memory or persisted in
// slot.json across restarts; 0: unknown).
func (p *slotPool) sizeLocked(key string) int64 {
	var size int64
	for _, s := range p.repos[key] {
		size = max(size, s.manifest.Size(), s.meta.LastBytes)
	}
	return size
}

// pendingLocked is what the slots at loc will still take of the disk
// beyond the reading taken at: every slot made and not yet filled, and on
// a disk read before now every slot made after the reading, each as large
// as its repository's files (fallback where that is not known).
func (p *slotPool) pendingLocked(loc slotLoc, at time.Time, fallback int64) int64 {
	var n int64
	for k, ss := range p.repos {
		if !strings.HasSuffix(k, "|"+string(loc)) {
			continue
		}
		size := p.sizeLocked(k)
		if size <= 0 {
			size = fallback
		}
		for _, s := range ss {
			if s.removing {
				continue
			}
			if s.fresh || (!s.created.IsZero() && s.created.After(at)) {
				n += size
			}
		}
	}
	return n
}

// roomLocked: the disk of loc keeps its reserve after one more slot of key,
// with every slot that is not on the disk's reading yet charged as full
// (SPEC §6.7). While the repository's size is not known (no slot of it
// was filled since this daemon started) it does not grow beyond the base.
func (p *slotPool) roomLocked(key string, loc slotLoc) bool {
	if p.room == nil {
		return true
	}
	free, reserve, at, ok := p.room(loc)
	if !ok {
		return false // unknown: no more than the base
	}
	size := p.sizeLocked(key)
	if size <= 0 {
		return false
	}
	return free-p.pendingLocked(loc, at, size)-size >= reserve
}

// tightLocked: the disk of loc keeps less than its reserve once the slots
// not on its reading yet are filled.
func (p *slotPool) tightLocked(loc slotLoc) bool {
	if p.room == nil {
		return false
	}
	free, reserve, at, ok := p.room(loc)
	return !ok || free-p.pendingLocked(loc, at, 0) < reserve
}

// countLocked is the slots of key that are not being removed and not
// unusable (a poisoned slot must not take a place a good one could have).
func (p *slotPool) countLocked(key string) int {
	n := 0
	for _, s := range p.repos[key] {
		if !s.removing && !s.unusable {
			n++
		}
	}
	return n
}

// report is the pool as the node tells others (proto.SlotState).
func (p *slotPool) report() proto.SlotState {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := proto.SlotState{PerRepo: p.max, TakenOut: p.takenOut}
	for _, loc := range []slotLoc{locHost, locVolume} {
		if p.max > proto.BaseSlotsPerRepo && p.tightLocked(loc) {
			st.Tight = append(st.Tight, string(loc))
		}
	}
	keys := make([]string, 0, len(p.repos))
	for k := range p.repos {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		ss := p.repos[k]
		if len(ss) == 0 {
			continue
		}
		repo, loc, _ := strings.Cut(k, "|")
		r := proto.RepoSlots{Repo: repo, Loc: loc, Slots: p.countLocked(k), Max: p.max}
		for _, s := range ss {
			if s.busy && !s.removing {
				r.Busy++
			}
		}
		if r.Slots >= proto.BaseSlotsPerRepo && r.Slots < p.max && !p.roomLocked(k, slotLoc(loc)) {
			r.Max = r.Slots
		} else if r.Slots < proto.BaseSlotsPerRepo && p.max > proto.BaseSlotsPerRepo && !p.roomLocked(k, slotLoc(loc)) {
			r.Max = proto.BaseSlotsPerRepo
		}
		for _, s := range ss {
			if s.unusable {
				st.Unusable++
			}
		}
		st.Repos = append(st.Repos, r)
	}
	return st
}

func (p *slotPool) release(s *slot) {
	p.mu.Lock()
	if !s.busy {
		p.mu.Unlock()
		return
	}
	s.busy = false
	s.job = ""
	s.synced = nil
	s.meta.LastUsed = p.now()
	meta := s.meta
	close(p.free)
	p.free = make(chan struct{})
	p.mu.Unlock()
	writeSlotMeta(p.metaPath(s), meta)
}

// lookup finds the busy slot behind a ref handed out by acquire.
func (p *slotPool) lookup(ref proto.SlotRef) (*slot, error) {
	loc := locVolume
	if filepath.IsAbs(ref.Path) {
		loc = locHost
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ref.RepoID)
	for _, s := range p.repos[poolKey(ref.RepoID, loc)] {
		if s.index == ref.Index {
			if !s.busy {
				return nil, fmt.Errorf("slot %s/%d is not acquired; acquire it first", short(ref.RepoID), ref.Index)
			}
			if ref.Gen != 0 && s.gen != 0 && ref.Gen != s.gen {
				// Released meanwhile (the reaper frees a slot acquired and
				// unused for too long) and handed out again: not this
				// holder's any more.
				return nil, fmt.Errorf("slot %s/%d was released and acquired again; acquire a slot again", short(ref.RepoID), ref.Index)
			}
			s.touched = p.now()
			return s, nil
		}
	}
	return nil, fmt.Errorf("unknown slot %s/%d", short(ref.RepoID), ref.Index)
}

// markBusy re-establishes a slot held by a job that survived a daemon
// restart.
func (p *slotPool) markBusy(ref proto.SlotRef, job string) *slot {
	if validRepoID(ref.RepoID) != nil {
		return nil
	}
	loc := locVolume
	if filepath.IsAbs(ref.Path) {
		loc = locHost
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load(ref.RepoID)
	key := poolKey(ref.RepoID, loc)
	for _, s := range p.repos[key] {
		if s.index == ref.Index {
			s.busy, s.job, s.touched = true, job, p.now()
			return s
		}
	}
	s := &slot{repo: ref.RepoID, index: ref.Index, loc: loc, busy: true, job: job, touched: p.now()}
	p.repos[key] = append(p.repos[key], s)
	return s
}

func (p *slotPool) setJob(s *slot, job string) {
	p.mu.Lock()
	s.job = job
	s.touched = p.now()
	p.mu.Unlock()
}

func (p *slotPool) jobOf(s *slot) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.job
}

// quickCheck is what a commit of m into s may trust of size and mtime
// (quickCheckFor).
func (p *slotPool) quickCheck(s *slot, m *proto.Manifest) quickCheck {
	p.mu.Lock()
	prev, crossed := s.manifest, s.crossed
	p.mu.Unlock()
	return quickCheckFor(prev, m, crossed)
}

func (p *slotPool) setManifest(s *slot, m *proto.Manifest) {
	var write bool
	var meta slotMeta
	var path string
	p.mu.Lock()
	s.manifest = m
	if m != nil {
		s.fresh = false
		if sz := m.Size(); sz > 0 && s.meta.LastBytes != sz {
			s.meta.LastBytes = sz
			meta = s.meta
			path = p.metaPath(s)
			write = true
		}
	}
	p.mu.Unlock()
	if write {
		writeSlotMeta(path, meta)
	}
}

// setSynced records (m) or clears (nil) the manifest Diff committed.
func (p *slotPool) setSynced(s *slot, m *proto.Manifest) {
	var write bool
	var meta slotMeta
	var path string
	p.mu.Lock()
	s.synced = m
	if m != nil {
		s.manifest = m
		s.fresh = false
		if sz := m.Size(); sz > 0 && s.meta.LastBytes != sz {
			s.meta.LastBytes = sz
			meta = s.meta
			path = p.metaPath(s)
			write = true
		}
	}
	p.mu.Unlock()
	if write {
		writeSlotMeta(path, meta)
	}
}

func (p *slotPool) syncedTo(s *slot) *proto.Manifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.synced
}

func (p *slotPool) manifestOf(s *slot) *proto.Manifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.manifest
}

// abandoned returns busy slots without a job whose last use is older than
// idle: acquisitions whose origin vanished between sync and start.
func (p *slotPool) abandoned(idle time.Duration) []*slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []*slot
	cut := p.now().Add(-idle)
	for _, ss := range p.repos {
		for _, s := range ss {
			if s.busy && s.job == "" && s.touched.Before(cut) {
				out = append(out, s)
			}
		}
	}
	return out
}

// stale marks as removing and returns free slots unused for longer than
// idle, or than extraSlotIdle (at most idle) for slots beyond the first
// proto.BaseSlotsPerRepo of a repository (slot GC); the caller deletes
// their files, then forget drops them from the pool (unremove when that
// failed). Until then nobody is handed the slot or its index.
func (p *slotPool) stale(idle time.Duration, skip func(*slot) bool) []*slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	// Make sure repos never touched by this daemon are considered too.
	if ents, err := os.ReadDir(p.l.slotsDir()); err == nil {
		for _, e := range ents {
			if e.IsDir() && validRepoID(e.Name()) == nil {
				p.load(e.Name())
			}
		}
	}
	var out []*slot
	cut := p.now().Add(-idle)
	extraCut := p.now().Add(-min(idle, extraSlotIdle))
	for _, ss := range p.repos {
		for _, s := range ss {
			c := cut
			if s.index >= proto.BaseSlotsPerRepo {
				c = extraCut
			}
			if !s.busy && !s.removing && !(skip != nil && skip(s)) && (s.unusable || p.lastUsed(s).Before(c)) {
				s.removing = true
				out = append(out, s)
			}
		}
	}
	return out
}

// unremove gives back a slot whose deletion failed: it is free again (a
// sync rewrites its files; a deleted setup key reruns the setup).
func (p *slotPool) unremove(s *slot) {
	p.mu.Lock()
	s.removing = false
	close(p.free)
	p.free = make(chan struct{})
	p.mu.Unlock()
}

// evictLRU marks as removing the idle slot at loc that was used least
// recently, for deletion (forget, or unremove, ends that) (nil when every slot there is in use, or, with a
// non-zero usedBefore, when none was last used before it). A slot in use,
// or acquired for a job about to start, is never taken.
func (p *slotPool) evictLRU(loc slotLoc, usedBefore time.Time) *slot {
	return p.evictLRUSkipping(loc, usedBefore, nil)
}

// evictLRUSkipping is evictLRU that passes over the slots skip names (a slot
// whose deletion failed, until its back-off ends), so the next least
// recently used one is taken.
func (p *slotPool) evictLRUSkipping(loc slotLoc, usedBefore time.Time, skip func(*slot) bool) *slot {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ents, err := os.ReadDir(p.l.slotsDir()); err == nil {
		for _, e := range ents {
			if e.IsDir() && validRepoID(e.Name()) == nil {
				p.load(e.Name())
			}
		}
	}
	var best *slot
	var bestAt time.Time
	for _, ss := range p.repos {
		for _, s := range ss {
			if s.busy || s.removing || s.loc != loc || (skip != nil && skip(s)) {
				continue
			}
			if at := p.lastUsed(s); best == nil || at.Before(bestAt) {
				best, bestAt = s, at
			}
		}
	}
	if best == nil || (!usedBefore.IsZero() && !bestAt.Before(usedBefore)) {
		return nil
	}
	best.removing = true
	return best
}

// idleCount is how many slots at loc evictLRUSkipping would hand out one
// after the other: none busy or being removed, none used after usedBefore,
// none skipped. It removes nothing.
func (p *slotPool) idleCount(loc slotLoc, usedBefore time.Time, skip func(*slot) bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if ents, err := os.ReadDir(p.l.slotsDir()); err == nil {
		for _, e := range ents {
			if e.IsDir() && validRepoID(e.Name()) == nil {
				p.load(e.Name())
			}
		}
	}
	n := 0
	for _, ss := range p.repos {
		for _, s := range ss {
			if s.busy || s.removing || s.loc != loc || (skip != nil && skip(s)) {
				continue
			}
			if p.lastUsed(s).Before(usedBefore) {
				n++
			}
		}
	}
	return n
}

// lastUsed is the slot's last use (caller holds mu). Metadata without one
// (written by an older kran, or missing) counts from the latest change of
// the slot's files we can see, else from now: an unknown age never makes
// a slot look abandoned.
func (p *slotPool) lastUsed(s *slot) time.Time {
	if !s.meta.LastUsed.IsZero() {
		return s.meta.LastUsed
	}
	var t time.Time
	files := []string{p.metaPath(s), p.setupKeyPath(s)}
	if s.loc == locHost {
		files = append(files, p.hostPath(s))
	}
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	if t.IsZero() {
		t = p.now()
	}
	s.meta.LastUsed = t
	return t
}

// quarantine takes the slot its holder has out of use: it is free of its
// holder (the holder is given another slot), never handed out again by
// acquire, and the reaper deletes it (stale). Its index stays taken until
// forget, as for a slot being removed.
func (p *slotPool) quarantine(s *slot) {
	p.mu.Lock()
	if !s.unusable {
		p.takenOut++
	}
	s.unusable = true
	s.busy = false
	s.job = ""
	s.synced = nil
	close(p.free)
	p.free = make(chan struct{})
	p.mu.Unlock()
}

// isFresh: no files were ever committed into the slot by this pool.
func (p *slotPool) isFresh(s *slot) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return s.fresh
}

// forget deletes a GC'd slot's bookkeeping files.
func (p *slotPool) forget(s *slot) error {
	// Its files are gone: only now may its index be handed out again.
	p.mu.Lock()
	key := poolKey(s.repo, s.loc)
	kept := p.repos[key][:0]
	for _, o := range p.repos[key] {
		if o != s {
			kept = append(kept, o)
		}
	}
	p.repos[key] = kept
	p.mu.Unlock()
	var errs []error
	for _, f := range []string{p.metaPath(s), p.setupKeyPath(s)} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	os.Remove(p.l.repoSlots(s.repo)) // only succeeds when empty
	return errors.Join(errs...)
}

// busySlots describes every busy slot as "<repo prefix>/<index> job <id>"
// (job "" = acquired but not started yet).
func (p *slotPool) busySlots() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, ss := range p.repos {
		for _, s := range ss {
			if s.busy {
				out = append(out, fmt.Sprintf("%.12s/%d job %q", s.repo, s.index, s.job))
			}
		}
	}
	sort.Strings(out)
	return out
}

// BusySlots lists the slots in use (diagnostics: the daemon's debug
// endpoint; outside any job every slot must be free).
func (m *manager) BusySlots() []string { return m.pool.busySlots() }
