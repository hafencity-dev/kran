package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The container runtime's shared caches (SPEC §6.8): the kran-cache volume
// (GOCACHE, GOMODCACHE, the pnpm store, npm, uv, pip, cargo and mise
// caches, the persistent home) and the kran-tools volume (mise installs).
// Jobs only add to them; `kran internal cache-trim` keeps them within a
// budget. It runs in a container of the runner image with both volumes,
// as the node's user, never while a job uses them: every job container
// holds a shared lock on cacheLockFile (kran-init), the trim takes it
// exclusively or skips. It deletes whole entries, least recently used
// first, and only kinds it knows to be caches: an entry is first renamed
// into a trash directory and then removed, so an interrupted trim never
// leaves a half-deleted entry where a tool would find it.

const (
	cacheLockFile = ".kran-lock"
	cacheTrashDir = ".kran-trash"
	// A trim that a starting job stops resumes where it stopped (SPEC
	// §6.2): cachePlanFile is its plan, the entries it would delete in
	// least-recently-used order, written once per pass; cacheProgressFile
	// is how far it got, written as it goes. The next pass, if the plan
	// is younger than cachePlanMaxAge, deletes on from there without
	// scanning the cache volume again (a scan of a large one was most of
	// a pass, and a job that started during it cost the whole of it).
	// A live pass keeps its own plan and progress (cacheLivePlanFile,
	// cacheLiveProgressFile): a full pass's plan deletes more than may go
	// while jobs run, and a live one must not overwrite it.
	cachePlanFile         = ".kran-trim-plan.json"
	cacheProgressFile     = ".kran-trim-progress.json"
	cacheLivePlanFile     = ".kran-live-trim-plan.json"
	cacheLiveProgressFile = ".kran-live-trim-progress.json"
	cachePlanMaxAge       = 6 * time.Hour
	// A kill between writing a plan file and renaming it leaves
	// <file>.tmp-<8 hex>; a pass removes those older than cacheTmpMaxAge.
	cacheTmpMaxAge = time.Hour
	// cacheProgressEvery: progress is saved after this many entries (the
	// trim is killed, not asked, when a job starts: at most these are
	// looked at again, and found gone).
	cacheProgressEvery = 16
)

// Test hooks: afterTrimRemove runs after each entry a trim deleted,
// onCacheScan before each volume scan.
var (
	afterTrimRemove = func() {}
	onCacheScan     = func(root string) {}
)

// trimPlan is a pass's deletions in order, kept for the next pass.
type trimPlan struct {
	Made    time.Time   `json:"made"`
	Cache   string      `json:"cache"`
	Tools   string      `json:"tools"`
	Used    int64       `json:"used"`           // the caches when it was made
	Target  int64       `json:"target"`         // what they should use after it
	Short   bool        `json:"short"`          // the disk was below its floor: recent entries go too
	Live    bool        `json:"live,omitempty"` // made by a live pass: GOCACHE files only
	Entries []planEntry `json:"entries"`
}

type planEntry struct {
	Path    string    `json:"path"`
	Root    string    `json:"root"`
	Size    int64     `json:"size"`
	Last    time.Time `json:"last"`
	Mise    bool      `json:"mise,omitempty"`
	Members []string  `json:"members,omitempty"`
}

// trimProgress is how far the plan made at Made got: the next entry, and
// what the caches still use by its count.
type trimProgress struct {
	Made time.Time `json:"made"`
	Next int       `json:"next"`
	Cur  int64     `json:"cur"`
}

// cacheReport is what one trim did; the daemon logs it and shows it in
// the container runtime's status (kran doctor).
type cacheReport struct {
	Used    int64 `json:"used"`    // bytes in both volumes before
	After   int64 `json:"after"`   // and after
	Budget  int64 `json:"budget"`  // what the caches may use
	Free    int64 `json:"free"`    // free bytes on the Docker disk (after)
	Total   int64 `json:"total"`   // size of the Docker disk
	Floor   int64 `json:"floor"`   // the disk floor below which it trims harder
	Reserve int64 `json:"reserve"` // free space the trim keeps on the disk
	Removed int   `json:"removed"` // entries deleted
	// Futile: the disk keeps less than its reserve and nothing is left that
	// the trim may delete, so another trim cannot help (SPEC §6.2).
	Futile    bool   `json:"futile,omitempty"`
	Reclaimed int64  `json:"reclaimed"` // bytes freed
	Skipped   string `json:"skipped,omitempty"`
	// Deletable is what a full pass may delete of the caches (the sum of
	// the entries of kinds kran knows) after this one; Scanned: it was
	// measured by a scan (a resumed plan does not scan). What stays
	// whatever a pass does is After less Deletable.
	Deletable int64 `json:"deletable,omitempty"`
	Scanned   bool  `json:"scanned,omitempty"`
	// ScratchRemoved and ScratchBytes: the jobs' scratch folders the pass
	// removed from the shared home, and their bytes (homeScratch).
	ScratchRemoved int   `json:"scratch_removed,omitempty"`
	ScratchBytes   int64 `json:"scratch_bytes,omitempty"`
}

// unitsSize is the bytes of all the entries a pass may delete.
func unitsSize(units map[string]*cacheUnit) int64 {
	var n int64
	for _, u := range units {
		if !u.gone {
			n += u.size
		}
	}
	return n
}

// cacheUnit is one deletable cache entry.
type cacheUnit struct {
	path string
	root string // the volume root it is in
	size int64
	last time.Time // latest access or change of a file in it
	mise bool      // a mise install: its version symlinks go with it
	gone bool      // removed in this trim
	// scratch: a top-level folder of the shared home that is no dot entry
	// (homeScratch); uid is its owner, keep that it holds scratchKeepFile.
	scratch bool
	uid     uint32
	keep    bool
	// members: the paths that go together when the unit does, for a Go
	// module version (its extracted directory and its cache/download
	// files); empty: just path.
	members []string
}

