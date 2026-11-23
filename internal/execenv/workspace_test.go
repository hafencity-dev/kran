package execenv

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A container job writes its workspace and opens the Docker socket it is
// given, in the layout this node's Docker gets by itself (host slots on
// rootful Linux, the volume on rootless Linux and macOS). On rootless
// Docker with host slots it could do neither (2026-11-23).
func TestContainerJobWritesItsWorkspaceAndUsesDocker(t *testing.T) {
	te := newContainerEnv(t, false)
	ref, err := te.m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer)
	if err != nil {
		t.Fatal(err)
	}
	te.commit(ref, testRepo, map[string]string{"sub/f.txt": "x\n"})
	p := te.startCtr(ref, sh(`: > made-by-the-job && rm made-by-the-job && echo wrote; if [ -r /run/docker.sock ] && [ -w /run/docker.sock ]; then echo docker-ok; else ls -lnL /run/docker.sock; id; fi`))
	exit := waitExit(t, p, 120*time.Second)
	out, errOut := output(t, p)
	if exit.State != proto.JobSucceeded || !strings.Contains(out, "wrote") || !strings.Contains(out, "docker-ok") {
		t.Fatalf("exit %+v\nstdout: %s\nstderr: %s", exit, out, errOut)
	}
}
