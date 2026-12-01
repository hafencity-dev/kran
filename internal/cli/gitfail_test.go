package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// A repository git cannot read ends `kran run` with kran's own code before
// anything is asked of the daemon: nothing is synced and nothing runs, here
// or elsewhere, and no file list is built.
func TestRunExits125AndSyncsNothingWhenGitCannotReadTheRepository(t *testing.T) {
	for _, c := range []struct {
		name string
		git  string // the script in git's place, "" for no git at all
		want string
		args []string
	}{
		{"dubious ownership", `echo "fatal: detected dubious ownership in repository at '/w'" >&2; exit 128`, "dubious ownership", nil},
		{"dubious ownership, --local", `echo "fatal: detected dubious ownership in repository at '/w'" >&2; exit 128`, "dubious ownership", []string{"--local"}},
		{"dubious ownership, --print-spec", `echo "fatal: detected dubious ownership in repository at '/w'" >&2; exit 128`, "dubious ownership", []string{"--print-spec"}},
		{"no git binary", "", "executable file not found", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("GIT_DIR", "")
			os.Unsetenv("GIT_DIR")
			t.Setenv("KRAN_CONFIG_DIR", t.TempDir())
			root := t.TempDir()
			sub := filepath.Join(root, "sub")
			ran := filepath.Join(sub, "ran")
			for _, d := range []string{filepath.Join(root, ".git"), sub} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			bin := t.TempDir()
			asked := filepath.Join(bin, "asked")
			if c.git != "" {
				script := "#!/bin/sh\necho \"$*\" >> '" + asked + "'\n" + c.git + "\n"
				if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			touch, err := exec.LookPath("touch")
			if err != nil {
				t.Skip("no touch")
			}
			t.Setenv("PATH", bin)
			t.Chdir(sub)
			var out, errOut bytes.Buffer
			dialed := false
			a := &App{In: os.Stdin, Out: &out, Err: &errOut, Env: os.Environ,
				Dial: func(context.Context) (client.Client, error) {
					dialed = true
					return nil, errors.New("no daemon in this test")
				}}
			args := append(append([]string{"run"}, c.args...), "--", touch, ran)
			code := a.Execute(context.Background(), args)
			if code != proto.ExitInfra {
				t.Errorf("exit %d, want %d: %s", code, proto.ExitInfra, errOut.String())
			}
			if dialed {
				t.Error("the daemon was asked")
			}
			if _, err := os.Stat(ran); err == nil {
				t.Error("the command ran")
			}
			for _, want := range []string{"nothing was synced and nothing ran", c.want, "workspace "} {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("stderr %q lacks %q", errOut.String(), want)
				}
			}
			if b, _ := os.ReadFile(asked); strings.Contains(string(b), "ls-files") {
				t.Errorf("a file list was built: %s", b)
			}
		})
	}
}
