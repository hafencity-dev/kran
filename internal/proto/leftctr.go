package proto

import (
	"fmt"
	"strings"
	"time"
)

// LeftAfter is how long after its creator ended a container a job created
// through kran's Docker proxy is named as left by that job (SPEC §6.8,
// "containers jobs leave behind").
const LeftAfter = 24 * time.Hour

// KeepLabel is the label a job may set on a container it creates through
// kran's proxy to say it keeps it on purpose; its value is the reason.
const KeepLabel = "kran.keep"

// LeftContainer is a container a kran job created through the node's
// Docker proxy (it carries kran.created_by) whose creator ended more than
// LeftAfter ago, as the node last read it (SPEC §6.8). Names and sizes
// only: never its environment or its command line.
type LeftContainer struct {
	Name      string `json:"name"`
	ID        string `json:"id,omitempty"` // the engine's ID, 12 characters
	CreatedBy string `json:"created_by"`
	// EndedS is how long ago, in seconds, its creator ended. With
	// EndedBound the node does not know when it ended (its job dir is
	// gone, or it was never this node's), and EndedS is the container's
	// own age: the most it can be.
	EndedS     int64 `json:"ended_s"`
	EndedBound bool  `json:"ended_bound,omitempty"`
	// State is the engine's (running, exited, paused, restarting, created).
	State string `json:"state"`
	// Held is the memory it holds now (usage less the page cache on the
	// file LRUs); 0 when it does not run or was not read.
	Held int64 `json:"held,omitempty"`
	// Kept says why it is kept on purpose: a restart policy of
	// unless-stopped or always (KeptRestart), or the label kran.keep
	// (KeptLabel). "" : left behind.
	Kept string `json:"kept,omitempty"`
	// Stuck: the engine could not stop it when the node last tried (`kran
	// trim --left-containers`), with the reason and the manual way.
	Stuck string `json:"stuck,omitempty"`
	// Unheard: the node did not follow the engine's events for a span
	// after its creator ended, so `kran trim --left-containers` does not
	// take it as unused yet (UnheardWords); "" when it heard all of it.
	Unheard string `json:"unheard,omitempty"`
	// Recent: it still runs, not kept on purpose, and its creator ended
	// less than LeftAfter ago (CreatorState: how that job ended). A job's
	// foreground containers are stopped at its end; one that still runs is
	// named at once, not after a day (SPEC §6.8).
	Recent       bool   `json:"recent,omitempty"`
	CreatorState string `json:"creator_state,omitempty"`
}

// AgoWords says a duration as minutes, hours or days: "12 minutes",
// "5 hours", "4.3 days".
func AgoWords(d time.Duration) string {
	if d < time.Hour {
		m := int(d / time.Minute)
		if m == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", m)
	}
	return DaysWords(d)
}

// LeftRecent counts the runtimes' left containers that still run although
// their job ended less than LeftAfter ago.
func LeftRecent(rts []Runtime) int {
	n := 0
	for _, rt := range rts {
		for _, c := range rt.LeftContainers {
			if c.Recent {
				n++
			}
		}
	}
	return n
}

// UnheardWords says why a container is kept for a span the node did not
// follow the engine's events, ending at to (open: no event heard yet) and
// noticed from from (zero: before it first followed them), and when the
// watch that starts again at its end can let it go. While open, followAt is
// when the node last (re)followed them and the engine answered (zero: it
// does not follow them now); the engine may simply be quiet then (review
// N5).
func UnheardWords(from, to time.Time, open bool, followAt time.Time, after time.Duration) string {
	stamp := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04Z") }
	since := "before it first followed the engine's events"
	if !from.IsZero() {
		since = stamp(from)
	}
	if open && !followAt.IsZero() {
		return "kept: no event heard yet since the last (re)follow at " + stamp(followAt) +
			": nothing is removable until the first one (kran may have missed the engine's events since " + since +
			"); then it is taken as unused only after " + DaysWords(after) + " heard unused"
	}
	if open {
		return "kept: kran is not following the engine's events now (it may have missed them since " + since +
			"): nothing is removable until it follows them again and hears a first event; then it is taken as unused only after " + DaysWords(after) + " heard unused"
	}
	// from is the last event the node saved or the cut it saw, not when it
	// really stopped hearing (review N1): only to decides, and the words
	// claim no more than that.
	return fmt.Sprintf("kept: kran may have missed the engine's events before %s (a span it noticed from %s), so a use then is not known; removable once heard unused for %s after that (from %s)",
		stamp(to), since, DaysWords(after), stamp(to.Add(after)))
}

