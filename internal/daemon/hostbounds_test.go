package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

// runtime.job_spool_budget and runtime.blob_cap reach the node's config:
// "0" turns the spool bound off (below zero), unset keeps the default (0).
func TestHostBoundsFromConfig(t *testing.T) {
	for _, c := range []struct {
		toml          string
		budget, blobs int64
	}{
		{"", 0, 0},
		{"[runtime]\njob_spool_budget = \"2GiB\"\nblob_cap = \"6GiB\"\n", 2 << 30, 6 << 30},
		{"[runtime]\njob_spool_budget = \"0\"\n", -1, 0},
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(c.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		nc, err := loadNodeConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if nc.JobSpoolBudget != c.budget || nc.BlobCap != c.blobs {
			t.Errorf("%q: budget %d, blob cap %d", c.toml, nc.JobSpoolBudget, nc.BlobCap)
		}
	}
}
