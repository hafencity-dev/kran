package execenv

import (
	"reflect"
	"testing"
)

// A native target runs a job in its slot, not at the origin's path: the
// leading cd into the origin's workspace goes to the same directory in the
// slot (SPEC §6.3); anything else is left as written.
func TestLeadingCdToSlot(t *testing.T) {
	root, slot := "/home/u/worktrees/lokalaise/fix", "/var/kran/slots/ab/3"
	for shell, want := range map[string]string{
		"cd /home/u/worktrees/lokalaise/fix/product/backend && go test ./...": "cd /var/kran/slots/ab/3/product/backend && go test ./...",
		"cd /home/u/worktrees/lokalaise/fix; make lint":                       "cd /var/kran/slots/ab/3; make lint",
		"cd /home/u/worktrees/lokalaise/fixed && go test":                     "cd /home/u/worktrees/lokalaise/fixed && go test",
		"cd /tmp && go test":                                  "cd /tmp && go test",
		"cd product/web && pnpm test":                         "cd product/web && pnpm test",
		"go test ./... && cd /home/u/worktrees/lokalaise/fix": "go test ./... && cd /home/u/worktrees/lokalaise/fix",
	} {
		got := leadingCdToSlot([]string{"bash", "-c", shell}, shell, root, slot)
		if !reflect.DeepEqual(got, []string{"bash", "-c", want}) {
			t.Errorf("%q: %q, want %q", shell, got[2], want)
		}
	}
	argv := []string{"go", "test", "./..."}
	if got := leadingCdToSlot(argv, "", root, slot); !reflect.DeepEqual(got, argv) {
		t.Errorf("argv job changed: %q", got)
	}
	shell := "cd " + root + " && go test"
	if got := leadingCdToSlot([]string{"bash", "-c", shell}, shell, root, "/var/kran slots/3"); got[2] != shell {
		t.Errorf("a slot path the shell would split: %q", got[2])
	}
}
