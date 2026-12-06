package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
)

func rootlessReadingOf(n *testNode, node string) *proto.RootlessEngine {
	for _, ns := range n.daemon().State().Nodes {
		if ns.Info.Name == node {
			return ns.RootlessEngine
		}
	}
	return nil
}

// A machine whose owner opted in reads the class at start, again while the
// reading is "unknown", and then keeps it; the reading is in its own state
// and, over the link, in its peer's. A machine that did not opt in sends
// none and never probes (SPEC §6.15).
func TestRootlessEngineReadingTravelsAndIsReadAgainWhileUnknown(t *testing.T) {
	var calls, other atomic.Int32
	_, a, b := twoNodesWith(t, func(a, b *testNode) {
		b.cfg.Accept.RootlessEngine = true
		b.timing.RootlessRetry = 10 * time.Millisecond
		b.rootlessProbe = func(context.Context) proto.RootlessEngine {
			if calls.Add(1) < 3 {
				return proto.RootlessEngine{State: proto.RootlessUnknown, Why: "the runner image of this kran version is not built yet"}
			}
			return proto.RootlessEngine{State: proto.RootlessOK}
		}
		a.rootlessProbe = func(context.Context) proto.RootlessEngine {
			other.Add(1)
			return proto.RootlessEngine{State: proto.RootlessOK}
		}
	})
	waitFor(t, waitCeiling, "b's reading as a sees it", func() bool { return rootlessReadingOf(a, "b").Offers() })
	waitFor(t, waitCeiling, "b's own reading", func() bool { return rootlessReadingOf(b, "b").Offers() })
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("b probed %d times, want 3 (twice unknown, then ok, then never again)", got)
	}
	if other.Load() != 0 || rootlessReadingOf(a, "a") != nil || rootlessReadingOf(b, "a") != nil {
		t.Fatalf("a did not opt in, yet probed %d times or sent %+v", other.Load(), rootlessReadingOf(b, "a"))
	}
}

// The machine itself refuses a job of the class at admission unless its
// owner opted in, its reading is "ok" and the job is in its container
// runtime: an origin's reading may be older than the machine's.
func TestRootlessEngineRefusedAtAdmission(t *testing.T) {
	needs := []string{proto.NeedRootlessEngine}
	for _, c := range []struct {
		name  string
		optIn bool
		r     *proto.RootlessEngine
		rt    proto.RuntimeKind
		needs []string
		want  string
	}{
		{"no need", false, nil, proto.RuntimeNative, nil, ""},
		{"not opted in", false, nil, proto.RuntimeContainer, needs, "b does not offer --needs rootless-engine (its owner has not opted in: no accept-rootless-engine beside its config.toml)"},
		{"blocked", true, &proto.RootlessEngine{State: proto.RootlessBlocked, Why: "procfs: mount failed"}, proto.RuntimeContainer, needs,
			"b does not offer --needs rootless-engine now: a rootless container engine cannot start in a job there: procfs: mount failed"},
		{"unknown", true, &proto.RootlessEngine{State: proto.RootlessUnknown}, proto.RuntimeContainer, needs,
			"b does not offer --needs rootless-engine now: its rootless-engine reading is not taken yet"},
		{"native", true, &proto.RootlessEngine{State: proto.RootlessOK}, proto.RuntimeNative, needs,
			"--needs rootless-engine runs only in kran's Linux container, and the job was placed in the native runtime of b"},
		{"ok", true, &proto.RootlessEngine{State: proto.RootlessOK}, proto.RuntimeContainer, needs, ""},
	} {
		d := &Daemon{self: "b"}
		d.cfg.Accept.RootlessEngine = c.optIn
		if c.r != nil {
			d.rootless.Store(c.r)
		}
		if got := d.rootlessRefusal(c.needs, c.rt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

// A job of the class that can be placed nowhere is never handed back to
// kran run to run here: it ends as kran's failure (125) with the reason,
// and nothing ran (SPEC §6.15).
func TestUnplaceableRootlessEngineJobDoesNotFallBack(t *testing.T) {
	c := newCluster(t, "a")
	n := c.nodes["a"]
	n.place = func(*proto.Job, map[string]proto.NodeState, map[string]bool) (scheduler.Placement, string, bool) {
		return scheduler.Placement{}, unplaceablePrefix + "no machine the job's flags allow offers --needs rootless-engine", false
	}
	n.start()
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo ran")
	spec.Req.Needs = []string{proto.NeedRootlessEngine}
	res := &cliResult{}
	if err := runCLIInto(ctx, n.sock(), spec, cliOpts{}, res); err != nil || res.exit == nil {
		t.Fatalf("%v %+v", err, res.exit)
	}
	if res.exit.Code != proto.ExitInfra || res.exit.Fallback || !strings.HasPrefix(res.exit.Reason, "no machine the job's flags allow offers --needs rootless-engine; not running it here either") {
		t.Fatalf("exit %+v", res.exit)
	}
	if strings.Contains(res.out(), "ran") {
		t.Fatalf("it ran: %q", res.out())
	}
}

// At a job's start the machine checks the class again from the spec its
// executor runs: the admission and the start must both name it or neither
// (an origin that admitted the job without the need cannot start it with
// it, nor the other way round), and the machine must offer it now.
func TestRootlessEngineCheckedAgainAtTheStart(t *testing.T) {
	needs := []string{proto.NeedRootlessEngine}
	d := &Daemon{self: "b"}
	d.cfg.Accept.RootlessEngine = true
	d.rootless.Store(&proto.RootlessEngine{State: proto.RootlessOK})
	for _, c := range []struct {
		name              string
		admitted, started []string
		rt                proto.RuntimeKind
		want              string
	}{
		{"neither", nil, nil, proto.RuntimeContainer, ""},
		{"both", needs, needs, proto.RuntimeContainer, ""},
		{"started only", nil, needs, proto.RuntimeContainer, "the job's start and its admission on b disagree about --needs rootless-engine (admitted: false, started: true); placed again"},
		{"admitted only", needs, nil, proto.RuntimeContainer, "the job's start and its admission on b disagree about --needs rootless-engine (admitted: true, started: false); placed again"},
		{"both, native", needs, needs, proto.RuntimeNative, "--needs rootless-engine runs only in kran's Linux container, and the job was placed in the native runtime of b"},
	} {
		if got := d.rootlessStartRefusal(c.admitted, c.started, c.rt); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// A reading that went bad between admission and start refuses it too.
	d.rootless.Store(&proto.RootlessEngine{State: proto.RootlessBlocked, Why: "noroot: fail"})
	if got := d.rootlessStartRefusal(needs, needs, proto.RuntimeContainer); !strings.Contains(got, "does not offer --needs rootless-engine now") {
		t.Errorf("blocked since: %q", got)
	}
}

// The opt-in is the file accept-rootless-engine beside config.toml (an
// older kran never reads it); config.toml itself has no key for it.
func TestRootlessOptInIsAFileBesideTheConfig(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"pc\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nc, err := loadNodeConfig(dir)
	if err != nil || nc.Accept.RootlessEngine {
		t.Fatalf("without the file: %v %v", nc.Accept.RootlessEngine, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "accept-rootless-engine"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if nc, err = loadNodeConfig(dir); err != nil || !nc.Accept.RootlessEngine {
		t.Fatalf("with the file: %v %v", nc.Accept.RootlessEngine, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[accept]\nrootless_engine = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadNodeConfig(dir); err == nil {
		t.Fatal("config.toml took a rootless_engine key")
	}
}
