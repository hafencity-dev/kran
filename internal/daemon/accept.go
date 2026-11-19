package daemon

import (
	"fmt"

	"github.com/hafencity-dev/kran/internal/proto"
)

// What this machine takes from other machines (SPEC §6.11).

// acceptRule is this node's accept rule for status (nil: takes everything).
func (d *Daemon) acceptRule() *proto.AcceptRule {
	if d.cfg.Accept.Rule.Empty() {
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
