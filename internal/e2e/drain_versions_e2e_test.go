//go:build e2e

package e2e

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestE2EDrainAcrossVersions drives `kran drain` / `kran resume` between
// an asker a, a named machine b and an onlooker c (always this version),
// with a and b each this version or an older one (KRAN_E2E_OLD_BIN: a
// kran built before a drain could be forwarded to the machine it names).
// Without KRAN_E2E_OLD_BIN only the new/new case runs.
func TestE2EDrainAcrossVersions(t *testing.T) {
	old := os.Getenv("KRAN_E2E_OLD_BIN")
	cases := []struct {
		name         string
		askOld, bOld bool
	}{
		{"new-asks-new", false, false},
		{"new-asks-old", false, true},
		{"old-asks-new", true, false},
		{"old-asks-old", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if (tc.askOld || tc.bOld) && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			opts := map[string]nodeOpts{}
			if tc.askOld {
				opts["a"] = nodeOpts{Bin: old}
			}
			if tc.bOld {
				opts["b"] = nodeOpts{Bin: old}
			}
			c := newCluster(t, []string{"a", "b", "c"}, opts)
			a, b := c.node("a"), c.node("b")
			view := func(from, name string) proto.NodeState {
				st, err := c.node(from).state()
				if err != nil {
					t.Fatal(err)
				}
				ns, _ := nodeView(st, name)
				return ns
			}
			stays := func(from string, want proto.NodeStatus) {
				t.Helper()
				// b's state is read after the next status rounds: a change
				// would have arrived by then (metrics every second).
				time.Sleep(3 * time.Second)
				if ns := view(from, "b"); ns.Status != want {
					t.Errorf("%s sees b %s (%s), want %s", from, ns.Status, ns.Reason, want)
				}
			}
			r := a.kran(runOpts{}, "drain", "b")
			t.Logf("a: kran drain b: exit %d\n%s%s", r.code, r.stdout, r.stderr)
			switch {
			case !tc.askOld && !tc.bOld:
				// b drains itself; every machine sees it, with who asked.
				if r.code != 0 || !strings.Contains(string(r.stdout), "draining for every machine") {
					t.Fatalf("drain: %s", r)
				}
				ns := c.waitNodeStatus("c", "b", 20*time.Second, proto.NodeDraining)
				if ns.DrainedBy != "a" || !strings.Contains(ns.Reason, "drained from a") {
					t.Errorf("c's view of b: %s (%+v)", ns.Reason, ns.DrainedBy)
				}
				if own := view("b", "b"); own.Status != proto.NodeDraining {
					t.Errorf("b's own state: %s", own.Status)
				}
				r = c.node("c").kran(runOpts{}, "resume", "b")
				t.Logf("c: kran resume b: exit %d\n%s%s", r.code, r.stdout, r.stderr)
				if r.code != 0 || !strings.Contains(string(r.stdout), "takes jobs again, from every machine") {
					t.Fatalf("resume from c: %s", r)
				}
				c.waitNodeStatus("a", "b", 20*time.Second, proto.NodeOnline)
				c.waitNodeStatus("b", "b", 20*time.Second, proto.NodeOnline)
			case !tc.askOld && tc.bOld:
				// The older b cannot be asked: drained here only, exit 1.
				if r.code != 1 || !strings.Contains(string(r.stderr), "does not know this yet") || !strings.Contains(string(r.stderr), "drained here only") {
					t.Fatalf("drain of an older b: %s", r)
				}
				c.waitNodeStatus("a", "b", 20*time.Second, proto.NodeDraining)
				stays("c", proto.NodeOnline)
				stays("b", proto.NodeOnline)
				// b drains itself (its own, older CLI); a resume from a
				// cannot reach it and says so.
				if r := b.kran(runOpts{}, "drain", "b"); r.code != 0 {
					t.Fatalf("b drains itself: %s", r)
				}
				c.waitNodeStatus("c", "b", 20*time.Second, proto.NodeDraining)
				r = a.kran(runOpts{}, "resume", "b")
				t.Logf("a: kran resume b: exit %d\n%s%s", r.code, r.stdout, r.stderr)
				if r.code != 1 || !strings.Contains(string(r.stderr), "still draining itself") {
					t.Fatalf("resume of a self-drained older b must fail: %s", r)
				}
				stays("b", proto.NodeDraining)
			default:
				// An older asker holds the drain on itself only, as before.
				if r.code != 0 {
					t.Fatalf("old drain: %s", r)
				}
				c.waitNodeStatus("a", "b", 20*time.Second, proto.NodeDraining)
				stays("c", proto.NodeOnline)
				stays("b", proto.NodeOnline)
				r = a.kran(runOpts{}, "resume", "b")
				if r.code != 0 {
					t.Fatalf("old resume: %s", r)
				}
				c.waitNodeStatus("a", "b", 20*time.Second, proto.NodeOnline)
				// b drains itself; the older asker's resume still reports
				// success and changes nothing there (its own, unchanged code).
				if r := b.kran(runOpts{}, "drain", "b"); r.code != 0 {
					t.Fatalf("b drains itself: %s", r)
				}
				c.waitNodeStatus("a", "b", 20*time.Second, proto.NodeDraining)
				r = a.kran(runOpts{}, "resume", "b")
				t.Logf("old a: kran resume b (b drained itself): exit %d\n%s%s", r.code, r.stdout, r.stderr)
				stays("b", proto.NodeDraining)
			}
		})
	}
}
