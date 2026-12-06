package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// accept.rootless_engine is read when its owner sets it, off when not, and
// kran never writes it by itself: an older kran refuses the key (SPEC
// §6.15).
func TestAcceptRootlessEngineKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte("[accept]\nrootless_engine = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil || !c.Accept.RootlessEngine {
		t.Fatalf("set: %+v %v", c.Accept.RootlessEngine, err)
	}
	q := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(q, []byte("[accept]\nreserve_cpus = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Update(q, func(*Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(q); strings.Contains(string(b), "rootless_engine") {
		t.Fatalf("written without its owner:\n%s", b)
	}
	if c, err := Load(q); err != nil || c.Accept.RootlessEngine {
		t.Fatalf("unset: %v %v", c.Accept.RootlessEngine, err)
	}
}
