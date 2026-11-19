package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/selfexe"
	"github.com/hafencity-dev/kran/internal/version"
)

// Preparing a container runtime ahead of a switch (SPEC §6.8). An upgrade
// puts the new version's binary beside the installed one and has it run
// PrepareRuntime while the old daemon keeps serving: the runner image of
// exactly that version is found or built with that version's own recipe
// and Linux binary. Only then is anything replaced or restarted.

// States of a PrepareResult.
const (
	// PrepareNone: this node has no container runtime (switched off, no
	// engine, an engine kran cannot use): nothing to prepare, nothing to lose.
	PrepareNone = "none"
	// PrepareLazy: the engine holds no runner image of any kran version, so
	// the node never ran a container job: the first one builds the image,
	// as before (a node without container jobs pays nothing).
	PrepareLazy = "lazy"
	// PrepareExists: the image of the version is there.
	PrepareExists = "exists"
	// PrepareBuilt: it was built now.
	PrepareBuilt = "built"
	// PrepareMissing (find only): other runner images are there, this
	// version's is not.
	PrepareMissing = "missing"
	// PrepareFailed: it could not be built; Error says why in one line.
	PrepareFailed = "failed"
)

// PrepareResult is what `kran internal prepare-runtime` prints, one JSON
// object. A kran that prints none cannot prepare ahead (it is older than
// this step).
type PrepareResult struct {
	State   string `json:"state"`
	Version string `json:"version"`          // the kran version the image is for
	Image   string `json:"image,omitempty"`  // its tag
	Detail  string `json:"detail,omitempty"` // why none or lazy; how long a build took
	Error   string `json:"error,omitempty"`  // with PrepareFailed
}

// PrepareRuntime finds or builds the runner image of this kran version on
// this node, as the daemon of this version would at its start, without a
// daemon and without touching one that runs. find, when set, only asks
// whether the image of that other version is there (nothing is built).
// build builds it also on a node that holds no runner image of any version
// (otherwise PrepareLazy): an operator preparing a node ahead by hand.
func PrepareRuntime(ctx context.Context, opts Options, find string, build bool) (PrepareResult, error) {
	m, err := bareManager(ctx, opts)
	if err != nil {
		return PrepareResult{State: PrepareFailed, Version: version.Version, Error: err.Error()}, err
	}
	dk, reason := m.probeDocker(ctx)
	if find != "" {
		return m.findImage(ctx, dk, reason, find), nil
	}
	res, err := m.prepareAhead(ctx, dk, reason, build)
	if err != nil {
		res = PrepareResult{State: PrepareFailed, Version: version.Version, Image: m.imageTag(), Error: err.Error()}
	}
	return res, err
}

// bareManager is a manager that can probe the engine and build the runner
// image, and nothing else: no job table, no slots, no reaper.
func bareManager(ctx context.Context, opts Options) (*manager, error) {
	if opts.StateDir == "" {
		return nil, errors.New("execenv: StateDir is required")
	}
	if opts.Self == "" {
		self, err := selfexe.Path()
		if err != nil {
			return nil, fmt.Errorf("locate the kran binary: %w", err)
		}
		opts.Self = self
	}
	if opts.NodeName == "" {
		h, _ := os.Hostname()
		opts.NodeName = strings.ToLower(strings.Split(h, ".")[0])
	}
	if opts.Namespace == "" {
		opts.Namespace = "kran"
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	if err := os.MkdirAll(opts.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("state directory: %w", err)
	}
	m := &manager{opts: opts, tun: defaultTunables(), l: layout{state: opts.StateDir}, ns: opts.Namespace,
		logf: opts.Logf, now: time.Now, jobs: map[string]*jobState{}}
	// The engine is found on the login shell's PATH, as the daemon finds it.
	ectx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m.env = captureHostEnv(ectx)
	return m, nil
}

// prepareAhead is PrepareRuntime on a probed engine (dk nil: none, for
// reason).
func (m *manager) prepareAhead(ctx context.Context, dk *dockerEnv, reason string, build bool) (PrepareResult, error) {
	res := PrepareResult{Version: version.Version, Image: m.imageTag()}
	if dk == nil {
		res.State, res.Image, res.Detail = PrepareNone, "", reason
		return res, nil
	}
	rt, _ := m.containerRuntime(ctx, dk, "")
	switch {
	case rt.Problem != nil:
		// This node's own defect: with this version its daemon could run
		// no container job (SPEC §6.8, node health).
		return res, fmt.Errorf("%w: %s", ErrRuntimeUnavailable, LinuxRuntimeCause(rt.Problem))
	case !rt.Available:
		res.State, res.Image, res.Detail = PrepareNone, "", rt.Reason
		return res, nil
	}
	if m.imageExists(ctx, dk) {
		// About to be switched to: the reaper of the daemon that still
		// runs keeps it (it is the image this node used last).
		m.noteImageUse(m.imageTag(), nil)
		res.State = PrepareExists
		return res, nil
	}
	if !build && !m.runnerImagesThere(ctx, dk) {
		res.State, res.Detail = PrepareLazy, "no runner image of any kran version is here: the first container job builds it"
		return res, nil
	}
	bctx, cancel := context.WithTimeout(ctx, imageBuildTimeout)
	defer cancel()
	start := m.now()
	if err := m.buildImageLocked(bctx, dk); err != nil {
		return res, err
	}
	res.State, res.Detail = PrepareBuilt, "built in "+m.now().Sub(start).Round(time.Second).String()
	return res, nil
}

// findImage reports whether the runner image of another kran version is
// on this node. It builds nothing: that version's recipe is in its own
// binary.
func (m *manager) findImage(ctx context.Context, dk *dockerEnv, reason, ver string) PrepareResult {
	res := PrepareResult{Version: strings.TrimPrefix(ver, "v")}
	if dk == nil {
		res.State, res.Detail = PrepareNone, reason
		return res
	}
	res.Image = runnerTag(m.ns, res.Version)
	ictx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := dk.run(ictx, nil, "image", "inspect", "--format", "{{.Id}}", res.Image); err == nil {
		res.State = PrepareExists
		return res
	}
	if !m.runnerImagesThere(ctx, dk) {
		res.State, res.Detail = PrepareLazy, "no runner image of any kran version is here: the first container job builds it"
		return res
	}
	res.State = PrepareMissing
	return res
}

// runnerTag is the runner image's tag for a kran version in a namespace.
func runnerTag(ns, ver string) string {
	return ns + "-runner:" + strings.NewReplacer("+", "-", "/", "-").Replace(ver)
}
