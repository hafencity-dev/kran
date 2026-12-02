package doctor

import (
	"context"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/version"
)

// kran doctor fails for a machine that has gone FirstReadingBound since its
// daemon started without its first reading (SPEC §6.3): it takes no job.
// Before the bound, with everything read, offline or older: nothing.
func TestDoctorFailsForAMachineWithoutItsFirstReading(t *testing.T) {
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	long, short := now.Add(-5*time.Minute), now.Add(-time.Minute)
	host := []string{proto.UnreadHost}
	st := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "mac", StartedAt: long}, Status: proto.NodeOnline, Unread: []string{proto.UnreadInside(proto.RuntimeContainer)}},
		{Info: proto.NodeInfo{Name: "fresh", StartedAt: short}, Status: proto.NodeOnline, Unread: host},
		{Info: proto.NodeInfo{Name: "fine", StartedAt: long}, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "gone", StartedAt: long}, Status: proto.NodeOffline, Unread: host},
	}}
	o := baseOpts(t)
	o.Now = func() time.Time { return now }
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: version.Info(), st: st}, nil
	}
	var got []Result
	for _, r := range Run(context.Background(), o) {
		if r.ID == "metrics.first_reading" {
			got = append(got, r)
		}
	}
	want := "mac has not read the memory inside its Linux VM in the 5m0s since its daemon started, so it takes no job (each is told busy)"
	if len(got) != 1 || got[0].Node != "mac" || got[0].Level != Fail || got[0].Detail != want || got[0].Fix == "" {
		t.Fatalf("%+v, want one fail for mac: %q", got, want)
	}
}

// kran doctor names the containers that hold a short node's memory and the
// way out, while jobs wait for memory and nothing of kran's runs there.
func TestDoctorNamesTheWayOutOfAShortHostHeldByContainers(t *testing.T) {
	st := &proto.State{
		Jobs: []proto.Job{{State: proto.JobQueued, WaitFor: proto.WaitMemory}},
		Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "mbt"}, Status: proto.NodeOnline,
			RuntimeGuard: map[proto.RuntimeKind]string{proto.RuntimeContainer: proto.GuardHostShort},
			Metrics: proto.NodeMetrics{Runtimes: map[proto.RuntimeKind]proto.RuntimeMetrics{proto.RuntimeContainer: {OthersUsed: 1 << 30,
				Others: []proto.OtherContainer{{Name: "pg-a", Counted: 2 << 30}}}}}},
			{Info: proto.NodeInfo{Name: "busy"}, Status: proto.NodeOnline, Running: 2,
				RuntimeGuard: map[proto.RuntimeKind]string{proto.RuntimeContainer: proto.GuardHostShort}}},
	}
	o := baseOpts(t)
	o.Dial = func(context.Context) (client.Client, error) {
		return &fakeClient{ver: version.Info(), st: st}, nil
	}
	var got []Result
	for _, r := range Run(context.Background(), o) {
		if r.ID == "memory.short_host_containers" {
			got = append(got, r)
		}
	}
	if len(got) != 1 || got[0].Node != "mbt" || got[0].Level != Warn || got[0].Fix == "" ||
		got[0].Detail != "mbt runs no job and reads short of memory while 1 job waits for memory; 1 containers jobs created hold 1.0 GiB there and count up to their peaks (pg-a): the tool that created them collects them, or stopping them frees that room (kran forgets a stopped container within 30 s)" {
		t.Fatalf("%+v", got)
	}
}
