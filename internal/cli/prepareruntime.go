package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/execenv"
	"github.com/hafencity-dev/kran/internal/link"
	"github.com/hafencity-dev/kran/internal/paths"
)

// prepareRuntimeCommand is `kran internal prepare-runtime [--find V | --build]`
// (SPEC §6.8): this kran finds or builds the runner image of its own
// version on this node, as its daemon would at its start, without a daemon
// and without touching one that runs. An upgrade runs it from the new
// version's binary before it switches the node; it can be run by hand for
// the same purpose; --build then builds the image also on a node that
// never ran a container job (which the upgrade leaves to the first one).
// It prints one JSON object (execenv.PrepareResult) and exits 1 when the
// runtime could not be prepared.
func (a *App) prepareRuntimeCommand() *cobra.Command {
	var find string
	var build bool
	cmd := &cobra.Command{
		Use:    "prepare-runtime",
		Short:  "Find or build this version's runner image on this node (no daemon is touched)",
		Hidden: true,
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if find != "" && build {
				return &ExitError{Code: 2, Msg: "--find and --build do not go together: --find only looks"}
			}
			if find != "" {
				if err := link.ValidVersion(find); err != nil {
					return &ExitError{Code: 2, Msg: err.Error()}
				}
			}
			res, err := execenv.PrepareRuntime(cmd.Context(), a.prepareOptions(), find, build)
			if jerr := json.NewEncoder(a.Out).Encode(res); jerr != nil && err == nil {
				err = jerr
			}
			if err != nil {
				return &ExitError{Code: 1, Msg: err.Error()}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&find, "find", "", "only say whether the runner image of this other kran version is here")
	cmd.Flags().BoolVar(&build, "build", false, "build the image also when no runner image of any version is here (no lazy answer)")
	return cmd
}

var prepareNamespaceRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// prepareOptions describes this node to the prepare step the way its
// daemon is described: state dir, node name, the container setting and
// KRAN_NAMESPACE.
func (a *App) prepareOptions() execenv.Options {
	o := execenv.Options{
		StateDir:    paths.StateDir(),
		LinuxBinary: execenv.LinuxRuntimePath(),
		Logf:        func(format string, args ...any) { fmt.Fprintf(a.Err, "kran: "+format+"\n", args...) },
	}
	if cfg, err := config.Load(""); err == nil {
		o.NodeName, o.Container = cfg.Name, cfg.Runtime.Container.Enabled
	}
	if ns := os.Getenv("KRAN_NAMESPACE"); prepareNamespaceRe.MatchString(ns) {
		o.Namespace = ns
	}
	return o
}

// askPrepare runs bin's own prepare step and returns its answer; ok is
// false when bin gave none (a kran older than the step, or one that does
// not run). What it says on stderr (the build's progress) is passed on.
func askPrepare(ctx context.Context, bin string, stderr io.Writer, extra ...string) (link.PrepareAnswer, bool) {
	cmd := exec.CommandContext(ctx, bin, append([]string{"internal", "prepare-runtime"}, extra...)...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, stderr
	_ = cmd.Run() // a failed prepare says so in its answer
	return link.ParsePrepare(out.Bytes())
}

// prepareRuntimeHere prepares this node's Linux runtime for target before
// a local upgrade switches to it: target's own binary (bin) prepares; a
// target older than the step is switched to only when its runner image is
// here (this kran looks), or with --force.
func (a *App) prepareRuntimeHere(ctx context.Context, bin, target string, force bool) (string, error) {
	fmt.Fprintf(a.Out, "Preparing the Linux runtime of kran %s here (its runner image is found or built; the running daemon is not touched)...\n", target)
	var own, found *link.PrepareAnswer
	if ans, ok := askPrepare(ctx, bin, a.Err); ok {
		own = &ans
	} else {
		res, _ := execenv.PrepareRuntime(ctx, a.prepareOptions(), target, false)
		found = &link.PrepareAnswer{State: res.State, Version: res.Version, Image: res.Image, Detail: res.Detail, Error: res.Error}
	}
	return link.PrepareVerdict("this machine", target, own, found, force)
}
