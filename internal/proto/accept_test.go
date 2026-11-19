package proto

import "testing"

// TestAcceptRuleRefuses: terms over labels and owners, pinned_only, and
// the sentences (SPEC §6.11).
func TestAcceptRuleRefuses(t *testing.T) {
	gate := AcceptJob{Labels: map[string]string{"lkland": "gate", "lkland.side": "walls"}, Owner: Owner{Kind: OwnerAgent, ID: "lkland:gx10"}}
	plain := AcceptJob{Owner: Owner{Kind: OwnerHuman, ID: "me"}}
	named := AcceptJob{Node: "laptop"}
	ci := AcceptJob{Owner: Owner{Kind: OwnerCI, ID: "build"}}
	cases := []struct {
		rule AcceptRule
		job  AcceptJob
		want string
	}{
		{AcceptRule{}, gate, ""},
		{AcceptRule{Refuse: []string{"lkland=gate"}}, gate, "laptop does not take jobs with lkland=gate (its accept.refuse)"},
		{AcceptRule{Refuse: []string{"lkland=gate"}}, plain, ""},
		{AcceptRule{Refuse: []string{"lkland"}}, gate, "laptop does not take jobs with lkland (its accept.refuse)"},
		{AcceptRule{Refuse: []string{"lkland=other"}}, gate, ""},
		{AcceptRule{Refuse: []string{"owner:ci"}}, ci, "laptop does not take jobs with owner:ci (its accept.refuse)"},
		{AcceptRule{Refuse: []string{"owner:lkland:gx10"}}, gate, "laptop does not take jobs with owner:lkland:gx10 (its accept.refuse)"},
		{AcceptRule{Take: []string{"small", "owner:human"}}, plain, ""},
		{AcceptRule{Take: []string{"small"}}, gate, "laptop takes only jobs with small (its accept.take)"},
		{AcceptRule{PinnedOnly: true}, plain, "laptop takes only jobs that name it (kran run -n laptop; its accept.pinned_only)"},
		{AcceptRule{PinnedOnly: true}, named, ""},
		{AcceptRule{PinnedOnly: true, Refuse: []string{"lkland=gate"}}, AcceptJob{Node: "laptop", Labels: gate.Labels}, "laptop does not take jobs with lkland=gate (its accept.refuse)"},
	}
	for i, c := range cases {
		if got := c.rule.Refuses("laptop", c.job); got != c.want {
			t.Errorf("%d: %+v on %+v: %q, want %q", i, c.rule, c.job, got, c.want)
		}
	}
	var nilRule *AcceptRule
	if nilRule.Refuses("x", gate) != "" || !nilRule.Empty() || nilRule.Summary() != "" {
		t.Fatal("a nil rule takes everything")
	}
	r := AcceptRule{PinnedOnly: true, Refuse: []string{"lkland=gate"}, Take: []string{"a", "b"}}
	if s := r.Summary(); s != "takes only jobs that name it; takes only a or b; refuses lkland=gate" {
		t.Fatal(s)
	}
	if (&AcceptRule{Refuse: []string{"owner:ci"}}).NeedsJobFacts() || !(&AcceptRule{Refuse: []string{"x"}}).NeedsJobFacts() || !(&AcceptRule{PinnedOnly: true}).NeedsJobFacts() {
		t.Fatal("NeedsJobFacts")
	}
}
