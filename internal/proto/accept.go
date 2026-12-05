package proto

import (
	"fmt"
	"strings"
)

// AcceptRule is what a machine takes from other machines (config
// accept.pinned_only, refuse, take; SPEC §6.11). The zero rule, and a nil
// one, take everything.
type AcceptRule struct {
	PinnedOnly bool     `json:"pinned_only,omitempty"`
	Refuse     []string `json:"refuse,omitempty"`
	Take       []string `json:"take,omitempty"`
	// Hold keeps room back for a class of jobs (config accept.hold, SPEC
	// §6.12); nil: none. It refuses nothing.
	Hold *AcceptHold `json:"hold,omitempty"`
	// EnvAllow is accept.env_allow (envallow.go): the forwarded variable
	// names the machine lets into other machines' jobs; empty: all. It
	// refuses no job (Empty ignores it), it is shown in the summary.
	EnvAllow []string `json:"env_allow,omitempty"`
}

// AcceptHold is room a machine keeps for the jobs that match For: a job
// that matches may use the whole machine; any other job fits only while
// CPUs and Mem stay free after it.
type AcceptHold struct {
	CPUs float64  `json:"cpus"`
	Mem  int64    `json:"mem"`
	For  []string `json:"for"`
	// Lend: the held room is lent to jobs outside the class that may be
	// started again, while no job of the class needs it (lend_to_restartable,
	// SPEC §6.12); nil: never.
	Lend *HoldLend `json:"lend,omitempty"`
	// PreferElsewhere: while a job of the class runs on the machine, a job
	// outside the class is placed on another machine where it fits as
	// well, and here only when it fits nowhere else (accept.hold.
	// prefer_elsewhere, SPEC §6.12). It refuses nothing.
	PreferElsewhere bool `json:"prefer_elsewhere,omitempty"`
}

// HoldLend is how a hold lends its room: only to jobs estimated to run at
// most MaxRun seconds, and only once no job of the class has run there for
// Quiet seconds.
type HoldLend struct {
	MaxRun float64 `json:"max_run_s"`
	Quiet  float64 `json:"quiet_s"`
	// ClassAtOnce is how many jobs of the class the machine expects to run
	// at once (accept.hold.class_at_once, SPEC §6.12). 2 (also 0: unset, or
	// a node older than this) keeps room for one more side of the class from
	// loans while a job of the class runs; 1 lends all the held room a
	// running job of the class leaves: a second one ends loans as the
	// first does.
	ClassAtOnce int `json:"class_at_once,omitempty"`
	// YieldGrace: a final loan is protected for MaxRun, but only until
	// this many seconds after a job of the class came and waits for its
	// room (lend_yield_grace). Zero (an older node's rule): the default.
	YieldGrace float64 `json:"yield_grace_s,omitempty"`
}

// Grace is the rule's yield grace in seconds, the default where unset.
func (l *HoldLend) Grace() float64 {
	if l == nil || l.YieldGrace <= 0 {
		return DefaultHoldLendYieldGrace
	}
	return l.YieldGrace
}

// KeepsSide reports whether, while a job of the class runs, room for one
// more side of the class is kept from loans (SPEC §6.12).
func (l *HoldLend) KeepsSide() bool { return l == nil || l.ClassAtOnce != 1 }

// Defaults of [accept.hold] lend_max_run and lend_after_quiet (SPEC §6.12).
const (
	DefaultHoldLendMaxRun = 10 * 60
	DefaultHoldLendQuiet  = 3 * 60
	// DefaultHoldLendYieldGrace is [accept.hold] lend_yield_grace.
	DefaultHoldLendYieldGrace = 60
	// DefaultHoldClassAtOnce is accept.hold.class_at_once unset: room for
	// one more side of the class is kept from loans while one runs.
	DefaultHoldClassAtOnce = 2
)

// AcceptJob is what a rule judges a job by.
type AcceptJob struct {
	Node   string // the job's --node pin ("" when not pinned)
	Labels map[string]string
	Owner  Owner
}

// Empty reports whether the rule takes everything and holds nothing back.
func (r *AcceptRule) Empty() bool {
	return r == nil || (!r.PinnedOnly && len(r.Refuse) == 0 && len(r.Take) == 0 && r.Hold == nil)
}

