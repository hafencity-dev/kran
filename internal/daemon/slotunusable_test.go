package daemon

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/proto"
)

// A node that took the job's slot out of use (entries of another user it
// could not give back, execenv slotowner.go) answers "busy": the job is
// placed again and runs, and the node is never counted as failing to start
// jobs. On 2026-12-02 the same fault answered as an internal failure; three
// in a row marked the node degraded and the jobs ended "and no other node
// can run it".
func TestUnusableSlotIsBusyAndNeverDegradesTheNode(t *testing.T) {
	_, a, b := twoNodes(t)
	threshold := a.daemon().t.BreakerThreshold
	b.exec.mu.Lock()
	for i := 0; i < threshold+1; i++ {
		b.exec.diffFails = append(b.exec.diffFails,
			fmt.Errorf("slot 0123456789ab/0 holds entries kran may not change (apply: remove .l255-proof/out/parser_branch.json: permission denied); kran has no way to give them back (no root); the slot is taken out of use and another is given: %w", execenv.ErrSlotUnusable))
	}
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo ran")
	spec.Req.Node, spec.Req.Prefer = "b", proto.PreferRemote
	ctx, cancel := testContext(90 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" || res.out() != "ran\n" {
		t.Fatalf("the job: %v %+v", err, res)
	}
	b.exec.mu.Lock()
	left := len(b.exec.diffFails)
	b.exec.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d of the failures were not met", left)
	}
	if ns := viewOf(a, "b"); ns.Status != proto.NodeOnline {
		t.Fatalf("b after %d answers of an unusable slot: %s (%s), want online", threshold+1, ns.Status, ns.Reason)
	}
	p := a.daemon().peers.get("b")
	p.mu.Lock()
	failures, last := p.failures, p.lastFailure
	p.mu.Unlock()
	if failures != 0 || last != "" {
		t.Fatalf("b was counted %d failed starts (last %q)", failures, last)
	}
}

// When the node gave the job another slot while diffing, the job goes on
// with the new one: its start and its release use it, not the slot it was
// first given.
func TestSlotGivenByDiffIsTheJobsSlot(t *testing.T) {
	_, a, b := twoNodes(t)
	swapped := proto.SlotRef{Node: "b", Index: 3, Path: filepath.Join(t.TempDir(), "swapped")}
	b.exec.mu.Lock()
	b.exec.diffSwap = &swapped
	b.exec.mu.Unlock()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	spec := shSpec(ws, "echo ran")
	spec.Req.Node, spec.Req.Prefer = "b", proto.PreferRemote
	ctx, cancel := testContext(60 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res == nil || res.exit == nil || res.exit.Code != 0 || res.exit.Node != "b" {
		t.Fatalf("the job: %v %+v", err, res)
	}
	b.exec.mu.Lock()
	got := b.exec.startSlot
	b.exec.mu.Unlock()
	if got.Index != 3 || got.Path != swapped.Path {
		t.Fatalf("the job started in slot %+v, want the one Diff gave it (%+v)", got, swapped)
	}
}

// A job whose reservation ended while its slot.diff gave it another slot
// leaves nobody to release that slot: adopting it releases it at once; a job
// still reserved keeps it.
func TestAdoptSlotReleasesTheNewSlotOfAnEndedReservation(t *testing.T) {
	ex := &fakeExec{slots: map[string]bool{}}
	ts := &targetSide{d: &Daemon{deps: Deps{Exec: ex}}, jobs: map[string]*tjob{}}
	old := proto.SlotRef{Index: 0}
	j := &tjob{ID: "j1", Slot: &old}
	ts.jobs["j1"] = j
	next := proto.SlotRef{RepoID: "r", Index: 1}
	ex.slots["r/1"] = true
	if !ts.adoptSlot(j, next) || j.Slot.Index != 1 {
		t.Fatalf("a reserved job did not take the slot: %+v", j.Slot)
	}
	if _, _, rel := ex.counts(); rel != 0 {
		t.Fatalf("%d releases for a job that holds the slot", rel)
	}
	delete(ts.jobs, "j1") // the reservation ended meanwhile
	other := proto.SlotRef{RepoID: "r", Index: 2}
	if ts.adoptSlot(j, other) {
		t.Fatal("a job without a reservation adopted a slot")
	}
	if _, _, rel := ex.counts(); rel != 1 {
		t.Fatalf("%d releases, want the new slot released at once", rel)
	}
}