// goModDownloadExts are the files of a module version in
// GOMODCACHE/cache/download/<module>/@v/, each named <version><ext>.
var goModDownloadExts = []string{".info", ".mod", ".zip", ".ziphash", ".lock", ".partial"}

// cacheRename is os.Rename; a test replaces it to cut a unit's removal at
// any step.
var cacheRename = os.Rename

// goModMemberRank orders the parts of a module version for removal, so that
// every state a kill leaves is one Go repairs offline: the extracted
// directory first, then the zip, its hash, the lock and a partial download,
// then .mod, and .info last. `go list -m` offline needs .info and .mod, and
// a build or `go mod download` re-fetches whatever else is missing.
func goModMemberRank(m string) int {
	switch {
	case strings.HasSuffix(m, ".info"):
		return 3
	case strings.HasSuffix(m, ".mod"):
		return 2
	case strings.HasSuffix(m, ".zip"), strings.HasSuffix(m, ".ziphash"), strings.HasSuffix(m, ".lock"), strings.HasSuffix(m, ".partial"):
		return 1
	}
	return 0 // the extracted directory
}

// goModVersionKey says which Go module version the file or directory at
// parts (relative to the cache root) belongs to: its extracted directory
// (gomod/<module>@<version>[/...]) or one of its download files
// (gomod/cache/download/<module>/@v/<version>.<ext>). The key is the path
// of the extracted directory, which is where both name the version. The
// two halves are only useful together: `go list -m` offline reads the
// .info, a build the extracted directory, `go mod download` re-fetches the
// .zip, and a version with a part missing fails with "module lookup
// disabled by GOPROXY=off" (SPEC §6.2).
func goModVersionKey(parts []string) (key string, extracted bool, ok bool) {
	n := len(parts)
	if n < 2 || parts[0] != "gomod" {
		return "", false, false
	}
	if parts[1] == "cache" {
		if n < 6 || parts[2] != "download" || parts[n-2] != "@v" {
			return "", false, false
		}
		name := parts[n-1]
		for _, ext := range goModDownloadExts {
			if ver := strings.TrimSuffix(name, ext); ver != name && ver != "" {
				mod := strings.Join(parts[3:n-2], "/")
				return "gomod/" + mod + "@" + ver, false, true
			}
		}
		return "", false, false
	}
	for i := 1; i < n; i++ {
		if strings.Contains(parts[i], "@") {
			return strings.Join(parts[:i+1], "/"), true, true
		}
	}
	return "", false, false
}

// miseIncomplete is the file mise leaves in its cache directory
// (cache/mise/<tool>/<version>/incomplete) while it installs a tool version
// into the tools volume, and removes when the install is whole. A job killed
// mid-install leaves it, and the next job that wants the version installs
// it again. An install directory without it is taken for whole: if the
// trim removed the marker and kept the half install, every later job of
// that version on the node would fail ("not a valid shim").
const miseIncomplete = "incomplete"

// cutMiseInstalls are the tools volume's install units that the marker
// unit u (a cache-volume mise/<tool> entry) says are cut short: they are
// removed before u, so a marker never goes while its half install stays.
// The trim runs only while no job holds the cache lock, so no install is in
// progress and every marker it sees is from an install that was cut.
func cutMiseInstalls(u *cacheUnit, tools string, units map[string]*cacheUnit) []*cacheUnit {
	if u.mise || tools == "" || filepath.Base(filepath.Dir(u.path)) != "mise" || filepath.Dir(filepath.Dir(u.path)) != u.root {
		return nil
	}
	ents, err := os.ReadDir(u.path)
	if err != nil {
		return nil
	}
	var out []*cacheUnit
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(u.path, e.Name(), miseIncomplete)); err != nil {
			continue
		}
		h := units[filepath.Join(tools, "mise", "installs", filepath.Base(u.path), e.Name())]
		if h != nil && !h.gone {
			out = append(out, h)
		}
	}
	return out
}

// cacheUnitDepth says whether rel (slash-separated, relative to the cache
// or tools root) lies inside a deletable entry, and how many leading
// components name that entry. Everything else (cargo's installed
// binaries, the home directory outside its caches, mise's state) is
// counted but never deleted.
func cacheUnitDepth(tools bool, parts []string) int {
	n := len(parts)
	at := func(i int, s string) bool { return n > i && parts[i] == s }
	if n == 0 || parts[0] == cacheTrashDir || parts[0] == cacheLockFile {
		return 0
	}
	if tools {
		// mise installs and downloads: one tool version each.
		if at(0, "mise") && (at(1, "installs") || at(1, "downloads")) && n >= 4 {
			return 4
		}
		return 0
	}
	switch parts[0] {
	case "go-build": // GOCACHE: single files, as Go's own trim deletes them
		if at(1, "fuzz") {
			return 0 // the fuzz corpus is not a cache Go trims, nor ours
		}
		if n == 3 {
			return 3
		}
		if n > 3 && strings.HasSuffix(parts[2], "-d") {
			return 3 // a cached executable: its directory and all in it, one unit
		}
	case "gomod": // GOMODCACHE
		if at(1, "cache") {
			switch {
			case at(2, "download"):
				// Files of a module version (.zip, .mod, .info, …).
				if n >= 5 && parts[n-2] == "@v" && !strings.HasSuffix(parts[n-1], ".lock") && parts[n-1] != "list" {
					return n
				}
			case at(2, "vcs") && n >= 4:
				return 4
			}
			return 0
		}
		// An extracted module: the first component naming a version.
		for i := 1; i < n; i++ {
			if strings.Contains(parts[i], "@") {
				return i + 1
			}
		}
	case "pnpm-store": // a whole store version (see trimCaches)
		if n >= 2 {
			return 2
		}
	case "npm", "mise": // npm's cache and npx installs; mise's downloads
		if n >= 2 {
			return 2
		}
	case "uv", "pip": // entries reference each other: all or nothing
		if n >= 1 {
			return 1
		}
	case "cargo":
		switch {
		case at(1, "registry") && (at(2, "cache") || at(2, "src")) && n >= 5:
			return 5
		case at(1, "registry") && at(2, "index") && n >= 4:
			return 4
		case at(1, "git") && (at(2, "checkouts") || at(2, "db")) && n >= 4:
			return 4
		}
	case "home": // the persistent home: only its caches
		switch {
		case at(1, ".cache") && n >= 3:
			return 3
		case at(1, ".npm") && at(2, "_cacache"):
			return 3
		}
	}
	return 0
}

