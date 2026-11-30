package estimate

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A run counts as bound by its CPU cap (and grows its estimate by half)
// only when it is a container job that used most of its limit and not
// more: a run that used more ran on a machine without a cap of its own
// (the CPU pool, SPEC §6.8), and its use is what it wanted. The limit is
// the one its container got: its booking or its flag, whichever is more.
func TestCPURunCapped(t *testing.T) {
	ctr := func(alloc, flag float64) *proto.Job {
		return &proto.Job{Runtime: proto.RuntimeContainer, Alloc: proto.Resources{CPUs: alloc}, Spec: proto.JobSpec{Req: proto.Requirements{CPUs: flag}}}
	}
	for _, c := range []struct {
		name string
		job  *proto.Job
		used float64
		want bool
	}{
		{"at its cap", ctr(4, 4), 3.9, true},
		{"well under its cap", ctr(4, 4), 2, false},
		{"over its cap: the pool, no cap", ctr(4, 4), 11, false},
		{"booked below its flag: the flag is the cap", ctr(4, 16), 5.7, false},
		{"booked below its flag, at the flag", ctr(4, 16), 15.5, true},
		{"native", &proto.Job{Runtime: proto.RuntimeNative, Alloc: proto.Resources{CPUs: 4}}, 4, false},
		{"local", &proto.Job{Local: true, Runtime: proto.RuntimeContainer, Alloc: proto.Resources{CPUs: 4}}, 4, false},
		{"no limit", ctr(0, 0), 4, false},
	} {
		if got := cpuRunCapped(c.job, c.used); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