// LeftUnheard counts the runtimes' left containers kept for a span the node
// did not hear.
func LeftUnheard(rts []Runtime) int {
	n := 0
	for _, rt := range rts {
		for _, c := range rt.LeftContainers {
			if c.Unheard != "" {
				n++
			}
		}
	}
	return n
}

// KeptRestart is LeftContainer.Kept for a restart policy; KeptLabel for the
// label (followed by its reason).
const (
	KeptRestart = "restart policy "
	KeptLabel   = KeepLabel + "="
)

// KeptOnPurpose is the keep rule (SPEC §6.8): a restart policy of
// unless-stopped, always (what lk testdb sets) or on-failure (review F4: a
// restart policy at all says the creator meant it to run on), or a
// non-empty kran.keep
// label; "" otherwise. It returns what LeftContainer.Kept carries.
func KeptOnPurpose(restartPolicy string, labels map[string]string) string {
	if v := strings.TrimSpace(labels[KeepLabel]); v != "" {
		return KeptLabel + v
	}
	if restartPolicy == "unless-stopped" || restartPolicy == "always" || restartPolicy == "on-failure" {
		return KeptRestart + restartPolicy
	}
	return ""
}

// LeftCounts is how many of the runtimes' left containers are left behind
// and how many are kept on purpose.
func LeftCounts(rts []Runtime) (behind, kept int) {
	for _, rt := range rts {
		for _, c := range rt.LeftContainers {
			switch {
			case c.Recent:
			case c.Kept != "":
				kept++
			default:
				behind++
			}
		}
	}
	return behind, kept
}

// LeftWords is one container as `kran doctor` names it: "ooha-net
// (created by job 0hxfnb0x7s, ended 4.3 days ago, holds 12 MiB, running):
// left behind".
func (c LeftContainer) LeftWords(size func(int64) string) string {
	if c.Recent {
		about := []string{"created by job " + c.CreatedBy}
		ended := "its job ended " + AgoWords(time.Duration(c.EndedS)*time.Second) + " ago"
		if c.CreatorState != "" {
			ended = "its job ended (" + c.CreatorState + ") " + AgoWords(time.Duration(c.EndedS)*time.Second) + " ago"
		}
		about = append(about, ended)
		if c.Held > 0 {
			about = append(about, "holds "+size(c.Held))
		}
		s := c.Name + " (" + strings.Join(about, ", ") + "): still running after its job ended; kran stops at a job's end only what the job ran in the foreground and nothing else needs. Look with docker inspect " + c.Name + "; stop it with docker stop " + c.Name + " if nothing needs it"
		if c.Stuck != "" {
			s += "; " + c.Stuck
		}
		return s
	}
	ago := DaysWords(time.Duration(c.EndedS) * time.Second)
	ended := "ended " + ago + " ago"
	if c.EndedBound {
		ended = "ended at most " + ago + " ago (when is not known here; the container's age)"
	}
	about := []string{"created by job " + c.CreatedBy, ended}
	if c.Held > 0 {
		about = append(about, "holds "+size(c.Held))
	}
	about = append(about, c.State)
	what := "left behind"
	if c.Kept != "" {
		what = "kept on purpose (" + c.Kept + ")"
	}
	s := c.Name + " (" + strings.Join(about, ", ") + "): " + what
	if c.Unheard != "" {
		s += "; " + c.Unheard
	}
	if c.Stuck != "" {
		s += "; " + c.Stuck
	}
	return s
}

// LeftUnseen says what kran cannot see of a container's use (SPEC §6.8):
// `kran trim --left-containers`' help and kran doctor say it.
const LeftUnseen = "kran sees use through Docker's API (start, exec, attach, network connect); use over a published port or an address, or by a native job, is not seen: run --dry-run first. A span in which the node did not follow the engine's events (its daemon stopped, the stream cut, the engine's buffer short) is never taken for no use: a container left before it is removed only once heard unused for --older-than after it."

// DaysWords says a duration of hours or days: "26 hours", "4.3 days".
func DaysWords(d time.Duration) string {
	if d < 48*time.Hour {
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	}
	return fmt.Sprintf("%.1f days", d.Hours()/24)
}
