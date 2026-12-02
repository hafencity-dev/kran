package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/version"
)

// kran doctor names the containers jobs left a day after their creators
// ended (SPEC §6.8): what each holds, whether it is kept on purpose, and
// what the engine said where it could not stop one; warn when one is left
// behind, info when every one is kept on purpose.
func TestDoctorNamesTheContainersJobsLeft(t *testing.T) {
	ctr := func(cs ...proto.LeftContainer) []proto.Runtime {
		return []proto.Runtime{{Kind: proto.RuntimeNative}, {Kind: proto.RuntimeContainer, LeftContainers: cs}}
	}
	st := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "lk-land-01", Runtimes: ctr(
			proto.LeftContainer{Name: "ooha-gate-run-build-0hxfnb0x7x-net", CreatedBy: "0hxfnb0x7x", EndedS: 371520, State: "running", Held: 12 << 20,
				Stuck: "the engine could not stop it: could not kill container: permission denied"},
			proto.LeftContainer{Name: "loving_mcclintock", CreatedBy: "0hxy7bbxe0", EndedS: 319680, EndedBound: true, State: "running"},
			proto.LeftContainer{Name: "testpg-dev", CreatedBy: "0hsvwmcsbe", EndedS: 172800, State: "running", Held: 2 << 30, Kept: "restart policy unless-stopped"},
		)}, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "devmac", Runtimes: ctr(
			proto.LeftContainer{Name: "testpg-gate1", CreatedBy: "0j0hj1wa8e", EndedS: 90000, State: "running", Kept: "kran.keep=gate db"},
		)}, Status: proto.NodeOnline},
		{Info: proto.NodeInfo{Name: "gx10", Runtimes: ctr()}, Status: proto.NodeOnline},
	}}
	o := baseOpts(t)
	o.Dial = func(context.Context) (client.Client, error) { return &fakeClient{ver: version.Info(), st: st}, nil }
	got := map[string]Result{}
	for _, r := range Run(context.Background(), o) {
		if r.ID == "containers.left_behind" {
			got[r.Node] = r
		}
	}
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	land := got["lk-land-01"]
	wantLand := "ooha-gate-run-build-0hxfnb0x7x-net (created by job 0hxfnb0x7x, ended 4.3 days ago, holds 12 MiB, running): left behind; the engine could not stop it: could not kill container: permission denied\n" +
		"loving_mcclintock (created by job 0hxy7bbxe0, ended at most 3.7 days ago (when is not known here; the container's age), running): left behind\n" +
		"testpg-dev (created by job 0hsvwmcsbe, ended 2.0 days ago, holds 2.0 GiB, running): kept on purpose (restart policy unless-stopped)"
	if !strings.HasSuffix(land.Fix, proto.LeftUnseen) {
		t.Errorf("fix: %q", land.Fix)
	}
	if land.Level != Warn || land.Detail != wantLand || land.Title != "containers jobs left on lk-land-01 (2 left behind, 1 kept on purpose)" || land.Fix == "" {
		t.Fatalf("lk-land-01: %+v\nwant detail:\n%s", land, wantLand)
	}
	if mac := got["devmac"]; mac.Level != Info || mac.Detail != "testpg-gate1 (created by job 0j0hj1wa8e, ended 25 hours ago, running): kept on purpose (kran.keep=gate db)" {
		t.Fatalf("devmac: %+v", mac)
	}
}

// A container that still runs after its job ended is a warning at once,
// named with how its job ended.
func TestDoctorNamesAContainerStillRunningAfterItsJobEnded(t *testing.T) {
	st := &proto.State{Nodes: []proto.NodeState{
		{Info: proto.NodeInfo{Name: "mariuspc", Runtimes: []proto.Runtime{{Kind: proto.RuntimeContainer, RecentContainers: []proto.LeftContainer{
			{Name: "measure-7", CreatedBy: "0hjob", EndedS: 720, State: "running", Recent: true, CreatorState: "canceled"},
		}}}}, Status: proto.NodeOnline},
	}}
	o := baseOpts(t)
	o.Dial = func(context.Context) (client.Client, error) { return &fakeClient{ver: version.Info(), st: st}, nil }
	for _, r := range Run(context.Background(), o) {
		if r.ID != "containers.left_behind" {
			continue
		}
		if r.Level != Warn || !strings.HasSuffix(r.Title, ", 1 still running after their job ended") ||
			!strings.HasPrefix(r.Detail, "measure-7 (created by job 0hjob, its job ended (canceled) 12 minutes ago): still running after its job ended") {
			t.Fatalf("%+v", r)
		}
		return
	}
	t.Fatal("not named")
}
