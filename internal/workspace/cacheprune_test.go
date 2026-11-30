package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The sync hash cache pruned by use (SPEC §6.2).

func pruneFixture(t *testing.T) (*scanner, string, time.Time) {
	t.Helper()
	sc, err := newScanner(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := sc.(*scanner)
	dir := filepath.Join(s.cacheDir, "hashcache")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return s, dir, time.Now()
}

func cacheAt(t *testing.T, path string, size int, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, at, at)
}

// A file unused for 7 days goes, a younger one stays, one a scan has
// registered stays however old, a save's temp file is not touched; the
// dry run counts exactly what the real pass removes.
func TestHashCachePruneByAgeNeverInUse(t *testing.T) {
	s, dir, now := pruneFixture(t)
	old := filepath.Join(dir, "aaaaaaaaaaaaaaaaaaaaaaaa.bin")
	busy := filepath.Join(dir, "bbbbbbbbbbbbbbbbbbbbbbbb.bin")
	young := filepath.Join(dir, "cccccccccccccccccccccccc.bin")
	tmp := filepath.Join(dir, ".tmp-123")
	cacheAt(t, old, 100, now.Add(-8*24*time.Hour))
	cacheAt(t, busy, 200, now.Add(-30*24*time.Hour))
	cacheAt(t, young, 300, now.Add(-6*24*time.Hour))
	cacheAt(t, tmp, 400, now.Add(-30*24*time.Hour))
	done := s.useCache(busy) // a scan of that root runs
	dry := s.PruneCache(now, HashCacheMaxAge, true)
	if !exists(old) {
		t.Fatal("the dry run removed a file")
	}
	real := s.PruneCache(now, HashCacheMaxAge, false)
	if dry != real || real != (CachePrune{Files: 1, Bytes: 100}) {
		t.Errorf("dry %+v, real %+v: want one file of 100 bytes", dry, real)
	}
	if exists(old) || !exists(busy) || !exists(young) || !exists(tmp) {
		t.Errorf("old %t busy %t young %t tmp %t: want only old gone", exists(old), exists(busy), exists(young), exists(tmp))
	}
	done()
	if r := s.PruneCache(now, HashCacheMaxAge, false); r.Files != 1 || exists(busy) {
		t.Errorf("after the scan ended: %+v, busy kept %t", r, exists(busy))
	}
}

// A load marks a file a day old as used, so a root synced unchanged every
// day keeps it.
func TestHashCacheLoadMarksUse(t *testing.T) {
	s, _, now := pruneFixture(t)
	root := "/some/root"
	if err := saveCache(s.cacheDir, root, map[string]cacheEntry{}); err != nil {
		t.Fatal(err)
	}
	file := cacheFile(s.cacheDir, root)
	at := now.Add(-6 * 24 * time.Hour)
	os.Chtimes(file, at, at)
	loadCache(s.cacheDir, root)
	if fi, _ := os.Stat(file); now.Sub(fi.ModTime()) > time.Minute {
		t.Errorf("a load did not mark the file used: mtime %v", fi.ModTime())
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

// A prune that runs while a scan holds its tree's hash cache file (between
// its load and its save) leaves the file: Scan registers it (review N5,
// mutation D: dropping the registration in Scan deletes it here).
func TestScanHoldsItsHashCacheAgainstAPrune(t *testing.T) {
	s, _, _ := pruneFixture(t)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(filepath.Join(root, "f.txt"), old, old) // outside the racy window: it is cached
	ws := proto.Workspace{Root: root}
	if _, err := s.Scan(context.Background(), ws, nil, nil); err != nil {
		t.Fatal(err)
	}
	file := cacheFile(s.cacheDir, root)
	if !exists(file) {
		t.Fatal("the first scan wrote no hash cache file")
	}
	var during bool
	ran := false
	prev := afterCacheLoad
	afterCacheLoad = func(string) {
		ran = true
		at := time.Now().Add(-30 * 24 * time.Hour)
		os.Chtimes(file, at, at) // unused for a month, as far as its time says
		s.PruneCache(time.Now(), HashCacheMaxAge, false)
		during = exists(file)
	}
	t.Cleanup(func() { afterCacheLoad = prev })
	if _, err := s.Scan(context.Background(), ws, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !ran || !during {
		t.Errorf("hook ran %t, file kept during the scan %t: a prune removed a file a scan held", ran, during)
	}
	// After the scan the same prune takes it.
	at := time.Now().Add(-30 * 24 * time.Hour)
	os.Chtimes(file, at, at)
	if r := s.PruneCache(time.Now(), HashCacheMaxAge, false); r.Files != 1 || exists(file) {
		t.Errorf("after the scan: %+v", r)
	}
}
