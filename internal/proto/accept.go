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
}

// AcceptJob is what a rule judges a job by.
type AcceptJob struct {
	Node   string // the job's --node pin ("" when not pinned)
	Labels map[string]string
	Owner  Owner
}

// Empty reports whether the rule takes everything.
func (r *AcceptRule) Empty() bool {
	return r == nil || (!r.PinnedOnly && len(r.Refuse) == 0 && len(r.Take) == 0)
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
	if r.Empty() {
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
	return strings.Join(parts, "; ")
}
