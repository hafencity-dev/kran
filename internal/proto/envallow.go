package proto

import (
	"sort"
	"strings"
)

// A machine's accept.env_allow (SPEC §6.5, §6.11) lists the forwarded
// variable names it lets into the jobs of other machines: a name, or a
// prefix ending in "*" ("MYAPP_*"). Every other forwarded name is dropped
// on that machine before the job starts, except kran's own (KeptEnv). An
// empty list keeps everything (the default).

// ValidEnvPattern reports whether p is a name or a "PREFIX*" pattern.
func ValidEnvPattern(p string) bool {
	name := strings.TrimSuffix(p, "*")
	if name == "" && p != "*" {
		return false
	}
	if strings.Contains(name, "*") {
		return false
	}
	for i, r := range name {
		if !(r == '_' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// KeptEnv reports the names an allow-list never drops: kran's own
// (KRAN_*, which kran sets for the job, such as KRAN_ATTEMPT and
// KRAN_OWNER) and the ones every client forwards whatever its filter says
// (the terminal, the locale, the time zone, CI).
func KeptEnv(name string) bool {
	switch name {
	case "TERM", "COLORTERM", "NO_COLOR", "FORCE_COLOR", "CI", "LANG", "TZ":
		return true
	}
	return strings.HasPrefix(name, "KRAN_") || strings.HasPrefix(name, "LC_")
}

// EnvAllowed reports whether name passes the allow-list (an empty list
// allows every name).
func EnvAllowed(name string, allow []string) bool {
	if len(allow) == 0 || KeptEnv(name) {
		return true
	}
	for _, p := range allow {
		if pre, ok := strings.CutSuffix(p, "*"); ok {
			if strings.HasPrefix(name, pre) {
				return true
			}
		} else if name == p {
			return true
		}
	}
	return false
}

// FilterEnvAllow returns env without the names the allow-list drops, and
// those names, sorted. env itself is not changed.
func FilterEnvAllow(env map[string]string, allow []string) (map[string]string, []string) {
	if len(allow) == 0 || len(env) == 0 {
		return env, nil
	}
	out := make(map[string]string, len(env))
	var dropped []string
	for k, v := range env {
		if EnvAllowed(k, allow) {
			out[k] = v
		} else {
			dropped = append(dropped, k)
		}
	}
	sort.Strings(dropped)
	return out, dropped
}
