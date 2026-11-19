package cli

import (
	"regexp"
	"sort"
	"strings"
)

var (
	hostEnvExact = map[string]bool{
		"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
		"PWD": true, "OLDPWD": true, "TMPDIR": true, "TMP": true, "TEMP": true,
		"DISPLAY": true, "GOROOT": true, "GOPATH": true, "GOCACHE": true,
		"GOMODCACHE": true, "GOTOOLCHAIN": true, "PNPM_HOME": true, "npm_config_cache": true,
	}
	hostEnvPrefix   = []string{"XDG_", "SSH_", "WAYLAND_", "DBUS_", "TERM_PROGRAM", "NVM_", "LD_", "DYLD_"}
	hostEnvSuffix   = []string{"_SOCK", "_SOCKET"}
	secretEnvPrefix = []string{"AWS_", "GH_", "GITHUB_", "ANTHROPIC_", "OPENAI_"}
	secretEnvRe     = regexp.MustCompile(`(?i)(TOKEN|SECRET|PASSWORD|PASSWD|PASSPHRASE|PRIVATE|CREDENTIAL|API_KEY|APIKEY|ACCESS_KEY|(^|_)AUTH(_|$))`)
	// keyMaterialRe: a name with KEY, KEK, P12, PEM or CERT as a whole
	// element (between underscores or at an end) names key material, such
	// as SIGNING_KEY_B64, BACKUP_KEK, APPLE_P12_B64 or CLIENT_CERT; a name
	// that only contains the letters (MONKEY, KEYBOARD_LAYOUT) does not.
	keyMaterialRe = regexp.MustCompile(`(?i)(^|_)(KEY|KEK|P12|PEM|CERT)(_|$)`)
	// gitConfigEnvRe: git's configuration in the environment, which can
	// carry credentials (an http.extraHeader). Dropped as one set: a
	// GIT_CONFIG_COUNT without its pairs makes every git command fail.
	gitConfigEnvRe = regexp.MustCompile(`^GIT_CONFIG_(COUNT|PARAMETERS|KEY_[0-9]+|VALUE_[0-9]+)$`)
	// urlCredRe finds a password in a URL value (postgres://u:pw@host).
	urlCredRe = regexp.MustCompile(`://[^/@\s]*:[^/@\s]*@`)
	// alwaysEnv is forwarded no matter what else matches.
	alwaysEnvExact  = map[string]bool{"TERM": true, "COLORTERM": true, "NO_COLOR": true, "FORCE_COLOR": true, "CI": true, "LANG": true, "TZ": true, "KRAN_OWNER": true}
	alwaysEnvPrefix = []string{"LC_"}
	// neverForward stays host-specific even when the user lists it: forwarding
	// these would break the target.
	neverForward = map[string]bool{"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "PWD": true, "OLDPWD": true, "TMPDIR": true, "SHELL": true}
)

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func hasAnySuffix(s string, suffixes []string) bool {
	for _, p := range suffixes {
		if strings.HasSuffix(s, p) {
			return true
		}
	}
	return false
}

func isHostEnv(name string) bool {
	if hostEnvExact[name] || hasAnyPrefix(name, hostEnvPrefix) || hasAnySuffix(name, hostEnvSuffix) {
		return true
	}
	return strings.HasPrefix(name, "KRAN_") && name != "KRAN_OWNER"
}

// isSecretEnv reports whether name names a secret (SPEC §6.5): a
// credential word, key material, a vendor prefix, or git's configuration
// in the environment. Only names are judged here; a value is judged only
// for a password inside a URL (urlCredRe). A dropped name is reported
// nowhere, neither its name nor its value.
func isSecretEnv(name string) bool {
	return hasAnyPrefix(name, secretEnvPrefix) || secretEnvRe.MatchString(name) ||
		keyMaterialRe.MatchString(name) || gitConfigEnvRe.MatchString(name)
}

// FilterEnv applies SPEC §6.5 to environ ("K=V" entries). explicit lists the
// names the user asked to forward (.kran.toml env.forward and --env); they
// override the secret and host-specific filters, except for neverForward.
func FilterEnv(environ []string, explicit []string) map[string]string {
	out, _ := FilterEnvDropped(environ, explicit)
	return out
}

// FilterEnvDropped is FilterEnv that also returns, sorted, the names it
// dropped as secrets (SPEC §6.5): a secret-looking name or a URL with a
// password in its value. Host-specific names (PATH, HOME, …) are not
// listed: dropping them is not news. Only names, never a value.
func FilterEnvDropped(environ []string, explicit []string) (map[string]string, []string) {
	var dropped []string
	want := make(map[string]bool, len(explicit))
	for _, n := range explicit {
		want[n] = true
	}
	out := make(map[string]string)
	for _, kv := range environ {
		i := strings.IndexByte(kv, '=')
		if i <= 0 {
			continue
		}
		name, val := kv[:i], kv[i+1:]
		switch {
		case alwaysEnvExact[name] || hasAnyPrefix(name, alwaysEnvPrefix) && !isSecretEnv(name):
			out[name] = val
		case want[name] && !neverForward[name] && !strings.HasPrefix(name, "KRAN_"):
			out[name] = val
		case isHostEnv(name):
			// host-specific: dropped, not news
		case isSecretEnv(name), urlCredRe.MatchString(val):
			dropped = append(dropped, name)
		default:
			out[name] = val
		}
	}
	sort.Strings(dropped)
	return out, dropped
}
