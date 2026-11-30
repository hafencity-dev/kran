package execenv

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The pause for a starved trim is data in the runtime's status beside the
// prose (SPEC §6.2): hold.reason "cache-trim", since, until (the 15-minute
// bound), the Docker disk's free bytes and reserve, and whether the trim
// runs or it waits for container jobs; the reason's prose is unchanged
// (the land gate greps it); without a pause there is no hold.
func TestTheCacheTrimPauseIsAStructuredHold(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.DiskFloor, o.DiskReserve = 1, 25*gib })
	m := te.m
	now := m.now()
	m.ct.mu.Lock()
	m.ct.pause, m.ct.diskFree, m.ct.diskTotal, m.ct.diskAt = now, 15*gib, 100*gib, now
	m.ct.mu.Unlock()
	reason, h := m.cachePause()
	if h == nil || h.Reason != proto.RuntimeHoldCacheTrim || !h.Since.Equal(now.UTC()) || !h.Until.Equal(now.Add(cachePauseMax).UTC()) ||
		h.Free != 15*gib || h.Reserve != 25*gib || h.Trimming || h.Waiting != 0 {
		t.Fatalf("hold %+v", h)
	}
	if !strings.HasPrefix(reason, "kran is trimming its caches on the Docker disk (15 GiB free, it keeps 25 GiB): since ") {
		t.Errorf("prose changed: %q", reason)
	}
	m.ct.mu.Lock()
	m.ct.running, m.ct.trimAt = func() {}, now
	m.ct.mu.Unlock()
	if _, h = m.cachePause(); h == nil || !h.Trimming {
		t.Errorf("a running trim: %+v", h)
	}
	// Through the runtime's status, as kran status --json shows it.
	m.rtMu.Lock()
	m.runtimes = []proto.Runtime{{Kind: proto.RuntimeContainer, OS: "linux", Available: true}, {Kind: proto.RuntimeNative, OS: "linux", Available: true}}
	m.rtMu.Unlock()
	var ctr, native proto.Runtime
	for _, rt := range m.Runtimes(context.Background()) {
		if rt.Kind == proto.RuntimeContainer {
			ctr = rt
		} else {
			native = rt
		}
	}
	if ctr.Available || ctr.Hold == nil || ctr.Hold.Reason != "cache-trim" || !strings.HasPrefix(ctr.Reason, cachePausePrefix) {
		t.Fatalf("container runtime %+v", ctr)
	}
	if native.Hold != nil || !native.Available {
		t.Errorf("the native runtime is not held: %+v", native)
	}
	b, _ := json.Marshal(ctr.Hold)
	for _, k := range []string{`"reason":"cache-trim"`, `"since":"`, `"until":"`, `"free":16106127360`, `"reserve":26843545600`, `"trimming":true`, `"waiting":0`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("json %s lacks %s", b, k)
		}
	}
	// No pause: no hold.
	m.ct.mu.Lock()
	m.ct.pause, m.ct.running = time.Time{}, nil
	m.ct.mu.Unlock()
	for _, rt := range m.Runtimes(context.Background()) {
		if rt.Hold != nil {
			t.Errorf("a hold without a pause: %+v", rt)
		}
	}
}
