package proto

import "testing"

// TestAcceptRuleRefuses: terms over labels and owners, pinned_only, and
// the sentences (SPEC §6.11).
func TestAcceptRuleRefuses(t *testing.T) {
	labelled := AcceptJob{Labels: map[string]string{"class": "ci", "step": "lint"}, Owner: Owner{Kind: OwnerAgent, ID: "runner:host1"}}
	plain := AcceptJob{Owner: Owner{Kind: OwnerHuman, ID: "me"}}
	named := AcceptJob{Node: "laptop"}
	ciOwner := AcceptJob{Owner: Owner{Kind: OwnerCI, ID: "build"}}
	namedCI := AcceptJob{Owner: Owner{Kind: OwnerHuman, ID: "me", Name: "ci"}}
	cases := []struct {
		rule AcceptRule
		job  AcceptJob
		want string
	}{
		{AcceptRule{}, labelled, ""},
		{AcceptRule{Refuse: []string{"class=ci"}}, labelled, "laptop does not take jobs with class=ci (its accept.refuse)"},
		{AcceptRule{Refuse: []string{"class=ci"}}, plain, ""},
		{AcceptRule{Refuse: []string{"class"}}, labelled, "laptop does not take jobs with class (its accept.refuse)"},
		{AcceptRule{Refuse: []string{"class=other"}}, labelled, ""},
		{AcceptRule{Refuse: []string{"owner:ci"}}, ciOwner, "laptop does not take jobs with owner:ci (its accept.refuse)"},
		// Only kind and ID count, never the display name (review A, F4).
		{AcceptRule{Refuse: []string{"owner:ci"}}, namedCI, ""},
		{AcceptRule{Take: []string{"owner:ci"}}, namedCI, "laptop takes only jobs with owner:ci (its accept.take)"},
		{AcceptRule{Refuse: []string{"owner:runner:host1"}}, labelled, "laptop does not take jobs with owner:runner:host1 (its accept.refuse)"},
		{AcceptRule{Take: []string{"small", "owner:human"}}, plain, ""},
		{AcceptRule{Take: []string{"small"}}, labelled, "laptop takes only jobs with small (its accept.take)"},
		{AcceptRule{PinnedOnly: true}, plain, "laptop takes only jobs that name it (kran run -n laptop; its accept.pinned_only)"},
		{AcceptRule{PinnedOnly: true}, named, ""},
		{AcceptRule{PinnedOnly: true, Refuse: []string{"class=ci"}}, AcceptJob{Node: "laptop", Labels: labelled.Labels}, "laptop does not take jobs with class=ci (its accept.refuse)"},
	}
	for i, c := range cases {
		if got := c.rule.Refuses("laptop", c.job); got != c.want {
			t.Errorf("%d: %+v on %+v: %q, want %q", i, c.rule, c.job, got, c.want)
		}
	}
	var nilRule *AcceptRule
	if nilRule.Refuses("x", labelled) != "" || !nilRule.Empty() || nilRule.Summary() != "" {
		t.Fatal("a nil rule takes everything")
	}
	r := AcceptRule{PinnedOnly: true, Refuse: []string{"class=ci"}, Take: []string{"a", "b"}}
	if s := r.Summary(); s != "takes only jobs that name it; takes only a or b; refuses class=ci" {
		t.Fatal(s)
	}
	if (&AcceptRule{Refuse: []string{"owner:ci"}}).NeedsJobFacts() || !(&AcceptRule{Refuse: []string{"x"}}).NeedsJobFacts() || !(&AcceptRule{PinnedOnly: true}).NeedsJobFacts() {
		t.Fatal("NeedsJobFacts")
	}
}