// The jobs' scratch in the shared home (SPEC §6.8, "the persistent
// home"). A container job's $HOME is one folder of the cache volume,
// shared by every container job on the node and kept; its dot entries are
// the tools' caches and state that jobs reuse on purpose. A job that makes
// its scratch at the top of $HOME (a folder whose name is no dot entry)
// and is cut before its own cleanup leaves it there for good: on
// 2026-12-03 a review's mutation run left 1.2 GB. No job's writes can be
// told from another's there (one uid, one folder, jobs at once), so a job's
// end cannot remove "what it made"; the full pass, which runs only while no
// job holds the cache lock, removes such a folder once nothing in it has
// changed for scratchQuiet, it is owned by the jobs' user (never root: the
// folders Docker makes for a workspace mounted under $HOME), it is not one
// kran puts on the job's PATH (homeOnPath: ~/go/bin, where `go install`
// puts what a setup step installs) and it holds no scratchKeepFile.
const (
	scratchQuiet    = 24 * time.Hour
	scratchKeepFile = ".kran-keep"
)

// homeOnPath: the top-level entries of a container job's home that kran
// puts on its PATH (ctrPathFor).
var homeOnPath = func() map[string]bool {
	m := map[string]bool{}
	for _, d := range strings.Split(ctrPathFor("/h", false), ":") {
		if r, ok := strings.CutPrefix(d, "/h/"); ok {
			m[strings.Split(r, "/")[0]] = true
		}
	}
	return m
}()

// homeScratch: parts (relative to the cache root) lie in a top-level
// folder of the shared home that is no dot entry and not on kran's PATH.
func homeScratch(parts []string) bool {
	return len(parts) >= 2 && parts[0] == "home" && !strings.HasPrefix(parts[1], ".") && !homeOnPath[parts[1]]
}

// cacheScan walks root: total bytes (hard links once) and its units.
func cacheScan(root string, tools bool, seen map[[2]uint64]bool) (int64, map[string]*cacheUnit, error) {
	onCacheScan(root)
	var total int64
	units := map[string]*cacheUnit{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil // vanished or unreadable: not ours to judge
		}
		var st unix.Stat_t
		if unix.Lstat(p, &st) != nil {
			return nil
		}
		size := st.Blocks * 512
		if st.Nlink > 1 && !d.IsDir() {
			k := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			if seen[k] {
				size = 0
			}
			seen[k] = true
		}
		total += size
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if !tools && homeScratch(parts) {
			key := filepath.Join(root, "home", parts[1])
			u := units[key]
			if u == nil {
				u = &cacheUnit{path: key, root: root, scratch: true}
				units[key] = u
			}
			u.size += size
			switch {
			case len(parts) == 2:
				u.uid = st.Uid
			case len(parts) == 3 && parts[2] == scratchKeepFile:
				u.keep = true
			}
			// A change anywhere in it: a file's mtime or atime, a folder's
			// mtime (an entry made or removed; listing changes only atime).
			t := time.Unix(st.Mtim.Unix())
			if at := time.Unix(st.Atim.Unix()); !d.IsDir() && at.After(t) {
				t = at
			}
			if t.After(u.last) {
				u.last = t
			}
			return nil
		}
		if !tools {
			if gk, extracted, ok := goModVersionKey(parts); ok {
				if !extracted && d.IsDir() {
					return nil
				}
				key := filepath.Join(root, filepath.FromSlash(gk))
				u := units[key]
				if u == nil {
					u = &cacheUnit{path: key, root: root}
					units[key] = u
				}
				u.size += size
				if extracted {
					if len(parts) == len(strings.Split(gk, "/")) {
						u.members = append(u.members, key)
					}
				} else {
					u.members = append(u.members, p)
				}
				if d.IsDir() {
					return nil
				}
				t := time.Unix(st.Atim.Unix())
				if mt := time.Unix(st.Mtim.Unix()); mt.After(t) {
					t = mt
				}
				if t.After(u.last) {
					u.last = t
				}
				return nil
			}
		}
		depth := cacheUnitDepth(tools, parts)
		if depth == 0 {
			return nil
		}
		key := filepath.Join(root, filepath.Join(parts[:depth]...))
		if len(parts) == depth && d.Type()&fs.ModeSymlink != 0 {
			return nil // mise's version aliases: removed with their target
		}
		u := units[key]
		if u == nil {
			u = &cacheUnit{path: key, root: root, mise: tools}
			units[key] = u
		}
		u.size += size
		if d.IsDir() {
			if len(parts) == depth && isGoExecDir(p) {
				// A cached executable (Go 1.24+: <hash>-d): Go marks the
				// directory itself used, by its mtime (never its atime:
				// listing updates that).
				if mt := time.Unix(st.Mtim.Unix()); mt.After(u.last) {
					u.last = mt
				}
				return nil
			}
			// Another directory's times say nothing about use: listing it
			// (this walk included) updates its atime.
			return nil
		}
		t := time.Unix(st.Atim.Unix())
		if mt := time.Unix(st.Mtim.Unix()); mt.After(t) {
			t = mt
		}
		if t.After(u.last) {
			u.last = t
		}
		return nil
	})
	return total, units, err
}

