package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran trim names what an origin keeps (SPEC §6.2): the origin spools and
// the hash cache files, with the budget and why it stays over it.
func TestTrimNamesOriginSpoolsAndHashCache(t *testing.T) {
	var b bytes.Buffer
	writeTrim(&b, proto.TrimResult{Node: "gx10", DryRun: true, OriginSpools: 3, OriginSpoolsFreed: 3 << 30,
		OriginSpoolBudget: 10 << 30, OriginSpoolBefore: 14 << 30, OriginSpoolAfter: 11 << 30, OriginSpoolYoung: 11 << 30,
		HashCacheFiles: 2, HashCacheFreed: 1 << 30})
	out := b.String()
	for _, want := range []string{"would remove", "3 origin spools (3.0 GiB)", "2 hash cache files (1.0 GiB)", "4.0 GiB freed in all",
		"origin spools (the output of final jobs submitted here): 14.0 GiB before, 11.0 GiB after, budget 10.0 GiB",
		"over the budget by the last day's output (11.0 GiB)", "dry run: nothing was removed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
