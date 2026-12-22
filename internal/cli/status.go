package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/proto"
)

func (a *App) statusCommand() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show your machines at a glance: free CPU and memory, running and queued jobs",
		Example: `  kran status
  kran status --json | jq '.nodes[] | {name: .info.name, free: .free}'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				st, err := cl.State(cmd.Context())
				if err != nil {
					return &ExitError{Code: 1, Msg: "cannot read state: " + err.Error()}
				}
				if asJSON {
					enc := json.NewEncoder(a.Out)
					enc.SetIndent("", "  ")
					return enc.Encode(st)
				}
				a.printStatus(st, time.Now())
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the full state as JSON")
	return cmd
}

// runtimeRoom is the room for a job in each runtime of the node that has
// memory of its own: " · Linux VM: 6 of 8 cpus, 12.0 GiB of 16.0 GiB mem
// free", and, while the machine itself gates such a job (SPEC §6.3,
// guard), why in a few words. "" for a node whose runtimes share the
// host's memory, and for a node that does not report room per runtime (an
// older daemon).
func runtimeRoom(n proto.NodeState) string {
	out := ""
	for _, rt := range n.Info.Runtimes {
		free, ok := n.FreeByRuntime[rt.Kind]
		if !ok || !rt.OwnMemory(n.Info) {
			continue
		}
		out += fmt.Sprintf(" · Linux VM: %.0f of %d cpus, %s of %s mem free", free.CPUs, rt.CPUs, humanBytes(free.Mem), humanBytes(rt.Mem))
		if why := n.RuntimeGuard[rt.Kind]; why != "" {
			out += " (bound by the machine: " + why + ")"
		}
	}
	return out
}

func (a *App) printStatus(st *proto.State, now time.Time) {
	s := a.styleOut()
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	var problems []string // under the node table, so the columns stay aligned
	for _, n := range st.Nodes {
		name := n.Info.Name
		if n.Self {
			name += " (this machine)"
		}
		if n.Via != "" {
			name += " (through " + n.Via + ")"
		}
		status := string(n.Status)
		switch n.Status {
		case proto.NodeOnline:
			status = s.Green(status)
		case proto.NodeOffline, proto.NodeDegraded:
			status = s.Red(status)
		case proto.NodeDraining:
			status = s.Yellow(status)
		}
		detail := ""
		if n.Status == proto.NodeOnline || n.Status == proto.NodeDraining || n.Status == proto.NodeDegraded {
			// Free is the host pool: what a native job gets. A runtime with
			// memory of its own has room of its own (SPEC §6.3).
			detail = fmt.Sprintf("%.0f of %d cpus free · %s of %s mem free%s · %d running",
				n.Free.CPUs, n.Info.CPUs, humanBytes(n.Free.Mem), humanBytes(n.Info.MemTotal), runtimeRoom(n), n.Running)
			// What is booked, used and lent there, and what it keeps free
			// (SPEC §6.3, §6.13).
			if n.EvictedToday > 0 {
				// Jobs kran's memory lending ended there today (SPEC §6.3).
				detail += fmt.Sprintf(" · %d %s for lent memory today", n.EvictedToday, plural(n.EvictedToday, "job ended", "jobs ended"))
			}
			if n.RuntimeOOMToday > 0 {
				// Jobs the machine (its VM) running out as a whole ended
				// there today (SPEC §6.8): kept apart from lending ends.
				detail += fmt.Sprintf(" · %d %s as the machine ran out of memory today", n.RuntimeOOMToday, plural(n.RuntimeOOMToday, "job ended", "jobs ended"))
			}
			if n.OwnCapToday > 0 {
				// Jobs that hit their own memory cap there today: the
				// command's need, not kran's doing (SPEC §6.8).
				detail += fmt.Sprintf(" · %d %s their own memory cap today", n.OwnCapToday, plural(n.OwnCapToday, "job hit", "jobs hit"))
			}
			if !n.Self && n.Link.DropsToday > 0 {
				// A flaky link: its jobs reattach, but callers see it.
				detail += fmt.Sprintf(" · link dropped %d %s today", n.Link.DropsToday, plural(n.Link.DropsToday, "time", "times"))
			}
			if w := othersWords(n); w != "" {
				detail += " · " + w
			}
			if w := vmDiskWords(n, now); w != "" {
				detail += " · " + w
			}
			if w := diskTrimWords(n, now); w != "" {
				detail += " · " + w
			}
			if w := leftCountWords(n); w != "" {
				detail += " · " + w
			}
			if b := n.BookingSummary(); b != "" {
				detail += " · " + b
			}
			if n.Via == "" || n.ReserveBy != "" {
				detail += " · " + n.ReserveSummary()
			}
			if !n.Self && n.Link.Connected {
				detail += fmt.Sprintf(" · rtt %.0f ms", n.Link.RTTMillis)
				if n.Link.BandwidthBps > 0 {
					detail += " · " + humanBytes(int64(n.Link.BandwidthBps)) + "/s"
				}
			}
		}
		if n.Reason != "" {
			if detail != "" {
				detail += " · "
			}
			detail += n.Reason
		}
		if !n.Accepts && !n.Self {
			detail += " · not accepting jobs"
		}
		if r := n.AcceptRule.Summary(); r != "" {
			detail += " · " + r
			if f := n.FreeOutsideHold; f != nil {
				detail += fmt.Sprintf(" (%.0f cpus, %s free for other jobs)", f.CPUs, humanBytes(f.Mem))
			}
		}
		if w := holdLoanWords(n); w != "" {
			detail += " · " + w
		}
		for _, rt := range n.Info.Runtimes {
			if rt.FsyncOff {
				detail += " · fsync off"
			}
			if rt.Problem != nil && rt.Reason != "" {
				detail += " · no container jobs"
				problems = append(problems, fmt.Sprintf("%s cannot run container jobs: %s", n.Info.Name, rt.Reason))
			}
		}
		if n.Status != proto.NodeOffline {
			if w := n.LoopbackWords(); w != "" {
				detail += " · " + w
			}
			if w := n.RootlessEngine.Words(); w != "" {
				detail += " · " + w
			}
			if w := st.ShortHostWayOut(n); w != "" {
				problems = append(problems, n.Info.Name+" "+w)
			}
			if w := n.Slots.UnusableWords(); w != "" {
				detail += " · slots taken out of use"
				problems = append(problems, n.Info.Name+" has "+w)
			}
			if w := n.FirstReadingWords(now); w != "" {
				detail += " · " + w
				problems = append(problems, n.Info.Name+" "+w+": its daemon's metrics are not being read (kran doctor on "+n.Info.Name+")")
			}
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", s.Bold(name), status, detail)
	}
	w.Flush()
	for _, p := range problems {
		fmt.Fprintln(a.Out, s.Yellow("! "+p))
	}
	if l := memoryWaitLine(*st); l != "" {
		fmt.Fprintln(a.Out, l)
	}
	if l := cpuWaitLine(*st); l != "" {
		fmt.Fprintln(a.Out, l)
	}

	var active []proto.MeshJob
	for _, j := range st.Jobs {
		if !j.State.Terminal() {
			active = append(active, proto.MeshJob{Job: j})
		}
	}
	// Then the jobs of the other origins it sees, each marked with its
	// origin (and the peer it was seen through), as that origin shows it
	// (SPEC §6.10).
	active = append(active, st.MeshJobs...)
	if len(active) > 0 {
		fmt.Fprintln(a.Out)
		w = tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
		for _, j := range active {
			where := j.Node
			switch {
			case where == "":
				where = "-"
			case where == st.Self:
				where += " (here)" // running on this machine, whoever sent it
			}
			age := ""
			if !j.QueuedAt.IsZero() {
				age = humanDuration(now.Sub(j.QueuedAt).Truncate(time.Second))
			}
			reason := ""
			if j.State == proto.JobRunning {
				reason = j.BookingWords() // what it asked for, is booked at and uses (SPEC §6.6)
			}
			if j.State == proto.JobQueued && j.Reason != "" {
				reason = j.Reason
				if !strings.HasPrefix(reason, "waiting") { // the scheduler's reasons already start with it
					reason = "waiting: " + reason
				}
			}
			id := j.Spec.ID
			if j.Origin != "" && j.Origin != st.Self {
				id += " of " + j.Origin
				if j.Via != "" {
					id += " (through " + j.Via + ")"
				}
				if j.Stale {
					reason = staleWords(j) + reason
				}
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", id, j.State, where, age, truncate(jobCommand(j.Spec), 48), reason)
		}
		w.Flush()
	}
	for _, o := range sortedKeys(st.MeshJobsMore) {
		fmt.Fprintf(a.Out, "and %d more %s of %s not shown\n", st.MeshJobsMore[o], plural(st.MeshJobsMore[o], "job", "jobs"), o)
	}
	fmt.Fprintln(a.Out)
	sts := st.Stats
	if sts.JobsToday == 0 {
		fmt.Fprintln(a.Out, "today: no jobs yet")
	} else {
		parts := []string{fmt.Sprintf("%d %s", sts.JobsToday, plural(sts.JobsToday, "job", "jobs"))}
		if sts.OffloadedToday > 0 || len(st.Nodes) > 1 {
			parts = append(parts, fmt.Sprintf("%d offloaded", sts.OffloadedToday))
		}
		if sts.FallbacksToday > 0 {
			parts = append(parts, fmt.Sprintf("%d ran here after a remote attempt failed", sts.FallbacksToday))
		}
		if sts.FailedInfraToday > 0 {
			parts = append(parts, fmt.Sprintf("%d failed on kran's side (kran doctor)", sts.FailedInfraToday))
		}
		if sts.SavedSecondsToday >= 1 {
			parts = append(parts, "about "+humanDuration(time.Duration(sts.SavedSecondsToday*float64(time.Second)).Truncate(time.Second))+" saved")
		}
		fmt.Fprintln(a.Out, "today: "+strings.Join(parts, ", "))
	}
	if len(st.Nodes) == 1 {
		fmt.Fprintln(a.Out, "only this machine so far; add another with `kran link <host>`")
	}
}

// holdLoanWords says how much of a machine's held room is lent and to how
// many jobs, or why it lends none now, and how many loans it ended for its
// class today (SPEC §6.12); "" where its hold lends nothing.
func holdLoanWords(n proto.NodeState) string {
	h := n.HoldLoans
	if h == nil {
		return ""
	}
	var parts []string
	switch lent := h.LentTotal(); {
	case len(h.Jobs) > 0:
		parts = append(parts, fmt.Sprintf("%.0f cpus, %s of the held room lent to %d %s that may be started again (ended when the class needs it)",
			lent.CPUs, humanBytes(lent.Mem), len(h.Jobs), plural(len(h.Jobs), "job", "jobs")))
		ending := 0
		for _, l := range h.Jobs {
			if !l.Ending.IsZero() {
				ending++
			}
		}
		if ending > 0 {
			parts = append(parts, fmt.Sprintf("%d of them being ended for the class", ending))
		}
	case !h.Open && h.Why != "":
		parts = append(parts, "held room not lent: "+h.Why)
	case h.Open && h.Beside == nil:
		parts = append(parts, "held room lent to jobs that may be started again while the class is away")
	}
	if b := h.Beside; b != nil && h.Open {
		// Beside a running job of the class (SPEC §6.12): what a new loan
		// may still take, and why not more.
		lends := fmt.Sprintf("beside the class's running job it lends %s cpus, %s more of the held room", fmtCPUs(b.Room.CPUs), humanBytes(b.Room.Mem))
		if b.Kept.CPUs > 0 || b.Kept.Mem > 0 {
			lends += fmt.Sprintf(" and keeps %s cpus, %s for one more job of the class (class_at_once = %d)", fmtCPUs(b.Kept.CPUs), humanBytes(b.Kept.Mem), b.ClassAtOnce)
		} else {
			lends += fmt.Sprintf(", keeping none for a second one (class_at_once = %d: a second ends loans as the first does)", b.ClassAtOnce)
		}
		parts = append(parts, lends)
	}
	for _, l := range h.Final {
		// A final loan (SPEC §6.12): the class waits for it.
		w := fmt.Sprintf("job %s on a final loan of the held room (ended there %d times for the class before", l.Job, proto.MaxHoldEvictions)
		if !l.Until.IsZero() {
			w += "; the class may end it from " + l.Until.UTC().Format("15:04:05Z")
		}
		parts = append(parts, w+")")
	}
	if h.EvictedToday > 0 {
		parts = append(parts, fmt.Sprintf("%d %s for the held class today", h.EvictedToday, plural(h.EvictedToday, "job ended", "jobs ended")))
	}
	return strings.Join(parts, " · ")
}

// staleWords marks a job of another origin that has not answered since:
// "as gx10 showed it at 09:12:03Z (no answer since) · ".
func staleWords(j proto.MeshJob) string {
	return fmt.Sprintf("as %s showed it at %s (no answer since) · ", j.Origin, j.SeenAt.UTC().Format("15:04:05Z"))
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func jobCommand(sp proto.JobSpec) string {
	if sp.Shell != "" {
		return sp.Shell
	}
	return strings.Join(sp.Argv, " ")
}

func (a *App) jobsCommand() *cobra.Command {
	var asJSON, all, why bool
	var limit int
	cmd := &cobra.Command{
		Use:     "jobs",
		Short:   "List recent jobs",
		Example: "  kran jobs\n  kran jobs --why           # why each job ran where it did\n  kran jobs -a --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				n := limit
				if all {
					n = 1000
				}
				jobs, err := cl.Jobs(cmd.Context(), n)
				if err != nil {
					return &ExitError{Code: 1, Msg: "cannot list jobs: " + err.Error()}
				}
				if asJSON {
					enc := json.NewEncoder(a.Out)
					enc.SetIndent("", "  ")
					return enc.Encode(jobs)
				}
				if len(jobs) == 0 {
					fmt.Fprintln(a.Out, "no jobs yet; try `kran run -- <command>`")
					return nil
				}
				w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
				head := "ID\tSTATE\tNODE\tTOOK\tOWNER\tCOMMAND"
				if why {
					head += "\tWHY"
				}
				fmt.Fprintln(w, head)
				for _, j := range jobs {
					node := j.Node
					if node == "" {
						node = "-"
					}
					dur := ""
					if !j.StartedAt.IsZero() && !j.EndedAt.IsZero() {
						dur = humanDuration(j.EndedAt.Sub(j.StartedAt).Truncate(100 * time.Millisecond))
					}
					state := string(j.State)
					if j.ExitCode != nil && j.State == proto.JobFailed {
						state = fmt.Sprintf("failed(%d)", *j.ExitCode)
					}
					row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", j.Spec.ID, state, node, dur, truncate(j.Spec.Owner.Name, 22), truncate(jobCommand(j.Spec), 56))
					if why {
						row += "\t" + j.Reason
					}
					fmt.Fprintln(w, row)
				}
				return w.Flush()
			})
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	cmd.Flags().BoolVar(&why, "why", false, "add a column with the scheduler's reason for where each job ran")
	cmd.Flags().BoolVarP(&all, "all", "a", false, "show up to 1000 finished jobs instead of the most recent (jobs that have not ended are always listed)")
	cmd.Flags().IntVar(&limit, "limit", 20, "most jobs to show; jobs that have not ended are always listed, even beyond it")
	return cmd
}

// resolveJob maps a job ID prefix (or "" = most recent) to a full ID.
func (a *App) resolveJob(cmd *cobra.Command, cl client.Client, prefix string) (string, error) {
	jobs, err := cl.Jobs(cmd.Context(), 1000)
	if err != nil {
		return "", &ExitError{Code: 1, Msg: "cannot list jobs: " + err.Error()}
	}
	if prefix == "" {
		if len(jobs) == 0 {
			return "", &ExitError{Code: 1, NoJob: true, Msg: "no jobs yet; try `kran run -- <command>`"}
		}
		sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].QueuedAt.After(jobs[j].QueuedAt) })
		return jobs[0].Spec.ID, nil
	}
	var match []string
	for _, j := range jobs {
		if j.Spec.ID == prefix {
			return prefix, nil
		}
		if strings.HasPrefix(j.Spec.ID, prefix) {
			match = append(match, j.Spec.ID)
		}
	}
	switch len(match) {
	case 0:
		// A job of another origin is only shown here (SPEC §6.10): its
		// origin cancels it and has its output.
		if st, err := cl.State(cmd.Context()); err == nil && st != nil {
			for _, j := range st.MeshJobs {
				if strings.HasPrefix(j.Spec.ID, prefix) {
					return "", &ExitError{Code: 1, Msg: fmt.Sprintf("job %s is of %s: this machine only shows it; use kran on %s for it", j.Spec.ID, j.Origin, j.Origin)}
				}
			}
		}
		return "", &ExitError{Code: 1, NoJob: true, Msg: fmt.Sprintf("no job matches %q; list jobs with `kran jobs -a`", prefix)}
	case 1:
		return match[0], nil
	}
	return "", &ExitError{Code: 1, Msg: fmt.Sprintf("%q matches %d jobs (%s…); give more characters", prefix, len(match), strings.Join(match[:min(3, len(match))], ", "))}
}

func (a *App) logsCommand() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:     "logs [job]",
		Short:   "Show a job's output (default: the most recent job)",
		Example: "  kran logs\n  kran logs -f 01hx2",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				prefix := ""
				if len(args) == 1 {
					prefix = args[0]
				}
				id, err := a.resolveJob(cmd, cl, prefix)
				if err != nil {
					return err
				}
				cw := &countWriter{w: a.Out}
				if err := cl.Log(cmd.Context(), id, follow, cw); err != nil {
					return &ExitError{Code: 1, Msg: "cannot read the log of " + id + ": " + err.Error()}
				}
				if cw.n == 0 {
					a.explainEmptyLog(cmd, cl, id)
				}
				a.explainEnd(cmd, cl, id)
				return nil
			})
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming until the job ends")
	return cmd
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// explainEnd repeats, after the output, kran's word on how a job that did
// not succeed ended (a memory cap, the OOM killer, a signal, a cancel), as
// `kran run` said it on its stderr: the output alone may not say.
func (a *App) explainEnd(cmd *cobra.Command, cl client.Client, id string) {
	jobs, err := cl.Jobs(cmd.Context(), 1000)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.Spec.ID == id && j.State.Terminal() && j.State != proto.JobSucceeded && j.Reason != "" && j.Reason != j.PlaceReason {
			a.errorf("%s", j.Reason)
			return
		}
	}
}

// explainEmptyLog says why there is nothing to show for a local job (whose
// output kran records since its CLI copies it to the daemon).
func (a *App) explainEmptyLog(cmd *cobra.Command, cl client.Client, id string) {
	jobs, err := cl.Jobs(cmd.Context(), 1000)
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.Spec.ID != id {
			continue
		}
		if j.Local {
			a.errorf("%s ran on this machine and printed nothing kran recorded (a job started by an older kran, or while the daemon was down, has no recorded output)", id)
		}
		return
	}
}

// Exit codes of `kran cancel --if-queued` (0: canceled while queued). None is
// a code kran uses elsewhere; 1 stays "kran could not do it" and 125 "kran
// itself failed". The job's own exit codes never pass through a cancel.
const (
	exitCancelNotQueued = 4 // the job was placed, is syncing, in setup or running, or has ended: nothing changed
	exitCancelNoJob     = 5 // no such job
	exitCancelOldDaemon = 6 // the daemon here is older than --if-queued: nothing was sent
)

func (a *App) cancelCommand() *cobra.Command {
	var ifQueued bool
	cmd := &cobra.Command{
		Use:   "cancel [--if-queued] <job>",
		Short: "Cancel a queued or running job",
		Long: "Cancels a job of this machine, queued or running.\n\n" +
			"With --if-queued the job is canceled only if it has not been placed yet: the daemon decides at the\n" +
			"moment it handles the request, and a job it has placed (or is syncing, in setup or running) is\n" +
			"never touched. One line on stdout says which: `canceled <id>` (exit 0), or\n" +
			"`not canceled <id>: <state>` (exit 4: placed, syncing, setup, running or ended; exit 5: no such job).\n" +
			"Read every `not canceled` as \"leave it\": `placed` means a machine was chosen and the job is about to\n" +
			"start, `syncing` and `setup` that it is starting, `running` that it runs.\n" +
			"A daemon older than the option would ignore it and cancel a running job, so kran refuses\n" +
			"with exit 6 and sends nothing (restart the daemon: kran service restart).",
		Example: "  kran cancel 01hx2\n  kran cancel --if-queued 01hx2",
		Args:    oneArg("job", "list jobs with `kran jobs`"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				id, err := a.resolveJob(cmd, cl, args[0])
				if err != nil {
					var ee *ExitError
					if ifQueued && errors.As(err, &ee) && ee.NoJob {
						fmt.Fprintf(a.Out, "not canceled %s: no such job\n", args[0])
						return &ExitError{Code: exitCancelNoJob, Msg: ee.Msg}
					}
					return err
				}
				if ifQueued {
					return a.cancelIfQueued(cmd.Context(), cl, id)
				}
				if err := cl.Cancel(cmd.Context(), id); err != nil {
					return &ExitError{Code: 1, Msg: "cannot cancel " + id + ": " + err.Error()}
				}
				fmt.Fprintf(a.Out, "canceled %s\n", id)
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&ifQueued, "if-queued", false, "cancel only if the job has not been placed yet; never touches one that started (exit 4 says so)")
	return cmd
}

// cancelIfQueued is `kran cancel --if-queued` for a resolved job.
func (a *App) cancelIfQueued(ctx context.Context, cl client.Client, id string) error {
	res, err := cl.CancelIfQueued(ctx, id)
	var ae *client.APIError
	switch {
	case errors.Is(err, client.ErrCancelIfQueuedUnsupported):
		return &ExitError{Code: exitCancelOldDaemon, Msg: "cannot cancel " + id + " if queued: " + err.Error()}
	case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
		fmt.Fprintf(a.Out, "not canceled %s: no such job\n", id)
		return &ExitError{Code: exitCancelNoJob, Msg: ae.Message}
	case err != nil:
		return &ExitError{Code: 1, Msg: "cannot cancel " + id + ": " + err.Error()}
	case res.Canceled:
		fmt.Fprintf(a.Out, "canceled %s\n", id)
		return nil
	}
	fmt.Fprintf(a.Out, "not canceled %s: %s\n", id, res.State)
	return &ExitError{Code: exitCancelNotQueued}
}

func (a *App) drainCommand(verb string) *cobra.Command {
	on := verb == "drain"
	short := "Pause a machine for every linked machine: running jobs finish, nothing new starts"
	long := "Drains the machine named, from any machine linked with it: it finishes its running jobs and takes\n" +
		"no new job from any machine until `kran resume <machine>`, typed on any linked machine. The drain\n" +
		"survives restarts. With --here only this machine stops sending new jobs to it. When the machine\n" +
		"cannot be asked (offline, or an older kran there), it is drained here only, the command says so\n" +
		"and exits 1."
	if !on {
		short = "Let a drained machine take jobs again, from every linked machine"
		long = "Resumes the machine named, from any machine linked with it, and lifts the drain this machine\n" +
			"holds for it. Exits 1 when the machine still takes no jobs afterwards, and says why."
	}
	var here bool
	cmd := &cobra.Command{
		Use:               verb + " [--here] <machine>",
		Short:             short,
		Long:              long,
		Example:           "  kran " + verb + " laptop\n  kran " + verb + " --here laptop",
		Args:              oneArg("machine", "machine names are in `kran status`"),
		ValidArgsFunction: completeNodes,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				res, err := cl.SetDrain(cmd.Context(), name, on, here)
				if err != nil {
					return &ExitError{Code: 1, Msg: fmt.Sprintf("cannot %s %s: %v", verb, name, err)}
				}
				if res.Note == client.OlderDaemonDrain && !here {
					return &ExitError{Code: 1, Msg: fmt.Sprintf("%s %s from here only: %s", map[bool]string{true: "drained", false: "resumed"}[on], name, res.Note)}
				}
				fmt.Fprintln(a.Out, drainSentence(name, on, here, res))
				return nil
			})
		},
	}
	cmd.Flags().BoolVar(&here, "here", false, "only this machine stops (or starts again) sending new jobs to it; others are not affected")
	if on {
		cmd.Aliases = []string{"pause"}
	}
	return cmd
}

// drainSentence says what a drain or resume did (SPEC §6.9).
func drainSentence(name string, on, here bool, res proto.DrainResult) string {
	switch {
	case on && here:
		return fmt.Sprintf("%s is drained from this machine only: no new job goes there from here; other machines still send it jobs. Undo with `kran resume %s`.", name, name)
	case on:
		by := ""
		if res.DrainedBy != "" && res.DrainedBy != name {
			by = " (drained from " + res.DrainedBy + ")"
		}
		return fmt.Sprintf("%s is draining for every machine%s: running jobs finish, nothing new starts there. Undo from any linked machine with `kran resume %s`.", name, by, name)
	case here:
		return fmt.Sprintf("This machine sends %s new jobs again.", name)
	case len(res.Unknown) == 1:
		return fmt.Sprintf("%s takes jobs again; %s could not say whether it still holds it itself.", name, res.Unknown[0])
	case len(res.Unknown) > 1:
		return fmt.Sprintf("%s takes jobs again; %s could not say whether they still hold it themselves.", name, strings.Join(res.Unknown, " and "))
	}
	return fmt.Sprintf("%s takes jobs again.", name)
}

// reserveCommand is `kran reserve <machine> --cpus N --mem SIZE | --clear`
// (SPEC §6.13).
func (a *App) reserveCommand() *cobra.Command {
	var cpus float64
	var mem string
	var clear bool
	cmd := &cobra.Command{
		Use:   "reserve <machine> (--cpus N | --mem SIZE | --clear)",
		Short: "Set what a machine keeps free from kran's jobs, from any linked machine",
		Long: "Sets the room the machine named keeps free from kran's jobs (its accept.reserve_cpus and\n" +
			"reserve_mem), for every machine, typed on any machine linked with it: say, while someone works on\n" +
			"that laptop. Either flag alone changes only that part. It survives restarts until --clear returns\n" +
			"the machine to its configuration. Running jobs keep running; new ones meet the reserve. A reserve of\n" +
			"all the machine's CPUs or memory is refused (drain it to take it out). When the\n" +
			"machine cannot be asked (offline, or an older kran there), nothing changes, the command says why\n" +
			"and exits 1.",
		Example:           "  kran reserve laptop --cpus 4 --mem 12G\n  kran reserve laptop --clear",
		Args:              oneArg("machine", "machine names are in `kran status`"),
		ValidArgsFunction: completeNodes,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			var req proto.ReserveRequest
			req.Clear = clear
			if cmd.Flags().Changed("cpus") {
				if cpus < 0 {
					return usagef("--cpus must be 0 or more")
				}
				req.CPUs = &cpus
			}
			if mem != "" {
				n, err := config.ParseSize(mem)
				if err != nil {
					return usagef("--mem: %v", err)
				}
				req.Mem = &n
			}
			switch {
			case clear && (req.CPUs != nil || req.Mem != nil):
				return usagef("--clear returns %s to its configured reserve; give it alone", name)
			case !clear && req.CPUs == nil && req.Mem == nil:
				return usagef("say what %s keeps free: --cpus N, --mem SIZE, or --clear", name)
			}
			return a.withClient(cmd.Context(), func(cl client.Client) error {
				res, err := cl.SetReserve(cmd.Context(), name, req)
				if err != nil {
					return &ExitError{Code: 1, Msg: fmt.Sprintf("cannot set the reserve of %s: %v", name, err)}
				}
				fmt.Fprintln(a.Out, reserveSentence(name, clear, res))
				return nil
			})
		},
	}
	cmd.Flags().Float64Var(&cpus, "cpus", 0, "CPUs the machine keeps free from kran's jobs")
	cmd.Flags().StringVar(&mem, "mem", "", "memory the machine keeps free from kran's jobs, e.g. 12G")
	cmd.Flags().BoolVar(&clear, "clear", false, "return to the reserve in the machine's config.toml")
	return cmd
}

// reserveSentence says what a reserve change did (SPEC §6.13).
func reserveSentence(name string, clear bool, res proto.ReserveResult) string {
	what := fmt.Sprintf("%s CPUs and %s", fmtCPUs(res.Reserve.CPUs), humanBytes(res.Reserve.Mem))
	if clear {
		return fmt.Sprintf("%s keeps %s free from kran's jobs again, as its configuration says.", name, what)
	}
	return fmt.Sprintf("%s keeps %s free from kran's jobs, for every machine. Undo from any linked machine with `kran reserve %s --clear`.", name, what, name)
}

// fmtCPUs is a CPU count without a needless ".0".
func fmtCPUs(c float64) string { return strings.TrimSuffix(fmt.Sprintf("%.1f", c), ".0") }

// memoryWaitLine says, while jobs wait for memory (Job.WaitFor), how much
// memory the machines' running jobs have booked and do not use: "3 jobs
// wait for memory while 41.2 GiB are booked and not used (mac 18.0 GiB,
// box 12.0 GiB)", the machines with the most first; "" when no job waits
// for memory.
func memoryWaitLine(st proto.State) string {
	waiting := 0
	for _, j := range st.Jobs {
		if j.State == proto.JobQueued && j.WaitFor == proto.WaitMemory {
			waiting++
		}
	}
	if waiting == 0 {
		return ""
	}
	type idle struct {
		name string
		mem  int64
	}
	var per []idle
	var total int64
	for _, n := range st.Nodes {
		if n.InUse == nil {
			continue
		}
		booked := n.Allocated.Mem
		if n.Booked != nil {
			booked = n.Booked.Mem
		}
		if u := booked - n.InUse.Mem; u >= 1<<30/10 {
			per = append(per, idle{n.Info.Name, u})
			total += u
		}
	}
	sort.SliceStable(per, func(i, k int) bool { return per[i].mem > per[k].mem })
	parts := make([]string, len(per))
	for i, p := range per {
		parts[i] = p.name + " " + humanBytes(p.mem)
	}
	l := fmt.Sprintf("%d %s for memory while %s are booked and not used", waiting, plural(waiting, "job waits", "jobs wait"), humanBytes(total))
	if len(parts) > 0 {
		l += " (" + strings.Join(parts, ", ") + ")"
	}
	return l
}

// cpuWaitLine is memoryWaitLine for CPUs: while jobs wait for CPUs, how
// many CPUs the machines' running jobs have booked and do not use, the
// machines with the most first: "2 jobs wait for CPUs while 9.5 CPUs are
// booked and not used (box 6.5, mac 3)" (SPEC §6.3); "" when no
// job waits for CPUs. Every lending job keeps one CPU booked above its use
// (lend.go), so the figure is about one CPU per running job at the least.
func cpuWaitLine(st proto.State) string {
	waiting := 0
	for _, j := range st.Jobs {
		if j.State == proto.JobQueued && j.WaitFor == proto.WaitCPUs {
			waiting++
		}
	}
	if waiting == 0 {
		return ""
	}
	type idle struct {
		name string
		cpus float64
	}
	var per []idle
	var total float64
	for _, n := range st.Nodes {
		if n.InUse == nil {
			continue
		}
		booked := n.Allocated.CPUs
		if n.Booked != nil {
			booked = n.Booked.CPUs
		}
		if u := booked - n.InUse.CPUs; u >= 0.1 {
			per = append(per, idle{n.Info.Name, u})
			total += u
		}
	}
	sort.SliceStable(per, func(i, k int) bool { return per[i].cpus > per[k].cpus })
	parts := make([]string, len(per))
	for i, p := range per {
		parts[i] = p.name + " " + fmtCPUs(p.cpus)
	}
	l := fmt.Sprintf("%d %s for CPUs while %s CPUs are booked and not used", waiting, plural(waiting, "job waits", "jobs wait"), fmtCPUs(total))
	if len(parts) > 0 {
		l += " (" + strings.Join(parts, ", ") + ")"
	}
	return l
}

// othersWords says what a machine counts for the containers kran jobs
// created and left running in its runtime with memory of its own (SPEC
// §6.3): what they hold now and what more it keeps for them to wake, then
// the three it counts the most for, each with the job that created it, so
// its owner sees why the machine lends less. An older node's figures are
// taken as they come. A figure that is not read is said so, never shown as
// 0. "" when it counts none.
func othersWords(n proto.NodeState) string {
	var all []proto.OtherContainer
	var booked, held, counted, lent, age int64
	for kind, rm := range n.Metrics.Runtimes {
		booked += rm.OthersBooked
		held += rm.OthersUsed
		lent += rm.OthersLent
		age = max(age, rm.OthersAgeS)
		c, ok := n.OthersCounted[kind]
		if !ok {
			c = rm.OthersBooked - rm.OthersLent // a daemon that does not say
		}
		counted += c
		all = append(all, rm.Others...)
	}
	if len(all) == 0 {
		return ""
	}
	// The ones that give back the most stay counted for a wake; an older
	// node keeps two and does not say which.
	kept := map[int]bool{}
	var lends int64
	for i, o := range all {
		lends += o.Lends
		if o.Kept {
			kept[i] = true
		}
	}
	// Less given back than they lend together, and none named: an older
	// node's two (a node that keeps none gives back all of it).
	older := len(kept) == 0 && lends > lent
	for k := 0; k < 2 && older; k++ {
		best := -1
		for i, o := range all {
			if o.Lends > 0 && !kept[i] && (best < 0 || o.Lends > all[best].Lends) {
				best = i
			}
		}
		if best >= 0 {
			kept[best] = true
		}
	}
	gives := counted < booked
	type line struct {
		mem  int64
		text string
	}
	lines := make([]line, len(all))
	for i, o := range all {
		mem := o.Counted
		if gives && !kept[i] {
			mem -= o.Lends
		}
		about := []string{"use not read"}
		if o.Used > 0 {
			about[0] = "holds " + humanBytes(o.Used)
		}
		switch {
		case mem < o.Counted:
			about = append(about, "peak "+humanBytes(o.Counted))
		case gives && o.Lends > 0:
			about = append(about, "its peak kept for a wake-up")
		}
		if o.AgeS > age {
			about = append(about, "stale: read "+ageWords(o.AgeS)+" ago")
		}
		if o.CreatedBy != "" {
			about = append(about, "made by job "+o.CreatedBy)
		}
		lines[i] = line{mem, o.Name + " " + humanBytes(mem) + " (" + strings.Join(about, ", ") + ")"}
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].mem > lines[j].mem })
	var parts []string
	for i, l := range lines {
		if i == 3 {
			parts = append(parts, fmt.Sprintf("%d more", len(lines)-3))
			break
		}
		parts = append(parts, l.text)
	}
	var sums string
	switch {
	case held <= 0 && age > 0:
		sums = fmt.Sprintf("%s counted, use not read for %s (stale)", humanBytes(counted), ageWords(age))
	case held <= 0:
		sums = fmt.Sprintf("%s counted, use not read", humanBytes(counted))
	default:
		sums = fmt.Sprintf("%s held now, %s kept for their wake-ups", humanBytes(held), humanBytes(max(0, counted-held)))
		if age > 0 {
			sums += fmt.Sprintf(" (stale: read %s ago)", ageWords(age))
		}
	}
	return fmt.Sprintf("counts %s jobs created: %s: %s", plural(len(all), "1 container", fmt.Sprintf("%d containers", len(all))), sums, strings.Join(parts, ", "))
}

// diskTrimWords says what holds a Docker disk that is within the margin of
// kran's floor, and what the node's own pass for it did to Docker's build
// cache in the last day (SPEC §6.2): "disk held by Docker images 38.4 GiB
// (10), kran-cache 24.7 GiB; build cache trimmed at 15:04: 179 entries, 16.3
// GiB freed (9.7 GiB -> 26.0 GiB free)". "" when neither is there.
func diskTrimWords(n proto.NodeState, now time.Time) string {
	for _, rt := range n.Info.Runtimes {
		if rt.Kind != proto.RuntimeContainer {
			continue
		}
		var parts []string
		if w := proto.DiskHoldersWords(rt.DiskHolders, humanBytes); w != "" {
			parts = append(parts, "disk held by "+w)
		}
		if t := rt.BuildCacheTrim; t != nil && t.Off && !t.At.IsZero() && now.Sub(t.At) < 24*time.Hour {
			// The disk is near the floor and the step did not run: say why.
			if t.Shared {
				parts = append(parts, `build cache not trimmed: this Docker engine is not kran's own; runtime.container.build_cache_trim = "on" switches it on`)
			} else {
				parts = append(parts, `build cache not trimmed: runtime.container.build_cache_trim is "off"`)
			}
		} else if t != nil && !t.Off && !t.At.IsZero() && now.Sub(t.At) < 24*time.Hour {
			w := fmt.Sprintf("build cache trimmed at %s: %d %s, %s freed", t.At.Local().Format("15:04"), t.Entries, plural(t.Entries, "entry", "entries"), humanBytes(t.Freed))
			if t.Error != "" {
				w = fmt.Sprintf("build cache trim at %s failed: %s", t.At.Local().Format("15:04"), t.Error)
			} else if t.FreeBefore > 0 && t.FreeAfter > 0 {
				w += fmt.Sprintf(" (%s -> %s free)", humanBytes(t.FreeBefore), humanBytes(t.FreeAfter))
			}
			parts = append(parts, w)
		}
		return strings.Join(parts, "; ")
	}
	return ""
}

