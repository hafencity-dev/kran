package workspace

import (
	"strings"
	"testing"
)

// RerunEvictedFor (SPEC §6.1 step 8): a false in any matching rule wins,
// else a true in any matching rule, else the file's rerun_evicted.
func TestRerunEvictedForEveryMatchingRuleCounts(t *testing.T) {
	yes, no := true, false
	prefix := func(p, s string) bool { return strings.HasPrefix(s, strings.TrimSuffix(p, "*")) }
	for _, tc := range []struct {
		name string
		pc   *ProjectConfig
		cmd  string
		want bool
	}{
		{"nothing said", &ProjectConfig{}, "go test", false},
		{"the file", &ProjectConfig{RerunEvicted: true}, "go test", true},
		{"a later exclusion", &ProjectConfig{RerunEvicted: true, Rules: []Rule{{Match: "*"}, {Match: "./deploy*", RerunEvicted: &no}}}, "./deploy prod", false},
		{"an earlier exclusion", &ProjectConfig{Rules: []Rule{{Match: "./deploy*", RerunEvicted: &no}, {Match: "*", RerunEvicted: &yes}}}, "./deploy prod", false},
		{"a rule opts in", &ProjectConfig{Rules: []Rule{{Match: "go test*", RerunEvicted: &yes}}}, "go test ./...", true},
		{"no file", nil, "go test", false},
	} {
		if got := tc.pc.RerunEvictedFor(tc.cmd, prefix); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
