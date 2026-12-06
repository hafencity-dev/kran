package config

import (
	"os"
	"path/filepath"
	"testing"
)

// The opt-in to --needs rootless-engine is a file of its own beside
// config.toml, never a key of it: an older kran, which refuses unknown
// keys, starts with it in place (SPEC §6.15).
func TestRootlessOptInFile(t *testing.T) {
	dir := t.TempDir()
	if RootlessOptIn(dir) {
		t.Fatal("opted in without the file")
	}
	if err := os.WriteFile(filepath.Join(dir, RootlessOptInFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !RootlessOptIn(dir) {
		t.Fatal("the file is not read as the opt-in")
	}
	if RootlessOptInFile != "accept-rootless-engine" {
		t.Fatalf("the file is named %q; SPEC §6.15 and the rollout steps name accept-rootless-engine", RootlessOptInFile)
	}
}
