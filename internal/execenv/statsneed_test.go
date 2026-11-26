package execenv

import "testing"

// statsNeed (SPEC §6.3): a container's need is its usage less all of its
// page cache on the file LRUs, by cgroup v2 or v1 keys; without them there
// is no figure.
func TestStatsNeed(t *testing.T) {
	const g = int64(1) << 30
	for _, tc := range []struct {
		name  string
		usage int64
		st    map[string]int64
		want  int64
		ok    bool
	}{
		{"cgroup v2", 6 * g, map[string]int64{"anon": 4 * g, "active_file": g / 2, "inactive_file": g + g/2}, 4 * g, true},
		{"cgroup v1", 6 * g, map[string]int64{"total_active_file": g, "total_inactive_file": g}, 4 * g, true},
		{"no file LRUs", 6 * g, map[string]int64{"anon": g}, 0, false},
		{"more cache than usage", g, map[string]int64{"active_file": g, "inactive_file": g}, 0, true},
	} {
		got, ok := statsNeed(tc.usage, tc.st)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%s: %d %v, want %d %v", tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

// A job's need replaces its exact peak only where a sample told page cache
// apart (review 3): a macOS process tree keeps its exact peak.
func TestSampledNeedOnlyWhereCacheWasSplit(t *testing.T) {
	s := &supervisor{needPeak: 3 << 30}
	if got := s.sampledNeed(); got != 0 {
		t.Fatalf("need %d without a split sample, want 0 (the exact peak stands)", got)
	}
	s.cacheSplit = true
	if got := s.sampledNeed(); got != 3<<30 {
		t.Fatalf("need %d with a split sample, want 3 GiB", got)
	}
}
