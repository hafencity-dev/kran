package link

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/hafencity-dev/kran/internal/proto"
)

// KnowsRootless reads a kran binary's `kran internal capabilities` (its
// output and error): whether that version places and runs the --needs
// rootless-engine class (SPEC §6.15). A version older than the command
// fails it, and does not.
func KnowsRootless(out []byte, err error) bool {
	if err != nil {
		return false
	}
	var caps []string
	if json.Unmarshal(out, &caps) != nil {
		return false
	}
	return slices.Contains(caps, proto.NeedCapability(proto.NeedRootlessEngine))
}

// RootlessRollbackError is why `kran upgrade` does not install a version
// that does not know the class on a machine whose owner opted in to it:
// the machine would stop offering it without a word. file is the opt-in
// file to remove first.
func RootlessRollbackError(machine, version, file string) error {
	return fmt.Errorf("%s offers --needs rootless-engine (%s is there), and kran %s does not know it; nothing was changed. Remove that file on %s first (`kran service restart` there then stops offering the class), then upgrade again", machine, file, version, machine)
}
