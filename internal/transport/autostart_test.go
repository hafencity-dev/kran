//go:build unix

package transport

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestEnsureDaemonSpawnsOnce(t *testing.T) {
	old := serviceGrace
	serviceGrace = 50 * time.Millisecond
	defer func() { serviceGrace = old }()
	dir := shortDir(t)
	sock := filepath.Join(dir, "p.sock")
	lock := filepath.Join(dir, "start.lock")
	var spawns atomic.Int32
	var mu sync.Mutex
	var ln net.Listener
	spawn := func() (func() error, error) {
		spawns.Add(1)
		stop := make(chan struct{})
		go func() {
			time.Sleep(200 * time.Millisecond) // daemon start-up time
			l, err := ListenUnix(sock)
			if err != nil {
				return
			}
			mu.Lock()
			ln = l
			mu.Unlock()
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					c.Close()
				}
			}()
		}()
		return func() error { <-stop; return nil }, nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- ensureDaemon(context.Background(), sock, lock, spawn)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := spawns.Load(); n != 1 {
		t.Fatalf("spawned %d daemons, want 1", n)
	}
	// Already running: no spawn.
	if err := ensureDaemon(context.Background(), sock, lock, spawn); err != nil || spawns.Load() != 1 {
		t.Fatalf("err %v spawns %d", err, spawns.Load())
	}
	mu.Lock()
	ln.Close()
	mu.Unlock()
}

func TestEnsureDaemonReportsEarlyExit(t *testing.T) {
	old := serviceGrace
	serviceGrace = 10 * time.Millisecond
	defer func() { serviceGrace = old }()
	dir := shortDir(t)
	err := ensureDaemon(context.Background(), filepath.Join(dir, "p.sock"), filepath.Join(dir, "l"), func() (func() error, error) {
		return func() error { return nil }, nil
	})
	if err == nil || !strings.Contains(err.Error(), "stopped right after starting") {
		t.Fatalf("err = %v", err)
	}
}

// fakeDaemonAt opens sock like a starting daemon would.
func fakeDaemonAt(t *testing.T, sock string) {
	t.Helper()
	l, err := ListenUnix(sock)
	if err != nil {
		t.Error(err)
		return
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
}

// TestAutostartStartsTheInstalledService: with a service installed, an
// on-demand start goes through it (its settings), never a bare daemon;
// when it cannot be started, nothing is started; without one, the daemon
// is spawned on demand as before.
func TestAutostartStartsTheInstalledService(t *testing.T) {
	old := serviceGrace
	serviceGrace = 10 * time.Millisecond
	defer func() { serviceGrace = old }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var spawns atomic.Int32
	spawn := func(sock string) spawnFunc {
		return func() (func() error, error) {
			spawns.Add(1)
			fakeDaemonAt(t, sock)
			return func() error { <-ctx.Done(); return nil }, nil
		}
	}

	dir := shortDir(t)
	sock, lock := filepath.Join(dir, "a.sock"), filepath.Join(dir, "a.lock")
	var started atomic.Int32
	service := func(context.Context) (bool, error) { started.Add(1); fakeDaemonAt(t, sock); return true, nil }
	if err := ensureDaemon(ctx, sock, lock, serviceFirst(ctx, service, spawn(sock))); err != nil || started.Load() != 1 || spawns.Load() != 0 {
		t.Fatalf("installed service: err %v, service starts %d, bare spawns %d", err, started.Load(), spawns.Load())
	}

	sock, lock = filepath.Join(dir, "b.sock"), filepath.Join(dir, "b.lock")
	broken := func(context.Context) (bool, error) {
		return true, errors.New("the kran service is installed on this machine but could not be started")
	}
	err := ensureDaemon(ctx, sock, lock, serviceFirst(ctx, broken, spawn(sock)))
	if err == nil || !strings.Contains(err.Error(), "could not be started") || spawns.Load() != 0 {
		t.Fatalf("service that cannot start: err %v, bare spawns %d", err, spawns.Load())
	}

	sock, lock = filepath.Join(dir, "c.sock"), filepath.Join(dir, "c.lock")
	none := func(context.Context) (bool, error) { return false, nil }
	if err := ensureDaemon(ctx, sock, lock, serviceFirst(ctx, none, spawn(sock))); err != nil || spawns.Load() != 1 {
		t.Fatalf("no service: err %v, bare spawns %d", err, spawns.Load())
	}
}