// cacheTrimOpts configure one trim.
type cacheTrimOpts struct {
	Cache, Tools string
	Budget       int64         // 0: min(20 GiB, a quarter of the disk)
	Reserve      int64         // free space to keep; 0: diskReserve
	Floor        int64         // 0: max(10 GiB, 5% of the disk)
	Recent       time.Duration // entries used this recently stay unless the disk is short
	Now          func() time.Time
	Prune        func(ctx context.Context, cache, tools string) // the tools' own pruning
	DiskSpace    func(string) (free, total int64, err error)
	// Live: a pass while jobs use the caches (they hold the shared lock):
	// it deletes only GOCACHE files no Go command used for liveRecent,
	// never anything else, and never runs the tools' own pruning (SPEC
	// §6.2, "while jobs run").
	Live bool
	// Cutoff (live passes): a file may go only if it was last used before
	// it, besides being older than Recent: the oldest running container
	// job's start less an hour, since a go command keeps the paths of its
	// hits for its whole run and the newest time a file shows can be about
	// an hour older than the hit (zero: no running job).
	Cutoff time.Time
	// ByProcess (live passes): Cutoff was read from the processes that
	// may use the cache (liveproc.go), not from the oldest job's start;
	// then a file needs to be unused for liveRecentByProcess only.
	ByProcess bool
	// Aim (live passes): the free space a pass that finds the disk under
	// it frees up to (the reserve plus the trim margin, SPEC §6.2); 0 or
	// less than the reserve: the reserve.
	Aim int64
	// JobUID is the uid the jobs run as, whose scratch a full pass removes
	// (0: this process's).
	JobUID uint32
}

