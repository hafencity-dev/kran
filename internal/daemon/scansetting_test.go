package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/config"
)

// submit.scans_at_once reaches the daemon; absent or 0 is 2.
func TestScansAtOnceSetting(t *testing.T) {
	for _, c := range []struct {
		toml string
		want int
	}{{"", 2}, {"[submit]\nscans_at_once = 0\n", 2}, {"[submit]\nscans_at_once = 5\n", 5}, {"[submit]\nscans_at_once = 1\n", 1}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(c.toml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadNodeConfig(dir)
		if err != nil || cfg.scanSlots() != c.want {
			t.Errorf("%q: %d scans at once (%v), want %d", c.toml, cfg.scanSlots(), err, c.want)
		}
	}
	// A config kran writes names the key only when it is set: an older
	// build refuses a key it does not know.
	for _, n := range []int{0, 3} {
		saved := filepath.Join(t.TempDir(), "config.toml")
		c := config.Defaults()
		c.Submit.ScansAtOnce = n
		if err := config.Save(saved, &c); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(saved)
		if err != nil || strings.Contains(string(b), "scans_at_once") != (n != 0) {
			t.Errorf("set to %d, the file written holds (%v):\n%s", n, err, b)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[submit]\nscans_at_once = -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadNodeConfig(dir); err == nil {
		t.Error("a negative setting loads")
	}
}
