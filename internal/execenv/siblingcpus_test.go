package execenv

import (
	"encoding/json"
	"strings"
	"testing"
)

// A container a job creates through the proxy runs on the job's CPU pool
// (cpuset) too; a create naming CPUs keeps those in the pool (the
// narrower); CPUs all outside the pool, or an unreadable list, get the
// pool. Nothing else changes: no ceiling, no memory cap.
func TestSiblingGetsThePoolsCPUs(t *testing.T) {
	hcOf := func(t *testing.T, out []byte) map[string]json.RawMessage {
		t.Helper()
		var top map[string]json.RawMessage
		if err := json.Unmarshal(out, &top); err != nil {
			t.Fatal(err)
		}
		var hc map[string]json.RawMessage
		json.Unmarshal(top["HostConfig"], &hc)
		return hc
	}
	cpus := func(hc map[string]json.RawMessage) string {
		var s string
		json.Unmarshal(hc["CpusetCpus"], &s)
		return s
	}
	for _, c := range []struct{ name, body, want string }{
		{"no HostConfig", `{"Image":"postgres:17"}`, "8-23"},
		{"no cpuset asked", `{"Image":"x","HostConfig":{"Memory":0}}`, "8-23"},
		{"inside the pool: kept", `{"Image":"x","HostConfig":{"CpusetCpus":"10-11"}}`, "10-11"},
		{"partly outside: the narrower", `{"Image":"x","HostConfig":{"CpusetCpus":"4-9"}}`, "8-9"},
		{"all outside: the pool", `{"Image":"x","HostConfig":{"CpusetCpus":"0-3"}}`, "8-23"},
		{"unreadable: the pool", `{"Image":"x","HostConfig":{"CpusetCpus":"x"}}`, "8-23"},
		{"a container that outlives the job is not pinned", `{"Image":"postgres","HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}}}`, ""},
		{"a list kran will not expand: the pool", `{"Image":"x","HostConfig":{"CpusetCpus":"0-2147483647"}}`, "8-23"},
		{"a list repeating its ranges: the pool", `{"Image":"x","HostConfig":{"CpusetCpus":"` + strings.Repeat("0-4095,", 1000) + `0"}}`, "8-23"},
	} {
		out, _, err := rewriteCreateSet(nil, 1000, "0hqjob1", "8-23", "", []byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		hc := hcOf(t, out)
		if got := cpus(hc); got != c.want {
			t.Errorf("%s: CpusetCpus %q, want %q", c.name, got, c.want)
		}
		for _, k := range []string{"NanoCpus", "CpuQuota", "CpuPeriod", "Memory"} {
			if _, ok := hc[k]; ok && !strings.Contains(c.body, k) {
				t.Errorf("%s: %s was set; only the cpuset may be", c.name, k)
			}
		}
	}
	// A spelling Docker would read as CpusetCpus but kran would not is
	// refused, as for the score's keys.
	if _, _, err := rewriteCreateSet(nil, 0, "0hqjob1", "8-23", "", []byte(`{"Image":"x","HostConfig":{"cpusetCpus":"0-23"}}`)); err == nil {
		t.Fatal("a folded spelling of CpusetCpus passed")
	}
	if _, _, err := rewriteCreateSet(nil, 0, "0hqjob1", "8-23", "", []byte(`{"Image":"x","HostConfig":{"CpusetCpus":"0-1","CpusetCpus":"0-23"}}`)); err == nil {
		t.Fatal("CpusetCpus given twice passed")
	}
	// Without a pool nothing about CPUs changes.
	out, _, err := rewriteCreateSet(nil, 1000, "0hqjob1", "", "", []byte(`{"Image":"x","HostConfig":{"CpusetCpus":"0-3"}}`))
	if err != nil || cpus(hcOf(t, out)) != "0-3" {
		t.Fatalf("no pool: %s %v", out, err)
	}
	if proxyCPUSet("23,8-22") != "8-23" || proxyCPUSet("") != "" || proxyCPUSet("x") != "" {
		t.Fatal("KRAN_INIT_CPUSET is not read as a CPU list")
	}
}
