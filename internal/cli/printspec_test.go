package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// `kran run --print-spec` (SPEC §6.1): what kran would run for a command in
// a directory, as JSON, without the daemon (App.Dial is nil here: a dial
// would panic) and without running anything.

func printSpecOf(t *testing.T, dir string, env []string, args ...string) (map[string]any, string, int) {
	t.Helper()
	var out, errb bytes.Buffer
	a := &App{Out: &out, Err: &errb, Env: func() []string { return env }}
	code := a.Execute(context.Background(), append([]string{"run", "--print-spec", "--dir", dir, "--"}, args...))
	if code != 0 {
		return nil, errb.String(), code
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out.String())
	}
	return m, out.String(), 0
}

func treeWith(t *testing.T, kranToml string) string {
	t.Helper()
	dir := t.TempDir()
	if kranToml != "" {
		if err := os.WriteFile(filepath.Join(dir, ".kran.toml"), []byte(kranToml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// withoutWhere drops the part that names the tree and the machine.
func withoutWhere(m map[string]any) map[string]any {
	c := map[string]any{}
	for k, v := range m {
		if k != "where" {
			c[k] = v
		}
	}
	return c
}

// TestPrintSpecComparesTwoTrees: two trees with the same .kran.toml print
// the same spec but for where they are; a change that touches the command
// (its rule's memory) shows; a change to a rule the command does not match
// does not.
func TestPrintSpecComparesTwoTrees(t *testing.T) {
	t.Setenv("KRAN_CONFIG_DIR", t.TempDir())
	env := []string{"PATH=/usr/bin:/bin", "FOO=1"}
	base := "[sync]\ninclude = [\"gen/**\"]\n[env]\nset = { MODE = \"ci\" }\n[setup]\nrun = \"make deps\"\nkey = [\"deps.lock\"]\n" +
		"[[rule]]\nmatch = \"make check*\"\ncpus = 4\nmem = \"6G\"\n[[rule]]\nmatch = \"make docs*\"\nmem = \"2G\"\n"
	a, _, _ := printSpecOf(t, treeWith(t, base), env, "make", "check")
	b, _, _ := printSpecOf(t, treeWith(t, base), env, "make", "check")
	if !reflect.DeepEqual(withoutWhere(a), withoutWhere(b)) {
		t.Fatalf("same .kran.toml, different specs:\n%v\n%v", a, b)
	}
	if a["format"] != float64(PrintedSpecFormat) || a["setup_from"] != ".kran.toml" || a["project_config"] != true {
		t.Fatalf("spec %v", a)
	}
	req := a["requirements"].(map[string]any)
	if req["cpus"] != float64(4) || req["mem"] != float64(6<<30) {
		t.Fatalf("requirements %v", req)
	}
	if r := a["rule"].(map[string]any); r["index"] != float64(0) || r["match"] != "make check*" {
		t.Fatalf("rule %v", r)
	}
	other, _, _ := printSpecOf(t, treeWith(t, strings.Replace(base, "mem = \"2G\"", "mem = \"3G\"", 1)), env, "make", "check")
	if !reflect.DeepEqual(withoutWhere(a), withoutWhere(other)) {
		t.Fatal("a change to a rule the command does not match changed its spec")
	}
	bigger, _, _ := printSpecOf(t, treeWith(t, strings.Replace(base, "mem = \"6G\"", "mem = \"8G\"", 1)), env, "make", "check")
	if reflect.DeepEqual(withoutWhere(a), withoutWhere(bigger)) {
		t.Fatal("a change to the command's own rule did not show")
	}
	plain, _, _ := printSpecOf(t, treeWith(t, ""), env, "make", "check")
	if plain["rule"] != nil || plain["project_config"] != false || plain["setup"] != nil {
		t.Fatalf("a tree without .kran.toml: %v", plain)
	}
}

// TestPrintSpecNamesEnvNotValues: what .kran.toml sets is printed with its
// values (the tree's own content); what the caller's environment forwards
// or drops as a secret is printed by name only.
func TestPrintSpecNamesEnvNotValues(t *testing.T) {
	t.Setenv("KRAN_CONFIG_DIR", t.TempDir())
	env := []string{"PATH=/usr/bin:/bin", "FOO=visible-value", "GITHUB_TOKEN=secret-value"}
	m, raw, code := printSpecOf(t, treeWith(t, "[env]\nset = { MODE = \"ci\" }\n"), env, "true")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, raw)
	}
	e := m["env"].(map[string]any)
	if !reflect.DeepEqual(e["forwarded"], []any{"FOO"}) || !reflect.DeepEqual(e["dropped"], []any{"GITHUB_TOKEN"}) ||
		e["set"].(map[string]any)["MODE"] != "ci" {
		t.Fatalf("env %v", e)
	}
	if strings.Contains(raw, "visible-value") || strings.Contains(raw, "secret-value") {
		t.Fatalf("a value of the caller's environment was printed:\n%s", raw)
	}
}

// TestPrintSpecDirNeedsPrintSpec: --dir only reads; it never runs a command
// elsewhere.
func TestPrintSpecDirNeedsPrintSpec(t *testing.T) {
	var out, errb bytes.Buffer
	a := &App{Out: &out, Err: &errb, Env: func() []string { return nil }}
	if code := a.Execute(context.Background(), []string{"run", "--dir", t.TempDir(), "--", "true"}); code != 2 || !strings.Contains(errb.String(), "--dir goes with --print-spec") {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}
