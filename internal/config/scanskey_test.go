package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Setting submit.scans_at_once pins a machine to this version or newer (an
// older daemon does not start on a key it does not know, SPEC §5), so only
// its owner writes it: nothing kran ships may. The key, and the Go field
// ScansAtOnce that holds it (a setup step, a doctor fix or an installer
// helper could set the field and Save would write the key without naming
// it), are named in the code that declares, checks and reads them, and
// nowhere else; and no code kran ships assigns the field, also there.
func TestNothingKranShipsWritesOrAdvisesTheScansSetting(t *testing.T) {
	const key, field = "scans_at_once", "ScansAtOnce"
	// An assignment to the field (`x.ScansAtOnce = 2`, `+=`, `++`), or a
	// composite literal that sets it, other than the daemon's own copy of
	// what it read (internal/daemon/config.go, NodeConfig).
	assign := regexp.MustCompile(`\.` + field + `\s*(=[^=]|\+=|-=|\+\+)`)
	literal := regexp.MustCompile(`\b` + field + `\s*:`)
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "install.sh")); err != nil {
		t.Fatalf("not the repository root: %v", err)
	}
	var named, fieldNamed, writes []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "third_party" || name == "docs") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".md") {
			return nil
		}
		switch filepath.Ext(name) {
		case ".go", ".sh", ".toml", ".yml", ".yaml", ".mk", ".ts", ".tsx", ".js", ".service", ".plist", "":
		default:
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.Contains(string(b), key) {
			named = append(named, rel)
		}
		if strings.Contains(string(b), field) {
			fieldNamed = append(fieldNamed, rel)
		}
		if assign.Match(b) || (literal.Match(b) && rel != "internal/daemon/config.go") {
			writes = append(writes, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"internal/config/config.go", "internal/daemon/config.go", "internal/workspace/scanqueue.go"}
	slices.Sort(named)
	if !slices.Equal(named, want) {
		t.Errorf("%s is named in %v, want only %v: setting it pins a machine to this version, so no installer, setup step or doctor fix line may write or advise it", key, named, want)
	}
	wantField := []string{"internal/config/config.go", "internal/daemon/config.go"}
	slices.Sort(fieldNamed)
	if !slices.Equal(fieldNamed, wantField) {
		t.Errorf("the field %s is named in %v, want only %v: a setup step, doctor fix or installer that sets it makes Save write %s", field, fieldNamed, wantField, key)
	}
	if len(writes) > 0 {
		t.Errorf("%v set the field %s: only the machine's owner may set %s", writes, field, key)
	}
}

// A config kran rewrites keeps a value its owner set and adds none.
func TestAKranWriteNeverAddsTheScansSetting(t *testing.T) {
	for _, c := range []struct {
		was  string
		want bool
	}{
		{"", false},
		{"[submit]\nprefer = \"auto\"\n", false},
		{"[submit]\nscans_at_once = 3\n", true},
	} {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte(c.was), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SetName(p, "box"); err != nil { // kran setup --name
			t.Fatal(err)
		}
		if err := Update(p, func(cfg *Config) error { cfg.Accept.MaxJobs = 1; return nil }); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(p)
		if err != nil || strings.Contains(string(b), "scans_at_once") != c.want {
			t.Errorf("written from %q (%v):\n%s", c.was, err, b)
		}
		if got, err := Load(p); err != nil || c.want && got.Submit.ScansAtOnce != 3 {
			t.Errorf("loaded: %+v, %v", got, err)
		}
	}
}
