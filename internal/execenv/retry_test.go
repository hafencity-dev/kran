package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

func withID(id string) jobOpt { return func(r *StartRequest) { r.Spec.ID = id } }

// A job started again on the node where its earlier attempt ended (its
// setup failed there, say) starts; it collided with the earlier attempt's
// directory before ("job … already exists").
func TestStartAgainAfterAnEarlierAttemptEndedHere(t *testing.T) {
	for _, forget := range []bool{false, true} {
		name := "tracked"
		if forget {
			name = "after-a-restart"
		}
		t.Run(name, func(t *testing.T) {
			te := newTestEnv(t)
			ref := te.slot("r-again", map[string]string{"f": "x"}, proto.RuntimeNative)
			id := newJobID()
			first := waitExit(t, te.start(ref, sh("echo first"), withID(id), withSetup("exit 3")), 30*time.Second)
			if first.State == proto.JobSucceeded {
				t.Fatalf("the first attempt's setup should have failed: %+v", first)
			}
			if forget { // a restarted daemon knows the directory only
				te.m.jobsMu.Lock()
				delete(te.m.jobs, id)
				te.m.jobsMu.Unlock()
			}
			p := te.start(ref, sh("echo again"), withID(id))
			exit := waitExit(t, p, 30*time.Second)
			out, _ := output(t, p)
			if exit.State != proto.JobSucceeded || !strings.Contains(out, "again") {
				t.Fatalf("second attempt: %+v %q", exit, out)
			}
		})
	}
}

// The status is the supervisor's last write, but its lock goes only when
// its process exits: a start in that moment waits for it instead of
// failing with "job … already exists". The test holds the lock itself, as
// the exiting supervisor does, and lets it go a little later.
func TestStartAgainWaitsForTheEndedSupervisorToLetGo(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot("r-late", map[string]string{"f": "x"}, proto.RuntimeNative)
	id := newJobID()
	waitExit(t, te.start(ref, sh("echo first"), withID(id), withSetup("exit 3")), 30*time.Second)

	lock := holdJobLock(t, te.m.l.job(id))
	var released atomic.Bool
	fd, done := int(lock.Fd()), make(chan struct{})
	let := time.AfterFunc(300*time.Millisecond, func() {
		defer close(done)
		released.Store(true)
		unix.Flock(fd, unix.LOCK_UN)
	})
	defer func() { // before the cleanup closes the lock's file
		if !let.Stop() {
			<-done
		}
	}()

	p := te.start(ref, sh("echo again"), withID(id))
	if !released.Load() {
		t.Fatal("the second attempt started while the earlier supervisor still held the lock")
	}
	exit := waitExit(t, p, 30*time.Second)
	out, _ := output(t, p)
	if exit.State != proto.JobSucceeded || !strings.Contains(out, "again") {
		t.Fatalf("second attempt: %+v %q", exit, out)
	}
}

// The wait is bounded: a lock that stays held leaves the earlier attempt
// as it is and the start is refused.
func TestStartRefusesAnEndedAttemptWhoseLockStaysHeld(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot("r-held", map[string]string{"f": "x"}, proto.RuntimeNative)
	ref2 := te.slot("r-held2", map[string]string{"f": "x"}, proto.RuntimeNative)
	id := newJobID()
	waitExit(t, te.start(ref, sh("echo first"), withID(id), withSetup("exit 3")), 30*time.Second)
	dir := te.m.l.job(id)
	holdJobLock(t, dir)

	_, err := te.m.Start(context.Background(), StartRequest{
		Spec: proto.JobSpec{ID: id, Argv: sh("echo two"), Workspace: proto.Workspace{Root: "/origin/r-held2", RepoID: "r-held2"}},
		Slot: ref2, Runtime: proto.RuntimeNative, Origin: "originnode",
	})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a start while the earlier lock stays held: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, fileStatus)); err != nil {
		t.Fatalf("the earlier attempt's status is gone: %v", err)
	}
}

// holdJobLock takes the job's lock as soon as the ended supervisor has
// exited, and holds it until the test ends or the caller unlocks it.
func holdJobLock(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, fileLock), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return f
		}
		if time.Now().After(end) {
			t.Fatalf("the first attempt's supervisor never let go: %v", err)
		}
	}
}

// An attempt that still runs is never replaced.
func TestStartRefusesAJobThatStillRunsHere(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot("r-dup", map[string]string{"f": "x"}, proto.RuntimeNative)
	ref2 := te.slot("r-dup2", map[string]string{"f": "x"}, proto.RuntimeNative)
	id := newJobID()
	p := te.start(ref, sh("sleep 30"), withID(id))
	_, err := te.m.Start(context.Background(), StartRequest{
		Spec: proto.JobSpec{ID: id, Argv: sh("echo two"), Workspace: proto.Workspace{Root: "/origin/r-dup2", RepoID: "r-dup2"}},
		Slot: ref2, Runtime: proto.RuntimeNative, Origin: "originnode",
	})
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a second start while the first runs: %v", err)
	}
	p.Signal("KILL")
	waitExit(t, p, 15*time.Second)
}
