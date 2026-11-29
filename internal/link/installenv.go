package link

import (
	"context"
	"strings"
)

// The environment of a linked machine's kran install, as its own forced
// command gives it (SPEC §11, kran upgrade). A development install beside a
// real one (its own KRAN_CONFIG_DIR, KRAN_STATE_DIR, KRAN_RUNTIME_DIR,
// KRAN_CACHE_DIR, KRAN_NAMESPACE) is reached over the link through
// `env K='v' … <kran> serve --stdio --peer <origin>` (PeerKeyLineEnv), but
// an upgrade runs its other kran commands over plain ssh. Without those
// variables `kran version` there looks for the default install's daemon
// and says it is not running, and `kran service restart` restarts nothing
// of that install, though the install's own daemon runs the new version
// (2026-11-29, macbook-temp: "its daemon runs nothing (not running) and
// restarting it failed", while it ran 0.1.12-264 with its jobs). The
// upgrade therefore reads the variables from the forced command the node
// keeps for this machine's key and runs every kran command with them.

// installEnvFromKeys returns the install variables of the forced command in
// keys (an authorized_keys file) that runs kranPath `serve --stdio`, and
// whether they are those of pubKey's entry (this machine's kran key). When
// a line carries this machine's key, only that entry speaks: a stale or
// unreadable one says nothing rather than letting another origin's entry
// pick the install. Without it, the only such entry speaks; entries that
// disagree, or a command without install variables, say nothing (nil).
func installEnvFromKeys(keys, kranPath, pubKey string) (env map[string]string, own bool) {
	blob := ""
	if f := strings.Fields(pubKey); len(f) >= 2 {
		blob = f[1]
	}
	var mine, any map[string]string
	ours := false
	n := 0
	for _, line := range strings.Split(keys, "\n") {
		al, ok := parseAuthLine(line)
		if !ok {
			continue
		}
		if blob != "" && al.blob == blob {
			ours = true
		}
		if !al.isKran() {
			continue
		}
		e, exe, ok := forcedInstall(al.opts)
		if !ok || exe != kranPath {
			continue
		}
		if blob != "" && al.blob == blob {
			mine = e
		}
		if n == 0 || sameEnv(any, e) {
			any = e
		} else {
			any = nil // two entries for this binary that disagree: say nothing
		}
		n++
	}
	if ours {
		return nonEmpty(mine), mine != nil
	}
	return nonEmpty(any), false
}

// forcedInstall reads the command="…" option of an authorized_keys entry:
// the install variables of its `env K='v' …` prefix and the kran binary it
// runs `serve --stdio` with.
func forcedInstall(opts string) (env map[string]string, exe string, ok bool) {
	cmd, ok := commandOption(opts)
	if !ok {
		return nil, "", false
	}
	words, ok := shellWords(cmd)
	if !ok || len(words) < 3 {
		return nil, "", false
	}
	i := 0
	if words[0] == "env" {
		i = 1
		for ; i < len(words); i++ {
			k, v, isKV := strings.Cut(words[i], "=")
			if !isKV || k == "" || strings.ContainsAny(k, "/ ") {
				break
			}
			if isInstallVar(k) {
				if env == nil {
					env = map[string]string{}
				}
				env[k] = v
			}
		}
	}
	if len(words) < i+3 || words[i+1] != "serve" || words[i+2] != "--stdio" {
		return nil, "", false
	}
	return env, words[i], true
}

func isInstallVar(k string) bool {
	for _, v := range installEnv {
		if k == v {
			return true
		}
	}
	return false
}

// commandOption returns the unescaped value of command="…" in opts.
func commandOption(opts string) (string, bool) {
	i := strings.Index(opts, `command="`)
	if i < 0 {
		return "", false
	}
	s := opts[i+len(`command="`):]
	var b strings.Builder
	for j := 0; j < len(s); j++ {
		switch c := s[j]; {
		case c == '\\' && j+1 < len(s) && s[j+1] == '"':
			b.WriteByte('"')
			j++
		case c == '"':
			return b.String(), true
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// shellWords splits a command the way the shell sshd runs it would, for
// the forms kran writes: plain words, single quotes (shq, with '\” for a
// quote) and double quotes without expansions. false for anything else
// ($, `, a backslash outside quotes), which kran never writes.
func shellWords(s string) ([]string, bool) {
	var out []string
	var cur strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ' || c == '\t':
			if in {
				out = append(out, cur.String())
				cur.Reset()
				in = false
			}
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			in = true
		case c == '\\' && i+1 < len(s) && s[i+1] == '\'':
			cur.WriteByte('\'')
			i++
			in = true
		case c == '"':
			j := strings.IndexByte(s[i+1:], '"')
			if j < 0 || strings.ContainsAny(s[i+1:i+1+j], "$`\\") {
				return nil, false
			}
			cur.WriteString(s[i+1 : i+1+j])
			i += j + 1
			in = true
		case c == '$' || c == '`' || c == '\\' || c == ';' || c == '|' || c == '&':
			return nil, false
		default:
			cur.WriteByte(c)
			in = true
		}
	}
	if in {
		out = append(out, cur.String())
	}
	return out, true
}

func sameEnv(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func nonEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

// readInstallEnv asks the node for its authorized_keys and returns what
// installEnvFromKeys reads there (nil: none, or the file cannot be read).
func (c *sshClient) readInstallEnv(ctx context.Context, kranPath, pubKey string) (map[string]string, bool) {
	out, err := c.run(ctx, `cat "$HOME/.ssh/authorized_keys" 2>/dev/null; exit 0`, nil)
	if err != nil {
		return nil, false
	}
	return installEnvFromKeys(string(out), kranPath, pubKey)
}
