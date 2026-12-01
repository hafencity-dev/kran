package cli

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/workspace"
)

// scanCommand is `kran scan --explain [dir]`: what a scan of a tree costs on
// this machine, for finding out why a job's scan is slow. It asks no daemon,
// places nothing and writes no hash cache.
func (a *App) scanCommand() *cobra.Command {
	var explain bool
	cmd := &cobra.Command{
		Use:    "scan --explain [dir]",
		Short:  "Time the steps of a workspace scan (diagnosis)",
		Hidden: true,
		Args:   cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if !explain {
				return usagef("kran scan only explains: kran scan --explain [dir]")
			}
			dir := ""
			if len(args) > 0 {
				dir = args[0]
			} else {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				dir = cwd
			}
			ws, err := workspace.Detect(c.Context(), dir)
			if err != nil {
				return err
			}
			pc, err := workspace.LoadProjectConfig(ws.Root)
			if err != nil {
				return err
			}
			var include, exclude []string
			if pc != nil {
				include, exclude = pc.Sync.Include, pc.Sync.Exclude
			}
			x, err := workspace.Explain(c.Context(), ws, include, exclude)
			if err != nil {
				return &ExitError{Code: 1, Msg: err.Error()}
			}
			kind := "git"
			if !ws.Git {
				kind = "no git"
			}
			ms := func(d time.Duration) string { return d.Round(time.Millisecond).String() }
			fmt.Fprintf(a.Out, "workspace  %s (%s)\n", ws.Root, kind)
			fmt.Fprintf(a.Out, "list       %s  %d paths\n", ms(x.List), x.Listed)
			fmt.Fprintf(a.Out, "include    %s  %d paths\n", ms(x.Include), x.Included)
			fmt.Fprintf(a.Out, "stat       %s  %d files and %d links in %d directories\n", ms(x.Stat), x.Files, x.Links, x.Dirs)
			fmt.Fprintf(a.Out, "total      %s  before hashing\n", ms(x.List+x.Include+x.Stat))
			return nil
		},
	}
	cmd.Flags().BoolVar(&explain, "explain", false, "print the time and the counts of each step")
	return cmd
}