// takeScratch moves the home's scratch folders out of units (they are no
// cache entries and never go by the LRU).
func takeScratch(units map[string]*cacheUnit) []*cacheUnit {
	var out []*cacheUnit
	for k, u := range units {
		if u.scratch {
			out = append(out, u)
			delete(units, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// removeScratch removes the scratch folders a full pass may (homeScratch's
// rule): the number and the bytes it removed.
func removeScratch(o cacheTrimOpts, list []*cacheUnit) (n int, bytes int64) {
	uid := o.JobUID
	if uid == 0 {
		uid = uint32(os.Getuid())
	}
	for _, u := range list {
		if o.Live || u.uid == 0 || u.uid != uid || u.keep || o.Now().Sub(u.last) < scratchQuiet {
			continue
		}
		if err := removeCacheUnit(u); err == nil {
			n++
			bytes += u.size
		}
	}
	return n, bytes
}

// heldBack: a file last used at last stays, because it was used too
// recently (Recent) or after the cutoff of the running jobs.
func (o cacheTrimOpts) heldBack(last time.Time) bool {
	if o.Now().Sub(last) < o.Recent {
		return true
	}
	return !o.Cutoff.IsZero() && !last.Before(o.Cutoff)
}

// isGoExecDir: p is a cached executable of Go's build cache,
// go-build/<xx>/<hash>-d (a directory since Go 1.24).
func isGoExecDir(p string) bool {
	return strings.HasSuffix(filepath.Base(p), "-d") && filepath.Base(filepath.Dir(filepath.Dir(p))) == "go-build"
}

// liveRecent is how long a GOCACHE file must be unused before a live pass
// deletes it, and at the least: a go command keeps the paths of its hits
// for its whole run (a later compile or link step opens them), so the
// daemon also passes a Cutoff, the oldest running job's start less an
// hour. Go marks an entry it uses by moving its mtime forward when that
// is older than an hour (cmd/go/internal/cache: mtimeInterval), so a file
// older than two hours has not been used by any Go command for an hour at
// least, whatever the volume's atime option; and a Go command takes an
// entry that vanished for a cache miss and builds again (Go's own trim
// deletes these files while other Go commands run).
const liveRecent = 2 * time.Hour

// liveRecentByProcess replaces liveRecent when the cutoff was read from
// the running processes (cacheTrimOpts.ByProcess): an entry a Go command
// used at t shows a mtime of t less an hour at the oldest, so one older
// than an hour (and the clock margin) was not used since any process now
// running started, and the cutoff says when the oldest of those started.
const liveRecentByProcess = time.Hour + cacheClockMargin

// liveKind: u is a GOCACHE file, the one kind a live pass deletes.
func liveKind(o cacheTrimOpts, u *cacheUnit) bool {
	return u.root == o.Cache && strings.HasPrefix(u.path, filepath.Join(o.Cache, "go-build")+string(filepath.Separator)) && len(u.members) == 0
}

// trimCaches is the trim itself (the caller holds the lock).
func trimCaches(ctx context.Context, o cacheTrimOpts) (cacheReport, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.DiskSpace == nil {
		o.DiskSpace = diskSpace
	}
	var rep cacheReport
	// Leftovers of an interrupted trim go first.
	for _, r := range []string{o.Cache, o.Tools} {
		if r != "" {
			removeAllForce(filepath.Join(r, cacheTrashDir))
		}
	}
	free, total, err := o.DiskSpace(o.Cache)
	if err != nil {
		return rep, err
	}
	rep.Total, rep.Free = total, free
	rep.Budget = o.Budget
	if rep.Budget <= 0 {
		rep.Budget = min(20*gib, total/4)
	}
	rep.Floor = o.Floor
	if rep.Floor <= 0 {
		rep.Floor = diskFloor(total)
	}
	rep.Reserve = o.Reserve
	if rep.Reserve <= 0 {
		rep.Reserve = diskReserve(total)
	}
	rep.Reserve = max(rep.Reserve, rep.Floor)
	if o.Live {
		// Before the plan is looked at: a resumed pass judges by the same
		// two hours.
		if o.ByProcess && !o.Cutoff.IsZero() {
			o.Recent = max(o.Recent, liveRecentByProcess)
		} else {
			o.Recent = max(o.Recent, liveRecent)
		}
		o.Prune = nil // the tools' own pruning is not safe while they run
	}
	removeStaleTrimTmp(o)
	if p, pr, ok := loadTrimPlan(o); ok {
		return resumeTrim(ctx, o, rep, p, pr, free)
	}
	used, units, err := scanCaches(o)
	if err != nil {
		return rep, err
	}
	// The jobs' scratch in the shared home goes whatever the budget, in a
	// full pass only (homeScratch).
	usedBefore := used
	if n, b := removeScratch(o, takeScratch(units)); n > 0 {
		rep.ScratchRemoved, rep.ScratchBytes = n, b
		used -= b
	}
	// Before a live pass drops what it may not delete: the figure is what a
	// full pass could take, which the daemon weighs a pause for the budget by.
	rep.Deletable, rep.Scanned = unitsSize(units), true
	if o.Live {
		for k, u := range units {
			if !liveKind(o, u) {
				delete(units, k) // counted in used, never deleted while jobs run
			}
		}
	}
	rep.Used, rep.After = usedBefore, used
	rep.Reclaimed = usedBefore - used
	// short: below the floor, where even entries used just now go;
	// tight: below the reserve the disk should keep free.
	short, tight := free < rep.Floor, free < rep.Reserve
	aim := rep.Reserve
	if o.Live {
		short = false // what a job may use now stays, however short the disk
		// A live pass frees up to the reserve plus the margin: a busy node
		// that waits for the reserve before it trims meets the hold
		// (SPEC §6.2).
		aim = max(aim, o.Aim)
		tight = free < aim
	}
	if used <= rep.Budget && !tight {
		return rep, nil
	}
	// Over budget: first what the tools drop themselves (entries nothing
	// refers to any more), then whole entries, least recently used first.
	if o.Prune != nil {
		o.Prune(ctx, o.Cache, o.Tools)
		if used, units, err = scanCaches(o); err != nil {
			return rep, err
		}
		takeScratch(units) // removed above, or kept by the rule
		rep.Deletable = unitsSize(units)
		if free, _, err = o.DiskSpace(o.Cache); err == nil {
			short, tight = free < rep.Floor && !o.Live, free < aim
		}
	}
	target := used
	if used > rep.Budget {
		target = rep.Budget * 8 / 10 // some headroom, so the next job does not trigger a trim at once
	}
	if tight {
		// The disk keeps less free than its reserve: free what it lacks
		// as well (the product images and slots next to the caches count).
		target = max(min(target, used-(aim-free)), 0)
	}
	list := make([]*cacheUnit, 0, len(units))
	var deletable int64
	for _, u := range units {
		list = append(list, u)
		deletable += u.size
	}
	if kept := used - deletable; kept >= target && !short && !o.Live {
		// Even without every cache entry the volumes stay over budget
		// (files in the home, installed binaries): emptying the caches
		// each hour would only slow jobs down. (A live pass deletes what
		// it may all the same: the rest waits for a full pass, and the
		// build cache it frees is what a busy node grows most.)
		rep.Skipped = fmt.Sprintf("%s of the caches are not cache entries kran may delete (the persistent home, installed binaries)", fmtGiB(kept))
		rep.Futile = tight
		return rep, nil
	}
	sort.Slice(list, func(i, j int) bool {
		if !list[i].last.Equal(list[j].last) {
			return list[i].last.Before(list[j].last)
		}
		return list[i].path < list[j].path
	})
	p := newTrimPlan(o, used, target, short, list)
	saveTrimPlan(o, p)
	// A live pass looks at each file again just before it goes (recheck):
	// Go may have used it since the scan.
	cur, complete := runTrimPlan(ctx, o, p, 0, used, units, false, &rep)
	if complete {
		dropTrimPlan(o)
	}
	rep.After = max(cur, 0)
	rep.Deletable = max(0, rep.Deletable-(used-rep.After))
	rep.Reclaimed = rep.Used - rep.After
	if f, _, err := o.DiskSpace(o.Cache); err == nil {
		rep.Free = f
	}
	rep.Futile = !o.Live && rep.Free < rep.Reserve && deletable-(used-rep.After) <= 0
	return rep, nil
}

// newTrimPlan keeps the entries a pass may delete, in order, as far as
// they could be needed: what brings the caches to the target, and as much
// again for entries a resumed pass skips because a job used them since.
func newTrimPlan(o cacheTrimOpts, used, target int64, short bool, list []*cacheUnit) *trimPlan {
	p := &trimPlan{Made: o.Now(), Cache: o.Cache, Tools: o.Tools, Used: used, Target: target, Short: short, Live: o.Live}
	need, sum := 2*(used-target), int64(0)
	for _, u := range list {
		if sum >= need {
			break
		}
		if !short && o.heldBack(u.last) {
			break
		}
		p.Entries = append(p.Entries, planEntry{Path: u.path, Root: u.root, Size: u.size, Last: u.last, Mise: u.mise, Members: u.members})
		sum += u.size
	}
	return p
}

// runTrimPlan deletes p's entries from index next on until the caches
// use no more than its target, and reports whether the plan is done (not
// stopped by ctx). recheck: the plan is from an earlier pass, so an entry
// is looked at again first: one that is gone counts as deleted, one a job
// used since stays (unless the disk is short). A live pass always looks
// again, also at its own fresh scan: a running go build may have used the
// entry since.
func runTrimPlan(ctx context.Context, o cacheTrimOpts, p *trimPlan, next int, cur int64, units map[string]*cacheUnit, recheck bool, rep *cacheReport) (int64, bool) {
	short := (p.Short || rep.Free < rep.Floor) && !o.Live
	save := func(i int) {
		saveTrimProgress(o, trimProgress{Made: p.Made, Next: i, Cur: max(cur, 0)})
	}
	i := next
	for ; i < len(p.Entries); i++ {
		if cur <= p.Target {
			break
		}
		if ctx.Err() != nil {
			save(i)
			return cur, false
		}
		e := p.Entries[i]
		u := units[e.Path]
		if u == nil {
			u = &cacheUnit{path: e.Path, root: e.Root, size: e.Size, last: e.Last, mise: e.Mise, members: e.Members}
		}
		if !short && o.heldBack(e.Last) {
			break // everything from here on was used just now
		}
		if u.gone || !validPlanEntry(o, e) || (o.Live && !liveKind(o, u)) {
			continue
		}
		if recheck || o.Live {
			if !unitExists(u) {
				cur -= u.size // deleted by the pass that stopped, or by its tool
				continue
			}
			if last := unitLast(u); !short && o.heldBack(last) {
				continue // a job used it since the plan was made (or scanned)
			}
		}
		// A cut mise install goes before the marker that tells mise so.
		for _, h := range cutMiseInstalls(u, o.Tools, units) {
			if removeCacheUnit(h) == nil {
				h.gone = true
				cur -= h.size
				rep.Removed++
			}
		}
		if err := removeCacheUnit(u); err != nil {
			continue
		}
		u.gone = true
		cur -= u.size
		rep.Removed++
		afterTrimRemove()
		if (i+1-next)%cacheProgressEvery == 0 {
			save(i + 1)
		}
	}
	return cur, true
}

// resumeTrim continues the plan an earlier pass left (SPEC §6.2).
func resumeTrim(ctx context.Context, o cacheTrimOpts, rep cacheReport, p *trimPlan, pr trimProgress, free int64) (cacheReport, error) {
	units := map[string]*cacheUnit{}
	if o.Tools != "" {
		// The tools volume (mise installs) is small: scanned for the
		// installs a cut marker in the plan takes along.
		if _, tu, err := cacheScan(o.Tools, true, map[[2]uint64]bool{}); err == nil {
			for k, u := range tu {
				units[k] = u
			}
		}
	}
	rep.Used = pr.Cur
	cur, complete := runTrimPlan(ctx, o, p, pr.Next, pr.Cur, units, true, &rep)
	if complete {
		dropTrimPlan(o)
	}
	rep.After = max(cur, 0)
	rep.Reclaimed = rep.Used - rep.After
	if f, _, err := o.DiskSpace(o.Cache); err == nil {
		rep.Free = f
	} else {
		rep.Free = free
	}
	rep.Futile = !o.Live && complete && rep.Free < rep.Reserve && rep.After > p.Target
	return rep, nil
}

// loadTrimPlan returns the plan an earlier pass left with its progress,
// when it is of these volumes and younger than cachePlanMaxAge.
func loadTrimPlan(o cacheTrimOpts) (*trimPlan, trimProgress, bool) {
	var p trimPlan
	var pr trimProgress
	b, err := os.ReadFile(planPath(o))
	if err != nil || json.Unmarshal(b, &p) != nil {
		return nil, pr, false
	}
	if p.Cache != o.Cache || p.Tools != o.Tools || o.Now().Sub(p.Made) > cachePlanMaxAge || o.Now().Before(p.Made) {
		dropTrimPlan(o)
		return nil, pr, false
	}
	if p.Live != o.Live {
		dropTrimPlan(o) // not this kind's plan (the two have files of their own)
		return nil, pr, false
	}
	pr = trimProgress{Made: p.Made, Cur: p.Used}
	if b, err := os.ReadFile(progressPath(o)); err == nil {
		var got trimProgress
		if json.Unmarshal(b, &got) == nil && got.Made.Equal(p.Made) && got.Next >= 0 && got.Next <= len(p.Entries) {
			pr = got
		}
	}
	return &p, pr, true
}

// saveTrimPlan and saveTrimProgress write atomically; a write that fails
// (a disk too full for it) only costs the next pass its scan.
func saveTrimPlan(o cacheTrimOpts, p *trimPlan) {
	if len(p.Entries) == 0 {
		return
	}
	if b, err := json.Marshal(p); err == nil {
		writeFileAtomic(planPath(o), b, 0o644)
		os.Remove(progressPath(o))
	}
}

func saveTrimProgress(o cacheTrimOpts, pr trimProgress) {
	if b, err := json.Marshal(pr); err == nil {
		writeFileAtomic(progressPath(o), b, 0o644)
	}
}

func dropTrimPlan(o cacheTrimOpts) {
	os.Remove(planPath(o))
	os.Remove(progressPath(o))
}

// planPath and progressPath: the files of o's kind of pass (a full pass
// and a live pass keep a plan each).
func planPath(o cacheTrimOpts) string {
	if o.Live {
		return filepath.Join(o.Cache, cacheLivePlanFile)
	}
	return filepath.Join(o.Cache, cachePlanFile)
}

func progressPath(o cacheTrimOpts) string {
	if o.Live {
		return filepath.Join(o.Cache, cacheLiveProgressFile)
	}
	return filepath.Join(o.Cache, cacheProgressFile)
}

// removeStaleTrimTmp removes the temporary files a kill between writing a
// plan or progress file and renaming it left in the cache root: only by
// their exact name (<file>.tmp-<8 hex>, writeFileAtomic's), regular
// files, older than cacheTmpMaxAge.
func removeStaleTrimTmp(o cacheTrimOpts) {
	ents, err := os.ReadDir(o.Cache)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		ok := false
		for _, base := range []string{cachePlanFile, cacheProgressFile, cacheLivePlanFile, cacheLiveProgressFile} {
			if rest, found := strings.CutPrefix(name, base+".tmp-"); found && len(rest) == 8 && isLowerHex(rest) {
				ok = true
			}
		}
		if !ok {
			continue
		}
		if fi, err := e.Info(); err == nil && o.Now().Sub(fi.ModTime()) > cacheTmpMaxAge {
			os.Remove(filepath.Join(o.Cache, name))
		}
	}
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validPlanEntry: a plan is read from the volume a job can write, so each
// entry is held to what a scan would have made of it: inside its root, a
// unit cacheUnitDepth names as a whole (a Go module version: the key of
// goModVersionKey, its members inside gomod), and of the kind it says.
func validPlanEntry(o cacheTrimOpts, e planEntry) bool {
	var root string
	switch {
	case e.Root != "" && e.Root == o.Cache:
		root = o.Cache
	case e.Root != "" && o.Tools != "" && e.Root == o.Tools:
		root = o.Tools
	default:
		return false
	}
	if e.Mise != (root == o.Tools) || filepath.Clean(e.Path) != e.Path {
		return false
	}
	rel, err := filepath.Rel(root, e.Path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(e.Members) > 0 {
		key, _, ok := goModVersionKey(parts)
		if !ok || root != o.Cache || filepath.Join(root, filepath.FromSlash(key)) != e.Path {
			return false
		}
		for _, m := range e.Members {
			mr, err := filepath.Rel(root, m)
			if err != nil || filepath.Clean(m) != m || strings.HasPrefix(mr, "..") {
				return false
			}
			if mk, _, ok := goModVersionKey(strings.Split(filepath.ToSlash(mr), "/")); !ok || mk != key {
				return false
			}
		}
		return true
	}
	return cacheUnitDepth(root == o.Tools, parts) == len(parts)
}

// unitExists: some part of u is still there.
func unitExists(u *cacheUnit) bool {
	for _, m := range append([]string{u.path}, u.members...) {
		if _, err := os.Lstat(m); err == nil {
			return true
		}
	}
	return false
}

// unitLast is u's latest access or change of a file, as cacheScan reads it.
func unitLast(u *cacheUnit) time.Time {
	var last time.Time
	paths := u.members
	if len(paths) == 0 {
		paths = []string{u.path}
	}
	for _, root := range paths {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			execDir := d.IsDir() && p == root && isGoExecDir(p) // its own mtime, as cacheScan reads it
			if d.IsDir() && !execDir {
				return nil
			}
			var st unix.Stat_t
			if unix.Lstat(p, &st) != nil {
				return nil
			}
			if execDir {
				if mt := time.Unix(st.Mtim.Unix()); mt.After(last) {
					last = mt
				}
				return nil
			}
			t := time.Unix(st.Atim.Unix())
			if mt := time.Unix(st.Mtim.Unix()); mt.After(t) {
				t = mt
			}
			if t.After(last) {
				last = t
			}
			return nil
		})
	}
	return last
}

func scanCaches(o cacheTrimOpts) (int64, map[string]*cacheUnit, error) {
	seen := map[[2]uint64]bool{}
	used, units, err := cacheScan(o.Cache, false, seen)
	if err != nil {
		return 0, nil, err
	}
	if o.Tools != "" {
		n, tu, err := cacheScan(o.Tools, true, seen)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, nil, err
		}
		used += n
		for k, v := range tu {
			units[k] = v
		}
	}
	return used, units, nil
}

// removeCacheUnit moves u into its root's trash (atomic for a tool that
// looks for it) and deletes it there.
func removeCacheUnit(u *cacheUnit) error {
	trash := filepath.Join(u.root, cacheTrashDir)
	if err := os.MkdirAll(trash, 0o700); err != nil {
		return err
	}
	if len(u.members) > 0 {
		// A Go module version: every part is renamed out first (quick), so
		// the window in which a tool finds it half there is as short as a
		// few renames; then they are deleted in the trash.
		bin := filepath.Join(trash, randHex(8))
		if err := os.Mkdir(bin, 0o700); err != nil {
			return err
		}
		// The order is the repair order (goModMemberRank): a kill between
		// renames leaves .info and .mod, which Go repairs offline. A failure
		// puts every moved part back and deletes nothing.
		members := slices.Clone(u.members)
		sort.SliceStable(members, func(i, j int) bool { return goModMemberRank(members[i]) < goModMemberRank(members[j]) })
		type moved struct{ from, to string }
		var done []moved
		for i, m := range members {
			if fi, err := os.Lstat(m); err == nil && fi.IsDir() && fi.Mode().Perm()&0o200 == 0 {
				os.Chmod(m, fi.Mode().Perm()|0o700)
			}
			to := filepath.Join(bin, strconv.Itoa(i))
			if err := cacheRename(m, to); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				for k := len(done) - 1; k >= 0; k-- {
					os.Rename(done[k].to, done[k].from)
				}
				os.Remove(bin)
				return err
			}
			done = append(done, moved{m, to})
		}
		removeAllForce(bin)
		return nil
	}
	// Go's module cache is read-only; a directory needs write permission
	// to move to another parent.
	if fi, err := os.Lstat(u.path); err == nil && fi.IsDir() && fi.Mode().Perm()&0o200 == 0 {
		os.Chmod(u.path, fi.Mode().Perm()|0o700)
	}
	dst := filepath.Join(trash, randHex(8))
	if err := os.Rename(u.path, dst); err != nil {
		return err
	}
	if u.mise {
		removeDanglingLinks(filepath.Dir(u.path))
	}
	return removeAllForce(dst)
}

// removeDanglingLinks drops symlinks in dir whose target is gone (mise's
// "node/24 -> 24.8.0" aliases would otherwise claim an install).
func removeDanglingLinks(dir string) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.Type()&fs.ModeSymlink == 0 {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			os.Remove(p)
		}
	}
}

