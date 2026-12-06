package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// rootlessLoop reads whether a job of the --needs rootless-engine class can
// start a rootless engine here (SPEC §6.15), only where the owner opted in
// (the file accept-rootless-engine beside config.toml): once at start, which a `kran upgrade` is too,
// and again every RootlessRetry while the reading is "unknown" (the runner
// image is still being built, Docker does not answer). "ok" and "blocked"
// stand until the daemon starts again. The reading goes out with the
// node's state; only "ok" offers the need.
func (d *Daemon) rootlessLoop(ctx context.Context) {
	if !d.cfg.Accept.RootlessEngine {
		return
	}
	for {
		r := proto.RootlessEngine{State: proto.RootlessUnknown, Why: "this machine has no executor", At: d.now()}
		if d.deps.RootlessProbe != nil {
			r = d.deps.RootlessProbe(ctx)
		}
		if ctx.Err() != nil {
			return
		}
		d.storeRootless(r)
		d.publishSelf() // the scheduler places by it at once
		if r.State != proto.RootlessUnknown {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(d.t.RootlessRetry):
		}
	}
}

// storeRootless keeps a reading of this machine and logs a change.
func (d *Daemon) storeRootless(r proto.RootlessEngine) {
	old := d.rootless.Swap(&r)
	if old != nil && old.State == r.State && old.Why == r.Why {
		return
	}
	d.logf("--needs rootless-engine here: %s", r.Words())
}

// rootlessStartRefusal is rootlessRefusal at a job's start, from the spec
// the executor runs (started) and what its admission said (admitted): the
// two must both name the class or neither.
func (d *Daemon) rootlessStartRefusal(admitted, started []string, rt proto.RuntimeKind) string {
	a := (proto.Requirements{Needs: admitted}).Has(proto.NeedRootlessEngine)
	s := (proto.Requirements{Needs: started}).Has(proto.NeedRootlessEngine)
	if a != s {
		return fmt.Sprintf("the job's start and its admission on %s disagree about --needs rootless-engine (admitted: %t, started: %t); placed again", d.self, a, s)
	}
	return d.rootlessRefusal(started, rt)
}

// rootlessRefusal says why this machine does not take a job of the class
// that an origin placed here ("" when it does): its owner did not opt in,
// its reading is not "ok", or the job is not placed in its container
// runtime. An origin places by the reading it was sent; this is the check
// of the machine itself, against a reading that changed in between.
func (d *Daemon) rootlessRefusal(needs []string, rt proto.RuntimeKind) string {
	if !(proto.Requirements{Needs: needs}).Has(proto.NeedRootlessEngine) {
		return ""
	}
	r := d.rootless.Load()
	switch {
	case !d.cfg.Accept.RootlessEngine || r == nil:
		return fmt.Sprintf("%s does not offer --needs rootless-engine (its owner has not opted in: no accept-rootless-engine beside its config.toml)", d.self)
	case !r.Offers():
		return fmt.Sprintf("%s does not offer --needs rootless-engine now: %s", d.self, r.Words())
	case rt != proto.RuntimeContainer:
		return fmt.Sprintf("--needs rootless-engine runs only in kran's Linux container, and the job was placed in the %s runtime of %s", rt, d.self)
	}
	return ""
}
