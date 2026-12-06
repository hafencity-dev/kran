package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran run --needs is repeatable, lands in the job's requirements once per
// value, and refuses a value kran does not know (SPEC §6.1).
func TestRunParsesNeeds(t *testing.T) {
	a, _, _ := testApp(nil)
	a.Env = os.Environ
	cmd := a.runCommand()
	cmd.SetArgs([]string{"--needs", "loopback-refusal", "--needs=loopback-refusal", "go", "test", "--needs", "x"})
	var args []string
	cmd.RunE = func(c *cobra.Command, a []string) error { args = a; return nil }
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	needs, err := cmd.Flags().GetStringArray("needs")
	if err != nil || !reflect.DeepEqual(needs, []string{"loopback-refusal", "loopback-refusal"}) {
		t.Fatalf("--needs %v %v", needs, err)
	}
	if strings.Join(args, " ") != "go test --needs x" {
		t.Fatalf("the command's own flags: %v", args)
	}

	in := testInput("go", "test", "./...")
	in.Flags.Needs = needs
	spec, err := BuildSpec(context.Background(), in)
	if err != nil || !reflect.DeepEqual(spec.Req.Needs, []string{proto.NeedLoopbackRefusal}) || !spec.Req.NeedsLoopbackRefusal() {
		t.Fatalf("needs %v %v", spec.Req.Needs, err)
	}

	// Without the flag the job's JSON is what an older kran sent.
	plain, _ := BuildSpec(context.Background(), testInput("go", "test", "./..."))
	if b, _ := json.Marshal(plain.Req); strings.Contains(string(b), "needs") || plain.Req.NeedsLoopbackRefusal() {
		t.Fatalf("requirements without --needs: %s", b)
	}

	in.Flags.Needs = []string{"loopback"}
	_, err = BuildSpec(context.Background(), in)
	var ue *UsageError
	if !errors.As(err, &ue) || ue.Msg != `--needs "loopback": kran knows loopback-refusal, rootless-engine` {
		t.Fatalf("an unknown need: %v", err)
	}
}

func readingOf(state string) func(context.Context) proto.LoopbackRefusal {
	return func(context.Context) proto.LoopbackRefusal {
		if state == "" {
			return proto.LoopbackRefusal{}
		}
		return proto.LoopbackRefusal{State: state, WSL: true, IPv6: proto.LoopbackReading{State: proto.LoopbackOK}}
	}
}

// Run here without the daemon's placement, a job that needs a refusal
// reads this machine first: where closed ports hang it does not run and
// kran says why (exit 125); a machine that refuses, or whose reading is not
// known, runs it as before (SPEC §6.14).
func TestNeedsLoopbackRefusalHereWithoutTheDaemon(t *testing.T) {
	for _, c := range []struct {
		name, state string
		code        int
		said        string
	}{
		{"hangs", proto.LoopbackHangs, 125, "kran: daemon not running; closed 127.0.0.1 ports do not refuse here (a WSL kernel; this is what mirrored networking does): tests that expect a refusal wait about two minutes; ::1 refuses, and --needs loopback-refusal keeps the job off such a machine, so it did not run here either\n"},
		{"refuses", proto.LoopbackOK, 5, "kran: daemon not running — running locally (start it: kran service start)\n"},
		{"unknown", "", 5, "kran: daemon not running — running locally (start it: kran service start)\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, nil, "sh", "-c", "echo ran; exit 5")
			h.r.spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
			h.r.loopback = readingOf(c.state)
			if code := h.run(t); code != c.code {
				t.Fatalf("code %d, want %d; stderr %q", code, c.code, h.stderr.String())
			}
			if h.stderr.String() != c.said {
				t.Fatalf("stderr\n got %q\nwant %q", h.stderr.String(), c.said)
			}
			if ran := strings.Contains(localOut(t, h), "ran"); ran != (c.code == 5) {
				t.Fatalf("ran %t: %q", ran, localOut(t, h))
			}
		})
	}
	// A job without the need never reads the machine.
	h := newHarness(t, nil, "true")
	h.r.loopback = func(context.Context) proto.LoopbackRefusal {
		t.Error("read without --needs")
		return proto.LoopbackRefusal{}
	}
	if code := h.run(t); code != 0 {
		t.Fatal(code)
	}
}

// A daemon that does not list the need's capability would ignore it, so
// kran run does not send it the job: it runs it here under the same rule,
// or, with --no-fallback, not at all. One that lists it gets the job with
// the need.
func TestNeedsGoOnlyToADaemonThatKnowsThem(t *testing.T) {
	const older = "kran: the daemon here runs kran 0.1.12-436, which does not know --needs loopback-refusal — running locally (restart it on the installed kran: kran service restart)\n"
	h := newHarness(t, &fakeClient{version: proto.VersionInfo{Version: "0.1.12-436", Capabilities: []string{proto.CapCancelIfQueued}}}, "sh", "-c", "exit 3")
	h.r.spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
	h.r.loopback = readingOf(proto.LoopbackOK)
	if code := h.run(t); code != 3 || h.cl.runCalls != 0 || h.stderr.String() != older {
		t.Fatalf("code %d, sessions %d, stderr %q", code, h.cl.runCalls, h.stderr.String())
	}

	h = newHarness(t, &fakeClient{version: proto.VersionInfo{Version: "0.1.12-436"}}, "true")
	h.r.spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
	h.r.spec.NoFallback = true
	h.r.loopback = readingOf(proto.LoopbackOK)
	want := "kran: the daemon here runs kran 0.1.12-436, which does not know --needs loopback-refusal; --no-fallback forbids running here (restart it on the installed kran: kran service restart)\n"
	if code := h.run(t); code != 125 || h.stderr.String() != want {
		t.Fatalf("code %d, stderr %q", code, h.stderr.String())
	}

	s := newFakeSession()
	h = newHarness(t, &fakeClient{sessions: []*fakeSession{s}, version: proto.VersionInfo{Capabilities: proto.Capabilities()}}, "true")
	h.r.spec.Req.Needs = []string{proto.NeedLoopbackRefusal}
	h.r.loopback = func(context.Context) proto.LoopbackRefusal {
		t.Error("read here for a job the daemon places")
		return proto.LoopbackRefusal{}
	}
	go func() {
		s.push(proto.FrameDecision, proto.Decision{JobID: "j", Mode: "remote", Node: "gx10"})
		s.push(proto.FramePhase, proto.Phase{State: proto.JobRunning})
		s.push(proto.FrameExit, proto.Exit{JobID: "j", Code: 0, State: proto.JobSucceeded})
	}()
	if code := h.run(t); code != 0 {
		t.Fatal(code, h.stderr.String())
	}
	f, ok := s.find(proto.FrameSubmit)
	var sent proto.JobSpec
	if !ok || json.Unmarshal(f.payload, &sent) != nil || !reflect.DeepEqual(sent.Req.Needs, []string{proto.NeedLoopbackRefusal}) {
		t.Fatalf("submitted %s", f.payload)
	}
}
