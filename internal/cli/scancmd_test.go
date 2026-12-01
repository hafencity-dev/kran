package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestScanExplainPrintsTheStepsAndNeedsNoDaemon(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	a := &App{In: os.Stdin, Out: &out, Err: &errOut, Env: func() []string { return nil }}
	if code := a.Execute(context.Background(), []string{"scan", "--explain", dir}); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	for _, want := range []string{"(no git)", "list ", "1 paths", "1 files and 0 links in 0 directories", "before hashing"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if code := a.Execute(context.Background(), []string{"scan", dir}); code != 2 {
		t.Errorf("without --explain: exit %d, want 2", code)
	}
}
