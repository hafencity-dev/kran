package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/link"
)

// The local upgrade prepares this node's Linux runtime for the new version
// before it holds jobs, replaces the binary or restarts the daemon
// (SPEC §6.8): a failure changes nothing here.
func TestLocalUpgradePreparesTheRuntimeFirst(t *testing.T) {
	var log []string
	u, out, _ := newTestUpgrader("0.4.0", &log)
	u.Prepare = func(context.Context, bool) (func(), error) {
		log = append(log, "hold")
		return func() {}, nil
	}
	u.PrepareRuntime = func(_ context.Context, bin, target string, force bool) (string, error) {
		log = append(log, "prepare-runtime:"+bin+":"+target)
		return "The Linux runtime of kran " + target + " is ready on this machine (runner image built in 41s).", nil
	}
	if err := u.run(context.Background(), upgradeFlags{Version: "0.5.0", Local: true}); err != nil {
		t.Fatal(err)
	}
	// The new version's own binary (from the cache, beside the installed
	// one) prepares; then today's sequence.
	if want := "fetch:0.5.0 prepare-runtime:/cache/kran:0.5.0 hold install:/cache/kran->/bin/kran restart"; strings.Join(log, " ") != want {
		t.Fatalf("order:\n got %v\nwant %s", log, want)
	}
	if !strings.Contains(out.String(), "is ready on this machine (runner image built in 41s)") {
		t.Errorf("out %q", out.String())
	}
}

func TestLocalUpgradeRefusedWhenTheRuntimeCannotBePrepared(t *testing.T) {
	var log []string
	u, _, _ := newTestUpgrader("0.4.0", &log)
	u.DaemonVersion = func(context.Context) string { return "0.4.0" }
	u.Prepare = func(context.Context, bool) (func(), error) {
		log = append(log, "hold")
		return func() {}, nil
	}
	u.PrepareRuntime = func(_ context.Context, bin, target string, force bool) (string, error) {
		log = append(log, "prepare-runtime")
		return "", errors.New("the Linux runtime of kran 0.5.0 could not be prepared on this machine, so this machine was left as it is: building the runner image failed (unknown parent image ID)")
	}
	err := u.run(context.Background(), upgradeFlags{Version: "0.5.0"})
	if err == nil {
		t.Fatal("the upgrade went through")
	}
	for _, want := range []string{"could not be prepared on this machine", "unknown parent image ID", "Nothing was changed: this machine still runs kran 0.4.0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error lacks %q: %v", want, err)
		}
	}
	// No job held, nothing installed, nothing restarted, and no linked
	// machine moved ahead of this one.
	if got := strings.Join(log, " "); got != "fetch:0.5.0 prepare-runtime" {
		t.Fatalf("steps after a failed prepare: %v", log)
	}
}

// The binary is already the version (put in place by hand), only the
// daemon is not: the restart is prepared with the installed binary.
func TestRestartOfABinaryPutInPlacePreparesFirst(t *testing.T) {
	var log []string
	u, _, _ := newTestUpgrader("0.5.0", &log)
	u.DaemonVersion = func(context.Context) string { return "0.4.0" }
	u.PrepareRuntime = func(_ context.Context, bin, target string, force bool) (string, error) {
		log = append(log, "prepare-runtime:"+bin)
		return "", nil
	}
	if err := u.run(context.Background(), upgradeFlags{Version: "0.5.0", Local: true}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(log, " "); got != "prepare-runtime:/bin/kran restart" {
		t.Fatalf("steps: %v", log)
	}
}

// askPrepare runs a kran's own prepare step and reads its answer; a kran
// that prints none (older than the step) is told apart from one that failed.
func TestAskPrepare(t *testing.T) {
	dir := t.TempDir()
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	var errb bytes.Buffer
	a, ok := askPrepare(context.Background(), script("new", `[ "$1 $2" = "internal prepare-runtime" ] || exit 9
echo 'kran: building kran-runner:9 (progress)' >&2
echo '{"state":"built","version":"9","image":"kran-runner:9","detail":"built in 41s"}'
`), &errb)
	if !ok || a.State != "built" || a.Detail != "built in 41s" {
		t.Fatalf("%+v %v", a, ok)
	}
	if !strings.Contains(errb.String(), "building kran-runner:9") {
		t.Errorf("the build's progress was not passed on: %q", errb.String())
	}
	a, ok = askPrepare(context.Background(), script("failing", `echo '{"state":"failed","version":"9","error":"no such host"}'; exit 1
`), &errb)
	if !ok || a.State != "failed" || a.Error != "no such host" {
		t.Fatalf("%+v %v", a, ok)
	}
	if _, ok = askPrepare(context.Background(), script("old", `echo 'Error: unknown command "prepare-runtime" for "kran internal"' >&2; exit 1
`), &errb); ok {
		t.Fatal("a kran without the command was taken as an answer")
	}
	if _, ok = askPrepare(context.Background(), filepath.Join(dir, "missing"), &errb); ok {
		t.Fatal("a missing binary was taken as an answer")
	}
	// The verdict of an answer is link's (one rule for this machine and a peer).
	if _, err := link.PrepareVerdict("this machine", "9", &a, nil, false); err == nil {
		t.Fatal("a failed prepare passed")
	}
}

// --find only looks; --build only builds: together they are a usage error
// that touches no engine.
func TestPrepareRuntimeFindAndBuildDoNotGoTogether(t *testing.T) {
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	cmd := a.prepareRuntimeCommand()
	cmd.SetArgs([]string{"--find", "0.1.0", "--build"})
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(context.Background())
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 2 || !strings.Contains(ee.Msg, "--find and --build do not go together") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(out.String(), "{") {
		t.Fatalf("an answer was printed: %q", out.String())
	}
}
