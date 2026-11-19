package link

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/paths"
)

// An upgrade never leaves a node without a runtime it had (SPEC §6.8): the
// new version's binary is put beside the installed one and prepares its
// Linux runtime there while the old daemon keeps serving; only then is the
// binary replaced and the service restarted.

// prepareWorld is a linked peer on kran 1.2.3 (binary and daemon) and a
// verified copy of the target version in this machine's cache.
func prepareWorld(t *testing.T) (w *world, o Options, target, sd, remoteBin string) {
	t.Helper()
	fakeClockReset()
	w = newWorld(t)
	w.start(true)
	if _, err := Link(context.Background(), w.opts); err != nil {
		t.Fatal(err)
	}
	target = "1.2.4-1-gabc1234"
	sd = w.remoteEnv["KRAN_STATE_DIR"]
	newBin := filepath.Join(t.TempDir(), "kran")
	copyFile(t, w.self, newBin)
	f, _ := os.OpenFile(newBin, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("\nbuild " + target)
	f.Close()
	oldSum, _ := fileSHA256(w.self)
	newSum, _ := fileSHA256(newBin)
	os.MkdirAll(sd, 0o700)
	os.WriteFile(filepath.Join(sd, "fake-versions"), []byte(oldSum+" 1.2.3\n"+newSum+" "+target+"\n"), 0o600)
	os.WriteFile(filepath.Join(sd, "daemon-version"), []byte("1.2.3\n"), 0o600)
	goos, goarch := runtime.GOOS, runtime.GOARCH
	bin := paths.BinaryCache(target, goos, goarch)
	os.MkdirAll(filepath.Dir(bin), 0o755)
	copyFile(t, newBin, bin)
	os.WriteFile(filepath.Join(filepath.Dir(filepath.Dir(bin)), SumsFile), []byte(newSum+"  "+goos+"-"+goarch+"/kran\n"), 0o644)
	remoteBin = filepath.Join(w.remoteHome, "bin", "kran")
	o = Options{Version: target, SelfPath: w.self, SelfVersion: "1.2.3", Runner: w.runner, CacheOnly: true, Exact: true}
	return w, o, target, sd, remoteBin
}

func events(sd string) []string {
	b, _ := os.ReadFile(filepath.Join(sd, "events.log"))
	if len(b) == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

func daemonOf(sd string) string {
	b, _ := os.ReadFile(filepath.Join(sd, "daemon-version"))
	return strings.TrimSpace(string(b))
}

const engineLine = "building the runner image failed on cached layers (failed to export image: failed to set parent sha256:d6c0: unknown parent image ID sha256:d6c0) and also without the build cache (lookup registry.invalid: no such host)"

func TestUpgradeRefusedWhenTheRuntimeCannotBePrepared(t *testing.T) {
	_, o, target, sd, remoteBin := prepareWorld(t)
	before, _ := fileSHA256(remoteBin)
	os.WriteFile(filepath.Join(sd, "fake-prepare-fail"), []byte(engineLine+"\n"), 0o600)
	res, err := Upgrade(context.Background(), "devbox", o)
	if err == nil {
		t.Fatalf("the upgrade went through: %+v", res)
	}
	msg := err.Error()
	for _, want := range []string{
		"the Linux runtime of kran " + target + " could not be prepared on devbox",
		"unknown parent image ID", "no such host",
		"nothing was installed on devbox, its binary is still 1.2.3",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the error lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Errorf("the error is not one line: %q", msg)
	}
	// Nothing replaced, nothing restarted: the node keeps what it ran.
	if after, _ := fileSHA256(remoteBin); after != before {
		t.Fatal("the binary was replaced")
	}
	if d := daemonOf(sd); d != "1.2.3" {
		t.Fatalf("the daemon runs %q", d)
	}
	ev := events(sd)
	if len(ev) != 1 || ev[0] != "prepare "+target {
		t.Fatalf("events %q, want only the new version's own prepare", ev)
	}
}

func TestUpgradePreparesTheRuntimeBeforeTheSwitch(t *testing.T) {
	w, o, target, sd, remoteBin := prepareWorld(t)
	os.WriteFile(filepath.Join(sd, "fake-prepare-state"), []byte("built\n"), 0o600)
	res, err := Upgrade(context.Background(), "devbox", o)
	if err != nil || res.Daemon != target || !res.Installed || !res.Restarted {
		t.Fatalf("%+v %v", res, err)
	}
	// The order: the new version prepared its runtime (from beside the
	// installed binary, in the peer's cache), then the service restarted.
	ev := events(sd)
	if len(ev) != 2 || ev[0] != "prepare "+target || !strings.HasPrefix(ev[1], "service restart") {
		t.Fatalf("events %q", ev)
	}
	staged := filepath.Join(w.remoteEnv["KRAN_CACHE_DIR"], "bin", target, runtime.GOOS+"-"+runtime.GOARCH, "kran")
	a, _ := fileSHA256(staged)
	b, _ := fileSHA256(remoteBin)
	if a == "" || a != b {
		t.Fatalf("the binary that prepared (%s) is not the one installed", staged)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "The Linux runtime of kran "+target+" is ready on devbox") {
		t.Errorf("notes %q", notes)
	}

	// Again: nothing to install, nothing to restart, nothing to prepare.
	os.Remove(filepath.Join(sd, "events.log"))
	res, err = Upgrade(context.Background(), "devbox", o)
	if err != nil || res.Installed || res.Restarted {
		t.Fatalf("second run: %+v %v", res, err)
	}
	if ev := events(sd); len(ev) != 0 {
		t.Fatalf("second run did something: %q", ev)
	}
}

// A node without a container runtime is unaffected: its prepare says so,
// and the upgrade is today's.
func TestUpgradeOfANodeWithoutAContainerRuntime(t *testing.T) {
	_, o, target, sd, _ := prepareWorld(t)
	res, err := Upgrade(context.Background(), "devbox", o)
	if err != nil || res.Daemon != target || daemonOf(sd) != target {
		t.Fatalf("%+v %v", res, err)
	}
	if len(res.Notes) != 0 {
		t.Errorf("notes for a node without a container runtime: %q", res.Notes)
	}
}

// The binary is already the version asked for, only the daemon is not:
// the restart waits for the prepare too.
func TestRestartOnlyUpgradeAlsoPreparesFirst(t *testing.T) {
	_, o, target, sd, _ := prepareWorld(t)
	if _, err := Upgrade(context.Background(), "devbox", o); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sd, "daemon-version"), []byte("1.2.3\n"), 0o600) // its daemon still runs the old one
	os.Remove(filepath.Join(sd, "events.log"))
	os.WriteFile(filepath.Join(sd, "fake-prepare-fail"), []byte(engineLine+"\n"), 0o600)
	res, err := Upgrade(context.Background(), "devbox", o)
	if err == nil || !strings.Contains(err.Error(), "could not be prepared on devbox") || !strings.Contains(err.Error(), "its daemon was not restarted") {
		t.Fatalf("%+v %v", res, err)
	}
	if d := daemonOf(sd); d != "1.2.3" {
		t.Fatalf("the daemon was restarted: runs %q", d)
	}
	os.Remove(filepath.Join(sd, "fake-prepare-fail"))
	os.Remove(filepath.Join(sd, "events.log"))
	if res, err = Upgrade(context.Background(), "devbox", o); err != nil || res.Daemon != target {
		t.Fatalf("%+v %v", res, err)
	}
	if ev := events(sd); len(ev) != 2 || !strings.HasPrefix(ev[0], "prepare "+target) || !strings.HasPrefix(ev[1], "service restart") {
		t.Fatalf("events %q", ev)
	}
}

