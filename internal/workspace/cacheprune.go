package workspace

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Pruning the sync hash cache (SPEC §6.2): one file per workspace root
// that was ever synced, kept until now without bound (gx10 2026-11-30:
// 3,235 files, 10.9 GiB, 8.3 GiB of them untouched for three days, mostly
// worktrees long removed). A file unused for HashCacheMaxAge goes; a
// missing file only costs that root one full rehash at its next sync.
//
// "Used" is the file's mtime: a scan that changed something rewrites it,
// and a load moves it forward when it is a day old (markCacheUsed), so a
// root synced unchanged every day keeps its file. A file a scan has open
// is never deleted: every scan registers its root's file (useCache) from
// before it loads it until after it saved it, and the prune checks that
// registration and deletes under the same lock, so a scan either
// registered first (the file stays) or starts after the deletion (and
// finds no file: a full rehash). Only this process scans these files (the
// daemon's one scanner owns the cache dir).

// HashCacheMaxAge is how long a hash cache file may stay unused.
const HashCacheMaxAge = 7 * 24 * time.Hour

// cacheUseEvery: a load moves a file's mtime forward when it is older.
const cacheUseEvery = 24 * time.Hour

func markCacheUsed(file string, now time.Time) {
	if fi, err := os.Stat(file); err == nil && now.Sub(fi.ModTime()) > cacheUseEvery {
		os.Chtimes(file, now, now)
	}
}

// useCache registers file as in use by a scan; the returned func ends it.
func (s *scanner) useCache(file string) func() {
	s.cacheMu.Lock()
	s.inUse[file]++
	s.cacheMu.Unlock()
	return func() {
		s.cacheMu.Lock()
		if s.inUse[file]--; s.inUse[file] <= 0 {
			delete(s.inUse, file)
		}
		s.cacheMu.Unlock()
	}
}

// CachePrune is what a pass removed (or, dry, would remove).
type CachePrune struct {
	Files int
	Bytes int64
}

// CachePruner prunes a scanner's hash cache (the daemon's scanner is one).
type CachePruner interface {
	PruneCache(now time.Time, maxAge time.Duration, dry bool) CachePrune
}

// PruneCache removes hash cache files last used before now − maxAge,
// oldest first, never one a scan has registered.
func (s *scanner) PruneCache(now time.Time, maxAge time.Duration, dry bool) CachePrune {
	dir := filepath.Join(s.cacheDir, "hashcache")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return CachePrune{}
	}
	type old struct {
		path string
		size int64
		at   time.Time
	}
	var list []old
	for _, e := range ents {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".bin") {
			continue // the saves' .tmp-* files are theirs
		}
		fi, err := e.Info()
		if err != nil || now.Sub(fi.ModTime()) <= maxAge {
			continue
		}
		list = append(list, old{filepath.Join(dir, e.Name()), fi.Size(), fi.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].at.Before(list[j].at) })
	var r CachePrune
	for _, o := range list {
		s.cacheMu.Lock()
		busy := s.inUse[o.path] > 0
		removed := false
		if !busy {
			if dry {
				removed = true
			} else if fi, err := os.Stat(o.path); err == nil && now.Sub(fi.ModTime()) > maxAge && os.Remove(o.path) == nil {
				removed = true // looked at again: a save since made it new
			}
		}
		s.cacheMu.Unlock()
		if removed {
			r.Files++
			r.Bytes += o.size
		}
	}
	return r
}
