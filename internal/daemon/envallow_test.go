package daemon

import (
	"fmt"
	"strings"
	"testing"
)

func TestEnvAllowNoticeNamesAtMostTwelve(t *testing.T) {
	if got := envAllowNotice("b", []string{"A", "B"}); got != "b lets in only the forwarded variables its accept.env_allow lists; the job runs there without A, B" {
		t.Fatalf("short: %q", got)
	}
	var names []string
	for i := 0; i < 15; i++ {
		names = append(names, fmt.Sprintf("N%02d", i))
	}
	got := envAllowNotice("b", names)
	if !strings.Contains(got, "N11 and 3 more (b's log names them all)") || strings.Contains(got, "N12") {
		t.Fatalf("long: %q", got)
	}
}