// The way back to a version that is older than this step: it cannot
// prepare itself, so its image must already be on the node (the reaper
// keeps the previous version's). Not there: refused, unless forced.
func TestWayBackToAVersionThatCannotPrepare(t *testing.T) {
	_, o, target, sd, remoteBin := prepareWorld(t)
	before, _ := fileSHA256(remoteBin)
	os.WriteFile(filepath.Join(sd, "fake-prepare-old"), []byte(target+"\n"), 0o600)

	res, err := Upgrade(context.Background(), "devbox", o)
	if err == nil {
		t.Fatalf("switched to a version without its runtime: %+v", res)
	}
	for _, want := range []string{"kran " + target + " cannot prepare its Linux runtime before the switch", "is not on devbox", "--force", "nothing was installed on devbox, its binary is still 1.2.3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q:\n%s", want, err)
		}
	}
	if after, _ := fileSHA256(remoteBin); after != before || daemonOf(sd) != "1.2.3" {
		t.Fatal("something was changed")
	}
	if ev := events(sd); len(ev) != 1 || ev[0] != "prepare 1.2.3 --find "+target {
		t.Fatalf("events %q, want the installed version asked for the image", ev)
	}

	// Its image is there: the switch goes ahead.
	os.WriteFile(filepath.Join(sd, "fake-images"), []byte(target+"\n"), 0o600)
	if res, err = Upgrade(context.Background(), "devbox", o); err != nil || res.Daemon != target {
		t.Fatalf("image there: %+v %v", res, err)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "its runner image is on devbox") {
		t.Errorf("notes %q", notes)
	}
}

