package cli

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Every name the client forwards whatever its filter says is also kept by
// every machine's accept.env_allow (proto.KeptEnv): the two lists agree.
func TestAlwaysForwardedEnvIsKeptByEveryAllowList(t *testing.T) {
	names := []string{"LC_ALL", "LC_CTYPE"}
	for n := range alwaysEnvExact {
		names = append(names, n)
	}
	for _, n := range names {
		if !proto.KeptEnv(n) {
			t.Errorf("%s is always forwarded but an allow-list would drop it", n)
		}
	}
}
