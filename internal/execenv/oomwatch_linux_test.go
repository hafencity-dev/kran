package execenv

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestMemEventsWatchReadsChangesAndEnds (review, OOM round 2, F1): the
// watch calls read when the file changes, and closing stop ends it: its
// reader returns (done is closed), so nothing reads the descriptor after
// it was closed and nothing is read after the watch ended.
func TestMemEventsWatchReadsChangesAndEnds(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "memory.events")
	if err := os.WriteFile(file, []byte("oom 0\noom_kill 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	reads := make(chan struct{}, 64)
	stop := make(chan struct{})
	done, ok := watchMemEvents(dir, func() {
		mu.Lock()
		n++
		mu.Unlock()
		reads <- struct{}{}
	}, stop)
	if !ok {
		t.Fatal("no watch")
	}
	if err := os.WriteFile(file, []byte("oom 1\noom_kill 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	<-reads // a change is read (the test's own deadline bounds a hang)
	close(stop)
	<-done // the reader ended: the closed descriptor is not read again
	mu.Lock()
	before := n
	mu.Unlock()
	if err := os.WriteFile(file, []byte("oom 2\noom_kill 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	after := n
	mu.Unlock()
	if after != before {
		t.Fatalf("read %d times after the watch ended", after-before)
	}
}
