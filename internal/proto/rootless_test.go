package proto

import "testing"

// Only an "ok" reading offers the need; nil (not opted in, an older node),
// "blocked" and "unknown" do not, and only "unknown" may still come
// (SPEC §6.15).
func TestRootlessEngineOffers(t *testing.T) {
	for _, c := range []struct {
		r              *RootlessEngine
		offers, coming bool
	}{
		{nil, false, false},
		{&RootlessEngine{State: RootlessOK}, true, false},
		{&RootlessEngine{State: RootlessBlocked, Why: "userns: x"}, false, false},
		{&RootlessEngine{State: RootlessUnknown}, false, true},
		{&RootlessEngine{}, false, false},
	} {
		if c.r.Offers() != c.offers || c.r.Pending() != c.coming {
			t.Errorf("%+v: offers %t pending %t", c.r, c.r.Offers(), c.r.Pending())
		}
	}
	if !(Requirements{Needs: []string{NeedRootlessEngine}}).Has(NeedRootlessEngine) {
		t.Fatal("Has")
	}
	caps := Capabilities()
	if caps[len(caps)-1] != NeedCapability(NeedRootlessEngine) || NeedCapability(NeedRootlessEngine) != "needs.rootless-engine" {
		t.Fatalf("capabilities %v", caps)
	}
}