// removeAllForce is os.RemoveAll that also deletes directories a job left
// without their read, write or search bit (Go's module cache is read-only).
func removeAllForce(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	return removeTreeForce(p)
}

// pruneWithTools runs the tools' own pruning where it removes only what
// nothing refers to: `uv cache prune`, with a uv already installed in the
// tools volume (never a download). Go trims its build cache itself (files
// unused for five days); `pnpm store prune` is not used, since node_modules
// in a slot are copies of the store (another mount) and it would see every
// package as unreferenced.
func pruneWithTools(ctx context.Context, cache, tools string) {
	ver := installedVersion(filepath.Join(tools, "mise", "installs", "uv"))
	if ver == "" {
		return
	}
	if _, err := os.Stat(filepath.Join(cache, "uv")); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "mise", "exec", "uv@"+ver, "--", "uv", "cache", "prune", "--cache-dir", filepath.Join(cache, "uv"))
	cmd.Env = append(os.Environ(), "MISE_OFFLINE=1", "HOME=/tmp")
	cmd.Stdout, cmd.Stderr = nil, nil
	cmd.Run()
}

// installedVersion is the newest-named installed version in a mise
// installs dir ("" when none).
func installedVersion(dir string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best := ""
	for _, e := range ents {
		if !e.IsDir() || !ctrVersionRe.MatchString(e.Name()) {
			continue
		}
		if best == "" || compareVersions(e.Name(), best) > 0 {
			best = e.Name()
		}
	}
	return best
}

