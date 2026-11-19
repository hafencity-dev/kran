package cli

import (
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestFilterEnvNamesWhatItDrops: the names dropped as secrets are
// returned, sorted, names only; host-specific names are not news.
func TestFilterEnvNamesWhatItDrops(t *testing.T) {
	env := []string{"PATH=/bin", "HOME=/h", "A_TOKEN=t0ps3cret", "SIGNING_KEY_B64=k3y", "GIT_CONFIG_VALUE_0=x",
		"REPO_URL=https://u:hunter2@example.com/x", "PLAIN=1", "FORWARDED_TOKEN=ok"}
	out, dropped := FilterEnvDropped(env, []string{"FORWARDED_TOKEN"})
	if strings.Join(dropped, ",") != "A_TOKEN,GIT_CONFIG_VALUE_0,REPO_URL,SIGNING_KEY_B64" {
		t.Fatalf("dropped %v", dropped)
	}
	if out["PLAIN"] != "1" || out["FORWARDED_TOKEN"] != "ok" || out["A_TOKEN"] != "" || out["PATH"] != "" {
		t.Fatalf("env %v", out)
	}
}

// TestEnvDroppedLineOnceAndNamesOnly: a job placed on another machine
// gets one stderr line naming what stayed home, starting with "kran: "
// like every line of kran's own (so a caller counting the job's lines
// can tell it apart), never a value; once per run; -q silences it;
// --json-events carries it as an "env_dropped" event.
func TestEnvDroppedLineOnceAndNamesOnly(t *testing.T) {
	for _, mode := range []string{"plain", "quiet", "json"} {
		t.Run(mode, func(t *testing.T) {
			s := newFakeSession()
			h := newHarness(t, &fakeClient{sessions: []*fakeSession{s}}, "true")
			h.r.envDropped = []string{"A_TOKEN", "SIGNING_KEY_B64"}
			h.r.flags.Quiet = mode == "quiet"
			h.r.flags.JSONEvents = mode == "json"
			go func() {
				s.push(proto.FrameDecision, proto.Decision{JobID: "j", Mode: "remote", Node: "mac"})
				s.push(proto.FrameDecision, proto.Decision{JobID: "j", Mode: "remote", Node: "mac"})
				s.push(proto.FramePhase, proto.Phase{State: proto.JobRunning})
				s.push(proto.FrameStdout, []byte("out\n"))
				s.push(proto.FrameExit, proto.Exit{JobID: "j", Code: 0, State: proto.JobSucceeded})
			}()
			if code := h.run(t); code != 0 {
				t.Fatal(code, h.stderr.String())
			}
			errs := h.stderr.String()
			want := "kran: not forwarded to mac, names that look like secrets: A_TOKEN, SIGNING_KEY_B64 (forward one with --env NAME)"
			switch mode {
			case "plain":
				if strings.Count(errs, want) != 1 {
					t.Fatalf("stderr:\n%s", errs)
				}
				for _, l := range strings.Split(strings.TrimSpace(errs), "\n") {
					if !strings.HasPrefix(l, "kran: ") {
						t.Fatalf("a line of kran's own without the prefix: %q", l)
					}
				}
			case "quiet":
				if strings.Contains(errs, "not forwarded") {
					t.Fatalf("-q: %s", errs)
				}
			case "json":
				if strings.Count(errs, `{"kran":"env_dropped","names":["A_TOKEN","SIGNING_KEY_B64"],"node":"mac"}`) != 1 {
					t.Fatalf("json events:\n%s", errs)
				}
			}
			if strings.Contains(errs, "t0ps3cret") {
				t.Fatal("a value leaked")
			}
		})
	}
}
