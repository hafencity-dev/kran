package proto

import (
	"reflect"
	"testing"
)

func TestEnvAllowPatterns(t *testing.T) {
	for p, ok := range map[string]bool{"GOFLAGS": true, "LK_*": true, "lower_ok": true, "*": true, "A1": true,
		"": false, "1A": false, "A*B": false, "A**": false, "A-B": false, "A=B": false, " A": false} {
		if got := ValidEnvPattern(p); got != ok {
			t.Errorf("ValidEnvPattern(%q) = %v, want %v", p, got, ok)
		}
	}
}

func TestFilterEnvAllow(t *testing.T) {
	env := map[string]string{"GOFLAGS": "-trimpath", "LK_X": "1", "LKX": "2", "FLEET_RELEASE_DELEGATION_JSON": "{}",
		"KRAN_OWNER": "claude:1", "KRAN_ATTEMPT": "2", "LANG": "C.UTF-8", "LC_ALL": "C", "TERM": "xterm", "CI": "1", "TZ": "UTC"}
	kept, dropped := FilterEnvAllow(env, []string{"GOFLAGS", "LK_*"})
	if want := []string{"FLEET_RELEASE_DELEGATION_JSON", "LKX"}; !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped %v, want %v", dropped, want)
	}
	for _, k := range []string{"GOFLAGS", "LK_X", "KRAN_OWNER", "KRAN_ATTEMPT", "LANG", "LC_ALL", "TERM", "CI", "TZ"} {
		if kept[k] != env[k] {
			t.Errorf("%s not kept", k)
		}
	}
	if len(env) != 11 {
		t.Fatal("the input was changed")
	}
	if k, d := FilterEnvAllow(env, nil); len(d) != 0 || len(k) != len(env) {
		t.Fatalf("no allow-list keeps everything: %v %v", k, d)
	}
}