// compareVersions orders dotted versions numerically where it can.
func compareVersions(a, b string) int {
	va, _, oka := parseVer(a)
	vb, _, okb := parseVer(b)
	if oka && okb {
		for i := range va {
			if va[i] != vb[i] {
				if va[i] < vb[i] {
					return -1
				}
				return 1
			}
		}
	}
	return strings.Compare(a, b)
}

// CacheTrim implements `kran internal cache-trim` (in the trim container).
// It prints a cacheReport as JSON.
func CacheTrim(args []string) int { return cacheTrimCLI(args, os.Stdout, os.Stderr) }

func cacheTrimCLI(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cache-trim", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cache := fs.String("cache", ctrCache, "the cache volume")
	tools := fs.String("tools", ctrTools, "the tools volume")
	budget := fs.Int64("budget", 0, "bytes the caches may use (0: automatic)")
	reserve := fs.Int64("reserve", 0, "free bytes to keep on the disk (0: automatic)")
	floor := fs.Int64("floor", 0, "free bytes below which to trim harder (0: automatic)")
	recent := fs.Duration("recent", time.Hour, "keep entries used this recently")
	live := fs.Bool("live", false, "while jobs hold the caches, delete what may go while they run (Go's build cache) instead of skipping")
	cutoff := fs.Int64("cutoff", 0, "with --live: unix seconds; only files last used before it may go (the oldest running job's start less an hour)")
	readerAge := fs.Int64("reader-age", -1, "with --live: seconds since the oldest process that may use the cache started (read by the daemon); replaces --cutoff: files last used before then less an hour may go")
	aim := fs.Int64("aim", 0, "with --live: free bytes to reach when the disk keeps less (0: the reserve)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rep := cacheReport{}
	lock, err := os.OpenFile(filepath.Join(*cache, cacheLockFile), os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		fmt.Fprintf(stderr, "kran: cache trim: %v\n", err)
		return 1
	}
	defer lock.Close()
	o := cacheTrimOpts{Cache: *cache, Tools: *tools, Budget: *budget, Reserve: *reserve, Floor: *floor, Recent: *recent, Prune: pruneWithTools}
	switch {
	case *live:
		// Only ever the shared lock, as the jobs take it, and always a live
		// pass: with the lock free (a job that was tracked but whose
		// kran-init has not reached its flock yet), an exclusive lock and a
		// full pass would be a full trim beside a starting job. A full trim
		// (another daemon's) holds it exclusively: this one stays out.
		if unix.Flock(int(lock.Fd()), unix.LOCK_SH|unix.LOCK_NB) != nil {
			rep.Skipped = "another trim is running"
			break
		}
		o.Live = true
		o.Aim = *aim
		switch {
		case *readerAge >= 0:
			// Judged on this container's clock, the one the file times
			// come from: no clock of another machine enters it.
			o.Cutoff = time.Now().Add(-time.Duration(*readerAge)*time.Second - time.Hour - cacheClockMargin)
			o.ByProcess = true
		case *cutoff > 0:
			o.Cutoff = time.Unix(*cutoff, 0)
		}
		rep, err = trimCaches(context.Background(), o)
	case unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil:
		rep, err = trimCaches(context.Background(), o)
	default:
		rep.Skipped = "a job is using the caches"
	}
	if err != nil {
		fmt.Fprintf(stderr, "kran: cache trim: %v\n", err)
		return 1
	}
	json.NewEncoder(stdout).Encode(rep)
	return 0
}
