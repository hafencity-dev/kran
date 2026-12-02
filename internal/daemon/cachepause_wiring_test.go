package daemon

import (
	"sync/atomic"
	"testing"
	"time"
)

// A job of the node's held class passes a pause for the node's caches
// (SPEC §6.2): the target marks its slot request by the job's labels, and
// the node, which refuses the others during the pause, gives it its slot.
// Without the mark the job would wait for the pause like any other.
func TestAHeldClassJobPassesAPauseAtTheNode(t *testing.T) {
	_, a, b := acceptCluster(t, heldRule, true)
	b.exec.mu.Lock()
	b.exec.cachePause = testPauseWords
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), labelled(shSpec(ws, "echo class")), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node != "b" || res.out() != "class\n" {
		t.Fatalf("a job of the held class during a pause: %v %+v", err, res)
	}
	b.exec.mu.Lock()
	held := append([]bool(nil), b.exec.acquireHeld...)
	b.exec.mu.Unlock()
	if len(held) == 0 || !held[len(held)-1] {
		t.Fatalf("the slot request of a held-class job was not marked: %v", held)
	}
}

// The executor the daemon starts is told, by the daemon, whether a job of
// the node's held class runs or waits here: that is what keeps a pause for
// the caches from starting (SPEC §6.2). Built as Run builds it.
func TestTheExecutorIsToldWhenAHeldClassJobIsHere(t *testing.T) {
	cfg := NodeConfig{Name: "b"}
	cfg.Accept.Rule = heldRule
	var dref atomic.Pointer[Daemon]
	opts := execOptions(cfg, Dirs{State: t.TempDir()}, "", "kran-test", t.Logf, nil, &dref)
	if opts.HeldClassBusy == nil {
		t.Fatal("no hook")
	}
	if opts.HeldClassBusy() {
		t.Fatal("busy before the daemon exists")
	}
	d := &Daemon{cfg: cfg}
	d.target = &targetSide{d: d, jobs: map[string]*tjob{}}
	dref.Store(d)
	if opts.HeldClassBusy() {
		t.Fatal("busy with no job")
	}
	d.target.jobs["o"] = &tjob{ID: "o", Labels: map[string]string{"class": "other"}}
	if opts.HeldClassBusy() {
		t.Fatal("busy for a job outside the class")
	}
	d.target.jobs["g"] = &tjob{ID: "g", Labels: map[string]string{"class": "ci"}}
	if !opts.HeldClassBusy() {
		t.Fatal("a job of the class waits here and the executor is not told")
	}
}
