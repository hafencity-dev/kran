package execenv

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A Linux node whose Docker cannot be reached lists its container runtime
// as unavailable with the reason once it has used it before (it built or ran
// a runner image): before, the runtime was left out, the node looked fine,
// no wait reason named it, and the node's info was refreshed every 10
// minutes instead of every 30 s while a runtime is unavailable (mariuspc,
// 2026-11-23: Docker came up a second after kran's daemon; no container job
// for ten minutes). A node that never used it lists nothing, as before.
func TestUnreachableDockerIsListedOnANodeThatUsedIt(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("on macOS the container runtime is always listed")
	}
	container := func(te *testEnv) *proto.Runtime {
		te.m.Refresh(context.Background())
		for _, r := range te.m.Runtimes(context.Background()) {
			if r.Kind == proto.RuntimeContainer {
				r := r
				return &r
			}
		}
		return nil
	}
	fresh := newTestEnv(t, func(_ *Options, tun *tunables) { tun.probeDocker = false })
	if r := container(fresh); r != nil {
		t.Fatalf("a node that never used containers lists a container runtime: %+v", r)
	}
	used := newTestEnv(t, func(_ *Options, tun *tunables) { tun.probeDocker = false })
	if err := os.WriteFile(filepath.Join(used.m.l.state, imageUsesFile), []byte(`{"kran-runner:0.1.12-176-g9001b56":"2026-11-23T13:40:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := container(used)
	if r == nil || r.Available || r.Reason == "" {
		t.Fatalf("a node that used containers, its Docker unreachable: %+v", r)
	}
}
