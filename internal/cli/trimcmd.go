package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// trimmer is the part of the daemon client that runs a trim pass (an older
// daemon does not have it: it answers 404).
type trimmer interface {
	Trim(ctx context.Context, node string, req proto.TrimRequest) (proto.TrimResult, error)
}

// leftTrimmer is the part of the daemon client that removes the containers
// jobs left behind (an older daemon answers 404).
type leftTrimmer interface {
	TrimLeft(ctx context.Context, node string, req proto.TrimLeftRequest) (proto.TrimLeftResult, error)
}

// trimCommand is `kran trim [--node N] [--dry-run]` (SPEC §6.2) and `kran
// trim --left-containers [--older-than D]` (SPEC §6.8).
func (a *App) trimCommand() *cobra.Command {
	var node string
	var dry, left bool
	var olderThan time.Duration
	cmd := &cobra.Command{
		Use:   "trim [--node NAME] [--dry-run] [--left-containers [--older-than D]]",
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
			"linked machine follows accept.pause_from, as drain does.\n\n" +
			"--left-containers does something else, and only that: it removes the containers jobs created\n" +
			"through kran's Docker proxy and left behind: the creator ended longer ago than --older-than\n" +
			"(default a day), not kept on purpose (a restart policy unless-stopped, always or on-failure, or the label\n" +
			"kran.keep), not started or exec'd into since, and nothing of a running job attached to it (a\n" +
			"network, a network namespace, a named volume). The engine stops and removes it; its volumes\n" +
			"and images stay. Where the engine cannot stop one, it says why and the way by hand.\n" +
			proto.LeftUnseen,
		Example:           "  kran trim --dry-run\n  kran trim --node devmac\n  kran trim --left-containers --dry-run -n lk-land-01",
		Args:              cobra.NoArgs,
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !left && cmd.Flags().Changed("older-than") {
				return &ExitError{Code: 2, Msg: "--older-than goes with --left-containers"}
			}
			if left && olderThan <= 0 {
				return &ExitError{Code: 2, Msg: "--older-than must be positive"}
			}
			if left {
				return a.withClient(cmd.Context(), func(cl client.Client) error {
					return a.trimLeft(cmd.Context(), cl, node, olderThan, dry)
				})
			}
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
	cmd.Flags().BoolVar(&left, "left-containers", false, "only remove the containers jobs created and left behind (SPEC §6.8)")
	cmd.Flags().DurationVar(&olderThan, "older-than", proto.LeftAfter, "with --left-containers: only those whose creator ended longer ago than this")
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

// trimLeft asks for `kran trim --left-containers` and says what it did.
func (a *App) trimLeft(ctx context.Context, cl client.Client, node string, olderThan time.Duration, dry bool) error {
	who := "this machine"
	if node != "" {
		who = node
	}
	t, ok := cl.(leftTrimmer)
	if !ok {
		return &ExitError{Code: 1, Msg: "this kran daemon cannot remove the containers jobs left: upgrade kran here"}
	}
	res, err := t.TrimLeft(ctx, node, proto.TrimLeftRequest{OlderThanS: int64(olderThan / time.Second), DryRun: dry})
	if err != nil {
		var ae *client.APIError
		if errors.As(err, &ae) && ae.Status == http.StatusNotFound && strings.Contains(ae.Error(), "404") {
			return &ExitError{Code: 1, Msg: "this kran daemon does not know --left-containers yet: upgrade kran here (kran service restart after it); nothing changed"}
		}
		return &ExitError{Code: 1, Msg: fmt.Sprintf("cannot remove the containers jobs left on %s: %v", who, err)}
	}
	writeTrimLeft(a.Out, res)
	if res.Incomplete {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("%s removed nothing: it could not read what its running jobs' containers use; run it again", res.Node)}
	}
	if refused := countRefused(res); refused > 0 {
		return &ExitError{Code: 1, Msg: fmt.Sprintf("the engine on %s could not remove %s; the way by hand is above", res.Node, plural(refused, "1 container", fmt.Sprintf("%d containers", refused)))}
	}
	return nil
}

func countRefused(r proto.TrimLeftResult) int {
	n := 0
	for _, c := range r.Containers {
		if c.Refused {
			n++
		}
	}
	return n
}

// writeTrimLeft says, per container, what happened and why.
func writeTrimLeft(w io.Writer, r proto.TrimLeftResult) {
	verb := "removed"
	if r.DryRun {
		verb = "would remove"
	}
	gone, stay, refused := 0, 0, 0
	var held int64
	for _, c := range r.Containers {
		about := "created by job " + c.CreatedBy + ", which ended " + proto.DaysWords(time.Duration(c.EndedS)*time.Second) + " ago"
		if c.EndedBound {
			about = "created by job " + c.CreatedBy + ", which ended at most " + proto.DaysWords(time.Duration(c.EndedS)*time.Second) + " ago"
		}
		if c.Held > 0 {
			about += ", holds " + humanBytes(c.Held)
		}
		switch {
		case c.Removed:
			gone++
			held += c.Held
			fmt.Fprintf(w, "  %s %s (%s)\n", verb, c.Name, about)
		case c.Refused:
			refused++
			fmt.Fprintf(w, "  NOT removed %s (%s): %s\n    by hand: %s\n", c.Name, about, c.Why, c.Manual)
		default:
			stay++
			fmt.Fprintf(w, "  stays %s (%s): %s\n", c.Name, about, c.Why)
		}
	}
	fmt.Fprintf(w, "%s: %s %d %s jobs left whose creator ended over %s ago (%s held); %d stay",
		r.Node, verb, gone, plural(gone, "container", "containers"), proto.DaysWords(time.Duration(r.OlderThanS)*time.Second), humanBytes(held), stay)
	if refused > 0 {
		fmt.Fprintf(w, "; the engine could not remove %d", refused)
	}
	fmt.Fprintln(w)
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
	if r.DryRun {
		fmt.Fprintln(w, "  dry run: nothing was removed; volumes and images are never removed")
	}
}
