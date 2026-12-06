package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/link"
	"github.com/hafencity-dev/kran/internal/proto"
)

// While this machine's owner has opted in to --needs rootless-engine,
// `kran upgrade` does not install a version that does not know the class
// (one without `kran internal capabilities`, or not listing it): nothing is
// replaced or restarted, and the error names the file to remove. Without
// the file, or with a version that knows it, the upgrade goes on (SPEC
// §6.15).
func TestUpgradeKeepsTheRootlessClassUnlessItsOptInIsRemoved(t *testing.T) {
	for _, c := range []struct {
		name   string
		optIn  string
		caps   []byte
		err    error
		refuse bool
	}{
		{"older version", "/cfg/accept-rootless-engine", nil, errors.New(`exit status 2: unknown command "capabilities"`), true},
		{"version without the need", "/cfg/accept-rootless-engine", []byte(`["cancel.if_queued","needs.loopback-refusal"]`), nil, true},
		{"version with the need", "/cfg/accept-rootless-engine", []byte(`["needs.rootless-engine"]`), nil, false},
		{"not opted in", "", nil, errors.New("not asked"), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var log []string
			u, _, _ := newTestUpgrader("0.4.0", &log)
			u.Peers = func() []string { return nil }
			asked := ""
			u.RootlessOptIn = func() string { return c.optIn }
			u.Capabilities = func(_ context.Context, bin string) ([]byte, error) { asked = bin; return c.caps, c.err }
			err := u.run(context.Background(), upgradeFlags{Version: "0.1.12-443-g2cc2de8"})
			got := strings.Join(log, " ")
			if c.refuse {
				if err == nil || !strings.Contains(err.Error(), "/cfg/accept-rootless-engine is there") || !strings.Contains(err.Error(), "nothing was changed") ||
					strings.Contains(got, "install") || strings.Contains(got, "restart") || asked != "/cache/kran" {
					t.Fatalf("err %v, log %q, asked %q", err, got, asked)
				}
				return
			}
			if err != nil || !strings.Contains(got, "install:/cache/kran->/bin/kran restart") {
				t.Fatalf("err %v, log %q", err, got)
			}
		})
	}
	if !link.KnowsRootless([]byte(`["`+proto.NeedCapability(proto.NeedRootlessEngine)+`"]`), nil) || link.KnowsRootless([]byte("garbage"), nil) {
		t.Fatal("KnowsRootless")
	}
}
