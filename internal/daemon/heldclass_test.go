package daemon

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job of the node's held class (accept.hold) that runs or waits on the
// node is what keeps a pause for the caches from starting (SPEC §6.2); a
// job outside the class, an ended one and a node with no hold are not.
func TestHeldClassBusy(t *testing.T) {
	d := &Daemon{cfg: NodeConfig{}}
	d.cfg.Accept.Rule.Hold = &proto.AcceptHold{CPUs: 2, Mem: 1 << 30, For: []string{"lkland=gate"}}
	ts := &targetSide{d: d, jobs: map[string]*tjob{}}
	if ts.heldClassBusy() {
		t.Fatal("no job here")
	}
	ts.jobs["o"] = &tjob{ID: "o", Labels: map[string]string{"lkland": "other"}}
	if ts.heldClassBusy() {
		t.Fatal("a job outside the class")
	}
	ts.jobs["g"] = &tjob{ID: "g", Labels: map[string]string{"lkland": "gate"}, ended: true}
	if ts.heldClassBusy() {
		t.Fatal("an ended job of the class")
	}
	ts.jobs["g"].ended = false
	if !ts.heldClassBusy() {
		t.Fatal("a job of the class waits or runs here")
	}
	if !d.inHeldClass(proto.AcceptJob{Labels: map[string]string{"lkland": "gate"}}) || d.inHeldClass(proto.AcceptJob{}) {
		t.Fatal("inHeldClass")
	}
	d.cfg.Accept.Rule.Hold = nil
	if ts.heldClassBusy() || d.inHeldClass(proto.AcceptJob{Labels: map[string]string{"lkland": "gate"}}) {
		t.Fatal("a node with no hold has no held class")
	}
}
