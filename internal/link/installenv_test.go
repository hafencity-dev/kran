package link

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The install variables come from the forced command that runs the linked
// binary `serve --stdio`: this machine's key's entry first, else the only
// such entry; entries that disagree, another binary, a foreign command or
// one with shell expansions say nothing.
func TestInstallEnvFromKeys(t *testing.T) {
	const kran = "/Users/u/kran-temp/bin/kran"
	env := map[string]string{"KRAN_CONFIG_DIR": "/Users/u/kran-temp/config", "KRAN_STATE_DIR": "/Users/u/kran temp/state", "KRAN_RUNTIME_DIR": "/Users/u/it's/run"}
	mine := PeerKeyLineEnv(kran, "gx10", "ssh-ed25519 AAAAmine kran@gx10", "", env)
	other := PeerKeyLineEnv(kran, "mini", "ssh-ed25519 AAAAother kran@mini", "", map[string]string{"KRAN_CONFIG_DIR": "/elsewhere"})
	if mine == "" || other == "" {
		t.Fatal("no key lines")
	}
	keys := strings.Join([]string{
		"ssh-ed25519 AAAAplain user@laptop",
		`command="/usr/local/bin/other serve --stdio",restrict ssh-ed25519 AAAAx kran@x`,
		other, mine, "",
	}, "\n")
	got, own := installEnvFromKeys(keys, kran, "ssh-ed25519 AAAAmine kran@gx10")
	if !sameEnv(got, env) || !own {
		t.Fatalf("this machine's entry: %v, want %v", got, env)
	}
	if got, _ := installEnvFromKeys(keys, kran, "ssh-ed25519 AAAAunknown x"); got != nil {
		t.Fatalf("two entries that disagree, none of them this machine's: %v, want nil", got)
	}
	if got, own := installEnvFromKeys(mine+"\n", kran, ""); !sameEnv(got, env) || own {
		t.Fatalf("the only entry: %v", got)
	}
	if got, _ := installEnvFromKeys(mine+"\n", "/other/kran", ""); got != nil {
		t.Fatalf("another binary: %v", got)
	}
	plain := PeerKeyLine(kran, "gx10", "ssh-ed25519 AAAAmine kran@gx10", "")
	if got, _ := installEnvFromKeys(plain, kran, "ssh-ed25519 AAAAmine kran@gx10"); got != nil {
		t.Fatalf("a normal install: %v, want nil", got)
	}
	expand := `command="env KRAN_STATE_DIR=$HOME/x ` + kran + ` serve --stdio",restrict ssh-ed25519 AAAAmine kran@gx10`
	if got, _ := installEnvFromKeys(expand, kran, "ssh-ed25519 AAAAmine kran@gx10"); got != nil {
		t.Fatalf("an expansion: %v, want nil", got)
	}
	// This machine's entry runs another binary (a stale link record): it
	// says nothing, and another origin's entry for the linked binary does
	// not pick the install either (review).
	stale := PeerKeyLineEnv("/old/place/kran", "gx10", "ssh-ed25519 AAAAmine kran@gx10", "", env)
	if got, _ := installEnvFromKeys(stale+"\n"+other+"\n", kran, "ssh-ed25519 AAAAmine kran@gx10"); got != nil {
		t.Fatalf("our entry is stale: %v, want nil, not another origin's", got)
	}
}

// An upgrade whose link state does not carry the install's variables reads
// them from the node's forced command and runs every kran command with
// them: it finds the install's daemon and binary, as `kran serve` does
// (2026-11-29, a Mac whose kran runs with its own dirs: "its daemon runs
// nothing (not running) and restarting it failed").
func TestUpgradeUsesTheInstallEnvOfTheForcedCommand(t *testing.T) {
	w := newWorld(t)
	w.start(true)
	ctx := context.Background()
	if _, err := Link(ctx, w.opts); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.readFile(w.remoteAuthKeys()), "KRAN_STATE_DIR=") {
		t.Fatalf("the world's forced command carries no install variables: %s", w.readFile(w.remoteAuthKeys()))
	}
	// The link state as an older kran, or a hand-made install, left it.
	st, ok := readLinkState("devbox")
	if !ok {
		t.Fatal("no link state")
	}
	st.RemoteEnv = nil
	b, _ := json.Marshal(st)
	if err := os.WriteFile(linkStatePath("devbox"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	logf := filepath.Join(w.remoteEnv["KRAN_STATE_DIR"], "service.log")
	newSelf := filepath.Join(t.TempDir(), "kran")
	copyFile(t, w.self, newSelf)
	f, _ := os.OpenFile(newSelf, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("\nnew build")
	f.Close()
	res, err := Upgrade(ctx, "devbox", Options{Version: "1.2.3", SelfPath: newSelf, Runner: w.runner})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Installed || !res.Restarted {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(logf); strings.TrimSpace(string(b)) != "restart" {
		t.Fatalf("the install's own service was not restarted (its state dir's log %q)", b)
	}
	// The link recorded another install's config dir than this machine's
	// own forced command names: the forced command's whole set is used,
	// not a mix of the two (review).
	st.RemoteEnv = map[string]string{"KRAN_CONFIG_DIR": filepath.Join(t.TempDir(), "elsewhere")}
	b, _ = json.Marshal(st)
	if err := os.WriteFile(linkStatePath("devbox"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ = os.OpenFile(newSelf, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("!")
	f.Close()
	if res, err = Upgrade(ctx, "devbox", Options{Version: "1.2.3", SelfPath: newSelf, Runner: w.runner}); err != nil || !res.Restarted {
		t.Fatalf("%+v %v", res, err)
	}
	if b, _ := os.ReadFile(logf); strings.Count(string(b), "restart") != 2 {
		t.Fatalf("the forced command's install was not the one restarted (its log %q)", b)
	}
}
