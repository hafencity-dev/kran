package daemon

import (
	"testing"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The ask limit a node says (SPEC §6.3, §6.12): accept.cpu_asks (3) × its
// CPUs, and 2 × while a job of its hold class is booked there, so an origin
// that does not know that rule places by it; memory's bound is unchanged.
// A node without a hold, or with a lower cpu_asks, says its own figure.
func TestAskLimitBesideAClassJob(t *testing.T) {
	capacity := proto.Resources{CPUs: 13, Mem: 40 << 30}
	hold := &proto.AcceptHold{CPUs: 10, Mem: 4 << 30, For: []string{"class=ci"}}
	for _, tc := range []struct {
		name     string
		hold     *proto.AcceptHold
		cpuAsks  float64
		classUse *proto.Resources
		want     float64
	}{
		{"no class job", hold, 0, nil, 39},
		{"the class books nothing", hold, 0, &proto.Resources{}, 39},
		{"a class job runs", hold, 0, &proto.Resources{CPUs: 10, Mem: 2 << 30}, 26},
		{"no hold", nil, 0, &proto.Resources{CPUs: 10}, 39},
		{"cpu_asks below 2", hold, 1.5, &proto.Resources{CPUs: 10}, 19.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := AcceptConfig{CPUAsks: tc.cpuAsks, Rule: proto.AcceptRule{Hold: tc.hold}}
			l := a.askLimit(capacity, tc.classUse)
			if l.CPUs != tc.want || l.Mem != int64(1.25*float64(capacity.Mem)) {
				t.Fatalf("ask limit %+v, want %g CPUs and 1.25 × memory", *l, tc.want)
			}
		})
	}
}
