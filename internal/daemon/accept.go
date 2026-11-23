package daemon

import (
	"fmt"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

// What this machine takes from other machines (SPEC §6.11).

// withHoldFree sets what a job outside a node's hold may use (SPEC
// §6.12): its free room without what is still held, the hold less what
// the class's jobs booked there (hold_in_use).
func withHoldFree(ns *proto.NodeState) {
	if ns.AcceptRule == nil || ns.AcceptRule.Hold == nil {
		ns.FreeOutsideHold = nil
		return
	}
	h := ns.AcceptRule.Hold
	held := proto.Resources{CPUs: h.CPUs, Mem: h.Mem}
	if u := ns.HoldInUse; u != nil {
		held = proto.Resources{CPUs: max(0, h.CPUs-u.CPUs), Mem: max(0, h.Mem-u.Mem)}
	}
	ns.FreeOutsideHold = &proto.Resources{CPUs: max(0, ns.Free.CPUs-held.CPUs), Mem: max(0, ns.Free.Mem-held.Mem)}
}

// holdInUse is what this scheduler counts of the class's bookings on a
// node with a hold (nil: no hold there).
func holdInUse(snap scheduler.Snapshot, node string) *proto.Resources {
	if u, ok := snap.HoldInUse[node]; ok {
		return &u
	}
	return nil
}

// acceptRule is this node's accept rule for status (nil: takes everything).
func (d *Daemon) acceptRule() *proto.AcceptRule {
	if d.cfg.Accept.Rule.Empty() && len(d.cfg.Accept.Rule.EnvAllow) == 0 {
		return nil
	}
	r := d.cfg.Accept.Rule
	return &r
}

// refusesGuest returns why this node does not take a job of origin (SPEC
// §6.11), "" when it does. facts: the origin said the job's labels and
// pin; without them a rule that needs them cannot judge, and refuses.
func (d *Daemon) refusesGuest(origin string, facts bool, j proto.AcceptJob) string {
	r := d.acceptRule()
	if r.Empty() {
		return ""
	}
	if !facts && r.NeedsJobFacts() {
		return fmt.Sprintf("%s takes only some jobs (its accept rule: %s) and cannot tell whether this is one: %s runs an older kran that does not say; upgrade it", d.self, r.Summary(), origin)
	}
	return r.Refuses(d.self, j)
}