// HeldFrom is the room held back from j (SPEC §6.12): the hold when j
// does not match its For terms, else nothing. A job's need counts as its
// own plus this in every check of whether it fits.
func (r *AcceptRule) HeldFrom(j AcceptJob) Resources {
	if r == nil || r.Hold == nil {
		return Resources{}
	}
	for _, t := range r.Hold.For {
		if AcceptTermMatches(t, j) {
			return Resources{}
		}
	}
	return Resources{CPUs: r.Hold.CPUs, Mem: r.Hold.Mem}
}

// Matches reports whether j is of the hold's class (one of For matches).
func (h *AcceptHold) Matches(j AcceptJob) bool {
	for _, t := range h.For {
		if AcceptTermMatches(t, j) {
			return true
		}
	}
	return false
}

// Back is the hold as a wait or refusal says it: "holds 12 CPUs and
// 10.0 GiB back for jobs with class=ci".
func (h *AcceptHold) Back() string {
	return fmt.Sprintf("holds %g CPUs and %.1f GiB back for jobs with %s", h.CPUs, float64(h.Mem)/(1<<30), strings.Join(h.For, " or "))
}

// Text is the hold in a few words: "12 CPUs, 10.0 GiB held for class=ci".
func (h *AcceptHold) Text() string {
	t := fmt.Sprintf("%g CPUs, %.1f GiB held for %s", h.CPUs, float64(h.Mem)/(1<<30), strings.Join(h.For, " or "))
	if h.PreferElsewhere {
		t += ", others go elsewhere while it runs"
	}
	return t
}

// NeedsJobFacts reports whether judging needs the job's labels or pin,
// which an older origin does not send at admission (owners it does send).
func (r *AcceptRule) NeedsJobFacts() bool {
	if r.Empty() {
		return false
	}
	if r.PinnedOnly {
		return true
	}
	// A hold never refuses: a job it cannot judge counts as not matching.
	for _, t := range append(append([]string{}, r.Refuse...), r.Take...) {
		if !strings.HasPrefix(t, "owner:") {
			return true
		}
	}
	return false
}

// Refuses returns why machine self does not take j, or "" when it does.
func (r *AcceptRule) Refuses(self string, j AcceptJob) string {
	if r.Empty() {
		return ""
	}
	for _, t := range r.Refuse {
		if AcceptTermMatches(t, j) {
			return fmt.Sprintf("%s does not take jobs with %s (its accept.refuse)", self, t)
		}
	}
	if len(r.Take) > 0 {
		ok := false
		for _, t := range r.Take {
			if AcceptTermMatches(t, j) {
				ok = true
				break
			}
		}
		if !ok {
			return fmt.Sprintf("%s takes only jobs with %s (its accept.take)", self, strings.Join(r.Take, " or "))
		}
	}
	if r.PinnedOnly && j.Node != self {
		return fmt.Sprintf("%s takes only jobs that name it (kran run -n %s; its accept.pinned_only)", self, self)
	}
	return ""
}

// AcceptTermMatches: "key" (label present), "key=value" (label value),
// "owner:x" (owner kind or ID; never the free-text display name, which
// anything may contain).
func AcceptTermMatches(t string, j AcceptJob) bool {
	if o, ok := strings.CutPrefix(t, "owner:"); ok {
		return o != "" && (o == string(j.Owner.Kind) || o == j.Owner.ID)
	}
	if k, v, ok := strings.Cut(t, "="); ok {
		got, has := j.Labels[k]
		return has && got == v
	}
	_, has := j.Labels[t]
	return has
}

// ValidAcceptTerm reports whether t is a usable term.
func ValidAcceptTerm(t string) bool {
	if t == "" || strings.ContainsAny(t, " \t\n") {
		return false
	}
	if o, ok := strings.CutPrefix(t, "owner:"); ok {
		return o != ""
	}
	k, _, _ := strings.Cut(t, "=")
	return k != ""
}

// Summary is the rule in a few words ("" for a rule that takes everything).
func (r *AcceptRule) Summary() string {
	if r == nil {
		return ""
	}
	var parts []string
	if r.PinnedOnly {
		parts = append(parts, "takes only jobs that name it")
	}
	if len(r.Take) > 0 {
		parts = append(parts, "takes only "+strings.Join(r.Take, " or "))
	}
	if len(r.Refuse) > 0 {
		parts = append(parts, "refuses "+strings.Join(r.Refuse, ", "))
	}
	if r.Hold != nil {
		parts = append(parts, r.Hold.Text())
	}
	if len(r.EnvAllow) > 0 {
		parts = append(parts, "lets in only allow-listed forwarded variables (accept.env_allow)")
	}
	return strings.Join(parts, "; ")
}
