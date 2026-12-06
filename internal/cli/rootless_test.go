package cli

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// --needs rootless-engine lands in the job's requirements and implies
// --no-docker, also against a .kran.toml that gives the job Docker; with
// --local it is a usage error, as the job would run here as the caller's
// process (SPEC §6.15).
func TestNeedsRootlessEngineSpec(t *testing.T) {
	in := testInput("podman", "run", "--rm", "alpine", "true")
	in.Flags.Needs = []string{"rootless-engine"}
	yes := true
	in.Project = func(root string) (*workspace.ProjectConfig, error) {
		return &workspace.ProjectConfig{Docker: &yes}, nil
	}
	spec, err := BuildSpec(context.Background(), in)
	if err != nil || !reflect.DeepEqual(spec.Req.Needs, []string{proto.NeedRootlessEngine}) || !spec.Req.NoDocker {
		t.Fatalf("needs %v no-docker %t err %v", spec.Req.Needs, spec.Req.NoDocker, err)
	}
	// Without the need, the same tree's job keeps Docker: the test bites.
	in.Flags.Needs = nil
	if plain, err := BuildSpec(context.Background(), in); err != nil || plain.Req.NoDocker {
		t.Fatalf("without the need: no-docker %t err %v", plain.Req.NoDocker, err)
	}

	in.Flags.Needs = []string{"rootless-engine"}
	in.Flags.Local = true
	_, err = BuildSpec(context.Background(), in)
	var ue *UsageError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "--needs rootless-engine runs the job only in kran's container on another machine") {
		t.Fatalf("--local with the need: %v", err)
	}
}

// A job of the class never runs here without the daemon's placement: no
// daemon, an older daemon that does not list the need, or a daemon that
// hands it back all end with 125 and say why; nothing runs (SPEC §6.15).
func TestNeedsRootlessEngineNeverRunsHere(t *testing.T) {
	h := newHarness(t, nil, "sh", "-c", "echo ran; exit 5")
	h.r.spec.Req.Needs = []string{proto.NeedRootlessEngine}
	if code := h.run(t); code != proto.ExitInfra {
		t.Fatalf("no daemon: code %d; stderr %q", code, h.stderr.String())
	}
	if want := "kran: daemon not running; --needs rootless-engine runs the job only in kran's container on a machine that offers it, so it did not run here either\n"; h.stderr.String() != want {
		t.Fatalf("stderr\n got %q\nwant %q", h.stderr.String(), want)
	}
	if strings.Contains(localOut(t, h), "ran") {
		t.Fatal("the job ran here")
	}

	h = newHarness(t, &fakeClient{version: proto.VersionInfo{Version: "0.1.12-443", Capabilities: []string{proto.CapCancelIfQueued, proto.NeedCapability(proto.NeedLoopbackRefusal)}}}, "sh", "-c", "echo ran; exit 5")
	h.r.spec.Req.Needs = []string{proto.NeedRootlessEngine}
	if code := h.run(t); code != proto.ExitInfra || h.cl.runCalls != 0 {
		t.Fatalf("older daemon: code %d, sessions %d, stderr %q", code, h.cl.runCalls, h.stderr.String())
	}
	if want := "kran: the daemon here runs kran 0.1.12-443, which does not know --needs rootless-engine; --needs rootless-engine runs the job only in kran's container on a machine that offers it, so it did not run here either\n"; h.stderr.String() != want {
		t.Fatalf("stderr\n got %q\nwant %q", h.stderr.String(), want)
	}

	// A daemon that gives the job up before it ran anywhere (RunLocally).
	s := newFakeSession()
	h = newHarness(t, &fakeClient{sessions: []*fakeSession{s}, version: proto.VersionInfo{Capabilities: proto.Capabilities()}}, "sh", "-c", "echo ran; exit 5")
	h.r.spec.Req.Needs = []string{proto.NeedRootlessEngine}
	go s.push(proto.FrameError, proto.APIError{Error: "no machine the job's flags allow offers --needs rootless-engine", RunLocally: true})
	if code := h.run(t); code != proto.ExitInfra || strings.Contains(localOut(t, h), "ran") {
		t.Fatalf("handed back: code %d; stderr %q", code, h.stderr.String())
	}
}
