//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestE2EMeshViewOneHop: a links c only, c links b. a's `kran status`
// shows b through c, a drain of b typed on a goes through c, and with c
// an older kran (KRAN_E2E_OLD_BIN) a shows nothing behind it.
func TestE2EMeshViewOneHop(t *testing.T) {
	for _, cOld := range []bool{false, true} {
		name := "c-new"
		if cOld {
			name = "c-old"
		}
		t.Run(name, func(t *testing.T) {
			old := os.Getenv("KRAN_E2E_OLD_BIN")
			if cOld && old == "" {
				t.Skip("KRAN_E2E_OLD_BIN is not set")
			}
			co := nodeOpts{Links: []string{"a", "b"}}
			if cOld {
				co.Bin = old
			}
			c := newCluster(t, []string{"a", "b", "c"}, map[string]nodeOpts{
				"a": {Links: []string{"c"}}, "b": {Links: []string{"c"}}, "c": co,
			})
			a := c.node("a")
			var st proto.State
			ok := poll(30*time.Second, func() bool {
				r := a.kran(runOpts{}, "status", "--json")
				if r.code != 0 || json.Unmarshal(r.stdout, &st) != nil {
					return false
				}
				ns, seen := nodeView(&st, "b")
				return cOld || (seen && ns.Via == "c" && ns.Status == proto.NodeOnline)
			})
			if !ok {
				t.Fatalf("a never saw b through c: %+v", st.Nodes)
			}
			time.Sleep(12 * time.Second) // more rounds of the mesh view (every 5 s)
			r := a.kran(runOpts{}, "status")
			t.Logf("a: kran status:\n%s", r.stdout)
			out := string(r.stdout)
			if !cOld {
				if !strings.Contains(out, "b (through c)") || !strings.Contains(out, "seen through c") || strings.Count(out, "b (through c)") != 1 {
					t.Fatalf("status on a: %s", out)
				}
				r = a.kran(runOpts{}, "drain", "b")
				t.Logf("a: kran drain b: exit %d\n%s%s", r.code, r.stdout, r.stderr)
				if r.code != 0 || !strings.Contains(string(r.stdout), "drained from a through c") {
					t.Fatalf("drain b through c: %s", r)
				}
				ns := c.waitNodeStatus("b", "b", 20*time.Second, proto.NodeDraining)
				if ns.DrainedBy != "a through c" {
					t.Fatalf("b's own state: %+v", ns)
				}
				poll(20*time.Second, func() bool {
					r = a.kran(runOpts{}, "status")
					return strings.Contains(string(r.stdout), "drained from a through c")
				})
				t.Logf("a: kran status after the drain:\n%s", r.stdout)
				r = a.kran(runOpts{}, "resume", "b")
				t.Logf("a: kran resume b: exit %d\n%s%s", r.code, r.stdout, r.stderr)
				if r.code != 0 {
					t.Fatalf("resume b through c: %s", r)
				}
				c.waitNodeStatus("b", "b", 20*time.Second, proto.NodeOnline)
				return
			}
			if strings.Contains(out, "\nb ") || strings.Contains(out, "through c") {
				t.Fatalf("an older c contributed machines: %s", out)
			}
			r = a.kran(runOpts{}, "drain", "b")
			t.Logf("a: kran drain b (c older): exit %d\n%s%s", r.code, r.stdout, r.stderr)
			if r.code == 0 || !strings.Contains(string(r.stderr), "no machine named b") {
				t.Fatalf("drain of b behind an older c: %s", r)
			}
		})
	}
}
