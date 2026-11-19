package execenv

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job's cap is bounded by the memory available where it runs: the
// runtime's own when the daemon passes one (a runtime with memory of its
// own, SPEC §6.3), else the host's.
func TestCapBoundedByRuntimeMemory(t *testing.T) {
	const gib = int64(1) << 30
	if got := capAvailable(7 * gib); got != 7*gib {
		t.Fatalf("capAvailable(7 GiB) = %d, want the runtime's figure", got)
	}
	if got, want := capAvailable(0), memAvailable(); want > 0 && (got <= 0 || got > 2*want) {
		t.Fatalf("capAvailable(0) = %d, want the host's available memory (about %d)", got, want)
	}
	// A container job without --mem: twice its estimate, at least 8 GiB,
	// at most what the runtime has; never below what was admitted.
	if c, def := jobMemCap(2*gib, capAvailable(6*gib), false, proto.RuntimeContainer, false); c != 6*gib || !def {
		t.Errorf("default cap of a 2 GiB job in a runtime with 6 GiB available = %d (default %v), want 6 GiB", c, def)
	}
	if c, _ := jobMemCap(8*gib, capAvailable(6*gib), false, proto.RuntimeContainer, false); c != 8*gib {
		t.Errorf("cap of an admitted 8 GiB job in a runtime with 6 GiB available = %d, want its 8 GiB", c)
	}
	// With --mem: twice that, at most what the runtime has.
	if c, def := jobMemCap(4*gib, capAvailable(6*gib), true, proto.RuntimeContainer, false); c != 6*gib || def {
		t.Errorf("--mem 4G in a runtime with 6 GiB available: cap %d (default %v), want 6 GiB", c, def)
	}
}

// A job booked at its measured 3 GiB and 2 CPUs under --mem 12G --cpus 8
// starts with the limits its flags give (SPEC §6.6).
func TestStartLimitsComeFromTheFlags(t *testing.T) {
	const gib = int64(1) << 30
	req := StartRequest{Alloc: proto.Resources{CPUs: 2, Mem: 3 * gib}}
	req.Spec.Req = proto.Requirements{CPUs: 8, Mem: 12 * gib}
	if got := startLimits(req); got != (proto.Resources{CPUs: 8, Mem: 12 * gib}) {
		t.Fatalf("limits %+v, want the flags'", got)
	}
}
