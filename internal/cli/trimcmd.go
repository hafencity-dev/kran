package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// trimmer is the part of the daemon client that runs a trim pass (an older
// daemon does not have it: it answers 404).
type trimmer interface {
	Trim(ctx context.Context, node string, req proto.TrimRequest) (proto.TrimResult, error)
}

// trimCommand is `kran trim [--node N] [--dry-run]` (SPEC §6.2).
func (a *App) trimCommand() *cobra.Command {
	var node string
	var dry bool
	cmd := &cobra.Command{
		Use:   "trim [--node NAME] [--dry-run]",
		Short: "Run a machine's trim pass now: idle workspaces, old job output, surplus blobs",
		Long: "Runs the trim pass of this machine, or of a linked one with --node, right now, and says what it\n" +
			"removed and how many bytes that freed. It removes only kran's own state: idle workspaces\n" +
			"(unused for half an hour, none in use), the output spools of finished jobs, then whole job dirs,\n" +
			"oldest first, while finished jobs hold more than runtime.job_spool_budget (default 5 GiB), and the\n" +
			"blobs over runtime.blob_cap (default 20 GiB, 8 GiB on a Mac). As an origin it also removes the\n" +
			"output of final jobs submitted here beyond runtime.origin_spool_budget (default 10 GiB, oldest\n" +
			"first, never one younger than a day) and hash cache files of synced trees unused for 7 days.\n" +
			"It never touches a running job, a\n" +
			"volume, an image or a container. --dry-run shows what would go and removes nothing. Asking a\n" +
			"linked machine follows accept.pause_from, as drain does.",
		Example:           "  kran trim --dry-run\n  kran trim --node devmac",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				t, ok := cl.(trimmer)
				if !ok {
					return &ExitError{Code: 1, Msg: "this kran daemon cannot trim by hand: upgrade kran here"}
				}
				res, err := t.Trim(cmd.Context(), node, proto.TrimRequest{DryRun: dry})
				if err != nil {
					who := "this machine"
					if node != "" {
						who = node
					}
					return &ExitError{Code: 1, Msg: fmt.Sprintf("cannot trim %s: %v", who, err)}
				}
				writeTrim(a.Out, res)
				return nil
			})
		},
	}
	cmd.Flags().StringVarP(&node, "node", "n", "", "trim this linked machine (a name from kran status); default: this machine")
	cmd.Flags().BoolVar(&dry, "dry-run", false, "say what would be removed, remove nothing")
	_ = cmd.RegisterFlagCompletionFunc("node", completeNodes)
	return cmd
}

// writeTrim says what a trim pass did.
func writeTrim(w io.Writer, r proto.TrimResult) {
	verb := "removed"
	if r.DryRun {
		verb = "would remove"
	}
	fmt.Fprintf(w, "%s: %s\n", r.Node, trimSentence(verb, r))
	if r.JobSpoolBound > 0 && (r.SpoolBefore > 0 || r.JobOuts+r.JobDirs > 0) {
		fmt.Fprintf(w, "  finished jobs' dirs: %s before, %s after, budget %s\n", humanBytes(r.SpoolBefore), humanBytes(r.SpoolAfter), humanBytes(r.JobSpoolBound))
	}
	if r.OriginSpoolBudget > 0 && r.OriginSpoolBefore > 0 {
		fmt.Fprintf(w, "  origin spools (the output of final jobs submitted here): %s before, %s after, budget %s\n", humanBytes(r.OriginSpoolBefore), humanBytes(r.OriginSpoolAfter), humanBytes(r.OriginSpoolBudget))
		if r.OriginSpoolYoung > 0 {
			fmt.Fprintf(w, "  note: over the budget by the last day's output (%s), which stays so kran logs of the last day works\n", humanBytes(r.OriginSpoolYoung))
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
	if r.DryRun {
		fmt.Fprintln(w, "  dry run: nothing was removed (idle workspaces are counted, not sized)")
	}
}

func trimSentence(verb string, r proto.TrimResult) string {
	parts := []string{
		fmt.Sprintf("%d idle %s", r.Slots, plural(r.Slots, "workspace", "workspaces")),
		fmt.Sprintf("%d job output %s (%s)", r.JobOuts, plural(r.JobOuts, "spool", "spools"), humanBytes(r.JobOutsFreed)),
		fmt.Sprintf("%d job %s (%s)", r.JobDirs, plural(r.JobDirs, "dir", "dirs"), humanBytes(r.JobDirsFreed)),
		fmt.Sprintf("%d %s (%s)", r.Blobs, plural(r.Blobs, "blob", "blobs"), humanBytes(r.BlobsFreed)),
		fmt.Sprintf("%d origin %s (%s)", r.OriginSpools, plural(r.OriginSpools, "spool", "spools"), humanBytes(r.OriginSpoolsFreed)),
		fmt.Sprintf("%d hash cache %s (%s)", r.HashCacheFiles, plural(r.HashCacheFiles, "file", "files"), humanBytes(r.HashCacheFreed)),
	}
	s := verb + " " + strings.Join(parts, ", ")
	if r.SlotsFreed > 0 {
		s += fmt.Sprintf("; the workspaces held %s", humanBytes(r.SlotsFreed))
	}
	return s + fmt.Sprintf("; %s freed in all", humanBytes(r.Freed()))
}