func TestWayBackForcedWithoutItsImage(t *testing.T) {
	_, o, target, sd, _ := prepareWorld(t)
	os.WriteFile(filepath.Join(sd, "fake-prepare-old"), []byte(target+"\n"), 0o600)
	o.Force = true
	res, err := Upgrade(context.Background(), "devbox", o)
	if err != nil || res.Daemon != target {
		t.Fatalf("%+v %v", res, err)
	}
	if notes := strings.Join(res.Notes, "\n"); !strings.Contains(notes, "--force") || !strings.Contains(notes, "runs no container job until") {
		t.Errorf("notes %q", notes)
	}
}

func TestPrepareVerdict(t *testing.T) {
	ans := func(state string) *PrepareAnswer {
		return &PrepareAnswer{State: state, Image: "kran-runner:9", Detail: "built in 41s", Error: "boom"}
	}
	for name, c := range map[string]struct {
		own, found *PrepareAnswer
		force      bool
		note, err  string
	}{
		"no container runtime":             {own: ans("none")},
		"never ran container jobs":         {own: ans("lazy")},
		"image there":                      {own: ans("exists"), note: "its runner image is there"},
		"image built":                      {own: ans("built"), note: "built in 41s"},
		"build failed":                     {own: ans("failed"), err: "could not be prepared on n1, so n1 was left as it is"},
		"an answer kran does not know":     {own: ans("sideways"), err: "unknown answer"},
		"old target, image there":          {found: ans("exists"), note: "its runner image is on n1"},
		"old target, no container runtime": {found: ans("none")},
		"old target, image missing":        {found: ans("missing"), err: "kran-runner:9 is not on n1"},
		"old target, missing, forced":      {found: ans("missing"), force: true, note: "--force"},
		"nobody can tell":                  {note: "neither"},
		"old target, the look failed":      {found: ans("failed"), note: "neither"},
	} {
		note, err := PrepareVerdict("n1", "9", c.own, c.found, c.force)
		if (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: err %v, want %q", name, err, c.err)
		}
		if (note == "") != (c.note == "") || !strings.Contains(note, c.note) {
			t.Errorf("%s: note %q, want %q", name, note, c.note)
		}
	}
	// What a kran prints: the last JSON line of its output; anything else
	// is no answer.
	if a, ok := ParsePrepare([]byte("banner\n{\"state\":\"built\",\"version\":\"9\"}\n")); !ok || a.State != "built" {
		t.Errorf("parse: %+v %v", a, ok)
	}
	for _, out := range []string{"", "Error: unknown command\n", "{}\n", "{\"version\":\"9\"}\n"} {
		if _, ok := ParsePrepare([]byte(out)); ok {
			t.Errorf("%q taken as an answer", out)
		}
	}
}
