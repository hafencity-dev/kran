package workspace

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Scans run a few at a time, and jobs of the same tree share one (SPEC
// §6.7, "Scans at a time"). Every job placed on another machine scans its
// tree; unbounded, the scans of dozens of jobs read the same disk at once
// (2026-12-01: kran's daemon was the largest reader of an origin's
// saturated disk).
//
// A shared scan is never older than the request it answers: a request joins
// only a scan that has not started yet, so a file changed before a job asked
// is in that job's manifest. Requests that arrive while a tree is being
// scanned wait together for one scan after it.
const (
	// ScanSlots: how many scans run at once unless submit.scans_at_once
	// says otherwise.
	ScanSlots = 4
	// scanSlotLease: a scan that has run this long stops counting against
	// ScanSlots and no longer holds back the next scan of its tree, so a
	// stuck one (a hung network file system) cannot stop every job.
	scanSlotLease = listIdle
)

type urgentKey struct{}

// Urgent marks a scan that must not wait for a slot: a job's rescan while
// the target already holds room for it, which it lets go when no step of the
// job comes (ReservationTTL). It still shares a scan not yet started.
func Urgent(ctx context.Context) context.Context { return context.WithValue(ctx, urgentKey{}, true) }

// IsUrgent reports whether ctx was marked by Urgent.
func IsUrgent(ctx context.Context) bool { v, _ := ctx.Value(urgentKey{}).(bool); return v }

// flight is one scan and everyone waiting for it.
type flight struct {
	key    string
	run    func(context.Context) (*proto.Manifest, error)
	ctx    context.Context // canceled when nobody waits any more
	cancel context.CancelFunc

	waiters int
	urgent  bool
	// counted: it holds a slot and is its tree's running scan.
	counted bool

	done chan struct{} // closed once m and err are set
	m    *proto.Manifest
	err  error
}

type scanQueue struct {
	mu      sync.Mutex
	slots   int
	busy    int                // counted scans running
	queue   []*flight          // not started, oldest first
	next    map[string]*flight // a tree's scan not started yet
	running map[string]int     // counted scans running, by tree
	// lease returns the end of a started scan's lease and its stop.
	lease func() (<-chan time.Time, func())
	// joined (tests) is called once a request waits for its scan.
	joined func()
}

func newScanQueue() *scanQueue {
	return &scanQueue{slots: ScanSlots, next: map[string]*flight{}, running: map[string]int{},
		lease: func() (<-chan time.Time, func()) {
			t := time.NewTimer(scanSlotLease)
			return t.C, func() { t.Stop() }
		}}
}

// scan returns the manifest of a scan of key that started after this call:
// run's, or that of another request for the same key that had not started.
// The caller owns the manifest it gets.
func (q *scanQueue) scan(ctx context.Context, key string, run func(context.Context) (*proto.Manifest, error)) (*proto.Manifest, error) {
	q.mu.Lock()
	f := q.next[key]
	if f == nil {
		fctx, cancel := context.WithCancel(context.Background())
		f = &flight{key: key, run: run, ctx: fctx, cancel: cancel, done: make(chan struct{})}
		q.next[key] = f
		q.queue = append(q.queue, f)
	}
	f.waiters++
	f.urgent = f.urgent || IsUrgent(ctx)
	q.dispatchLocked()
	q.mu.Unlock()
	if q.joined != nil {
		q.joined()
	}
	select {
	case <-f.done:
		return cloneManifest(f.m), f.err
	case <-ctx.Done():
		q.leave(f)
		return nil, ctx.Err()
	}
}

// dispatchLocked starts what may start: urgent scans at once, the others in
// order while a slot is free and their tree is not being scanned.
func (q *scanQueue) dispatchLocked() {
	waiting := q.queue[:0]
	for _, f := range q.queue {
		switch {
		case f.urgent:
		case q.busy < q.slots && q.running[f.key] == 0:
			f.counted = true
			q.busy++
			q.running[f.key]++
		default:
			waiting = append(waiting, f)
			continue
		}
		delete(q.next, f.key) // started: nobody joins it any more
		go q.fly(f)
	}
	clear(q.queue[len(waiting):])
	q.queue = waiting
}

// leave takes one waiter off f; a scan nobody waits for is canceled, and
// dropped when it has not started.
func (q *scanQueue) leave(f *flight) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if f.waiters--; f.waiters > 0 {
		return
	}
	f.cancel()
	if q.next[f.key] == f {
		delete(q.next, f.key)
		q.queue = slices.DeleteFunc(q.queue, func(g *flight) bool { return g == f })
	}
}

func (q *scanQueue) fly(f *flight) {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer func() {
			if r := recover(); r != nil {
				f.err = fmt.Errorf("scan panicked: %v", r)
			}
		}()
		f.m, f.err = f.run(f.ctx)
	}()
	expired, stop := q.lease()
	defer stop()
	select {
	case <-finished:
	case <-expired:
		q.mu.Lock()
		q.releaseLocked(f)
		q.mu.Unlock()
		<-finished
	}
	q.mu.Lock()
	q.releaseLocked(f)
	q.mu.Unlock()
	f.cancel()
	if f.m == nil && f.err == nil { // the scan's goroutine ended without answering
		f.err = errors.New("scan ended without a result")
	}
	close(f.done)
}

// releaseLocked gives back f's slot, once.
func (q *scanQueue) releaseLocked(f *flight) {
	if !f.counted {
		return
	}
	f.counted = false
	q.busy--
	if q.running[f.key]--; q.running[f.key] <= 0 {
		delete(q.running, f.key)
	}
	q.dispatchLocked()
}

// scanKey names what a scan's result depends on.
func scanKey(ws proto.Workspace, include, exclude []string) string {
	return fmt.Sprintf("%q %q %t %q %q", ws.Root, ws.RepoID, ws.Git, include, exclude)
}

func cloneManifest(m *proto.Manifest) *proto.Manifest {
	if m == nil {
		return nil
	}
	c := *m
	c.Entries = slices.Clone(m.Entries)
	c.Keep = slices.Clone(m.Keep)
	return &c
}
