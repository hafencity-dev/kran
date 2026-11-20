package daemon

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// A scan of the working tree that runs longer than scanNoticeAfter is named
// in the job's waiting line ("scanning the working tree (5s so far)"); a
// shorter one is not. The clock is injected: no wall time is measured.
func TestLongScanIsNamedInTheWaitingLine(t *testing.T) {
	c := newCluster(t, "a")
	d := c.nodes["a"].start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	e, err := d.submit(shSpec(ws, "true"))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	now := start
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(el time.Duration) { mu.Lock(); now = start.Add(el); mu.Unlock() }
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { watchScan(ctx, e, start, ticks, clock); close(done) }()
	set(2 * time.Second)
	ticks <- time.Time{}
	set(5 * time.Second)
	ticks <- time.Time{}
	ticks <- time.Time{} // the second tick is taken only once the first was handled
	cancel()
	<-done
	if r := e.snapshot().Reason; !strings.Contains(r, "scanning the working tree (5s so far)") {
		t.Fatalf("reason %q", r)
	}
}