// ageWords is an age in whole seconds, as "45s" or "4m10s".
func ageWords(s int64) string { return (time.Duration(s) * time.Second).String() }

// vmDiskWords says when the host under a Mac's VM disk bounds the disk free
// for jobs in that VM (SPEC §6.3), and what kran's last trim for it did
// (SPEC §6.2): "disk bound by the host: 43.0 GiB free on the Mac (13.0
// GiB above the 30.0 GiB kran keeps there; 50.0 GiB free in the VM)". ""
// while the guest's own free space is the smaller figure.
func vmDiskWords(n proto.NodeState, now time.Time) string {
	rm := n.Metrics.Runtimes[proto.RuntimeContainer]
	h := rm.VMDisk
	if !h.Fresh(n.Metrics.Time) || !h.Bounds() {
		return ""
	}
	var guestFree int64
	var guestShort bool
	if rm.Inside.Good(n.Metrics.Time) {
		guestFree, guestShort = rm.Inside.DiskShort()
	}
	_, _, byHost, _ := proto.VMDiskRoom(guestFree, guestShort, h)
	where := "the host"
	if n.Info.OS == "darwin" {
		where = "the Mac"
	}
	var out string
	switch {
	case h.Short():
		out = fmt.Sprintf("disk bound by the host: %s free on %s, below the %s kran keeps there: no new jobs in its Linux VM",
			humanBytes(h.HostFree), where, humanBytes(proto.VMHostDiskFloor))
	case byHost:
		out = fmt.Sprintf("disk bound by the host: %s free on %s (%s above the %s kran keeps there",
			humanBytes(h.HostFree), where, humanBytes(h.HostRoom()), humanBytes(proto.VMHostDiskFloor))
		if guestFree > 0 {
			out += fmt.Sprintf("; %s free in the VM", humanBytes(guestFree))
		}
		out += ")"
	default:
		return ""
	}
	for _, rt := range n.Info.Runtimes {
		t := rt.HostTrim
		if rt.Kind != proto.RuntimeContainer || t == nil {
			continue
		}
		if !t.At.IsZero() && now.Sub(t.At) < time.Hour {
			out += fmt.Sprintf("; trimmed at %s: %d idle %s in the VM (%s), %d job %s (%s), %d %s (%s), host %s -> %s",
				t.At.Local().Format("15:04"), t.Slots, plural(t.Slots, "workspace", "workspaces"), humanBytes(t.SlotsFreed),
				t.JobDirs, plural(t.JobDirs, "dir", "dirs"), humanBytes(t.JobDirsFreed),
				t.Blobs, plural(t.Blobs, "blob", "blobs"), humanBytes(t.BlobsFreed),
				humanBytes(t.HostFreeBefore), humanBytes(t.HostFreeAfter))
		}
		if t.Returned > 0 && now.Sub(t.ReturnedAt) < 24*time.Hour {
			out += fmt.Sprintf("; its VM gave %s back at %s", humanBytes(t.Returned), t.ReturnedAt.Local().Format("15:04"))
		}
		if now.Before(t.OffUntil) {
			out += "; kran's trim for it is off until " + t.OffUntil.UTC().Format("15:04") + " UTC"
		}
	}
	return out
}

// leftCountWords counts the containers jobs created whose creators ended
// over a day ago (SPEC §6.8): "3 containers jobs left over a day ago (2 left
// behind, 1 kept on purpose; kran doctor names them)". "" when none.
func leftCountWords(n proto.NodeState) string {
	behind, kept := proto.LeftCounts(n.Info.Runtimes)
	running := ""
	if r := proto.LeftRecent(n.Info.Runtimes); r > 0 {
		running = plural(r, "1 container still runs after its job ended", fmt.Sprintf("%d containers still run after their job ended", r)) + " (kran doctor names them)"
	}
	if behind+kept == 0 {
		return running
	}
	if running != "" {
		running = " · " + running
	}
	unheard := ""
	if u := proto.LeftUnheard(n.Info.Runtimes); u > 0 {
		unheard = fmt.Sprintf(", %d not removable yet: kran may have missed the engine's events, or has heard none since it (re)followed them", u)
	}
	return fmt.Sprintf("%s jobs left over a day ago (%d left behind, %d kept on purpose%s; kran doctor names them)",
		plural(behind+kept, "1 container", fmt.Sprintf("%d containers", behind+kept)), behind, kept, unheard) + running
}
