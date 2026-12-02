package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// kran status counts the containers jobs left a day after their creators
// ended; only kran doctor names them (SPEC §6.8).
func TestStatusCountsTheContainersJobsLeft(t *testing.T) {
	st := &proto.State{Self: "gx", Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "lk-land-01", Runtimes: []proto.Runtime{
		{Kind: proto.RuntimeContainer, Available: true, LeftContainers: []proto.LeftContainer{
			{Name: "ooha-net", CreatedBy: "0hxfnb0x7x", EndedS: 371520, State: "running"},
			{Name: "loving_mcclintock", CreatedBy: "0hxy7bbxe0", EndedS: 319680, State: "running"},
			{Name: "testpg-dev", CreatedBy: "0hsvwmcsbe", EndedS: 172800, State: "running", Kept: "restart policy unless-stopped"},
		}}}}, Status: proto.NodeOnline}}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	if want := "3 containers jobs left over a day ago (2 left behind, 1 kept on purpose; kran doctor names them)"; !strings.Contains(out.String(), want) {
		t.Fatalf("status:\n%s\nwant %q", out.String(), want)
	}
	if strings.Contains(out.String(), "ooha-net") {
		t.Fatalf("status names them:\n%s", out.String())
	}
}

// A container kept for a span the node did not hear the engine is counted
// on the node's line, and kran doctor's line for it names the span.
func TestStatusCountsTheContainersKeptForASpanNotHeard(t *testing.T) {
	unheard := "kept: kran may have missed the engine's events before 2026-12-02 08:03Z (a span it noticed from 2026-12-02 08:00Z), so a use then is not known; removable once heard unused for 24 hours after that (from 2026-12-03 08:03Z)"
	st := &proto.State{Self: "gx", Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "macbook-temp", Runtimes: []proto.Runtime{
		{Kind: proto.RuntimeContainer, Available: true, LeftContainers: []proto.LeftContainer{
			{Name: "ooha-net", CreatedBy: "0hxfnb0x7x", EndedS: 371520, State: "running", Unheard: unheard},
			{Name: "ooha-db", CreatedBy: "0hxfnb0x7x", EndedS: 371520, State: "exited"},
		}}}}, Status: proto.NodeOnline}}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	if want := "2 containers jobs left over a day ago (2 left behind, 0 kept on purpose, 1 not removable yet: kran may have missed the engine's events, or has heard none since it (re)followed them; kran doctor names them)"; !strings.Contains(out.String(), want) {
		t.Fatalf("status:\n%s\nwant %q", out.String(), want)
	}
	if w := st.Nodes[0].Info.Runtimes[0].LeftContainers[0].LeftWords(func(int64) string { return "" }); !strings.HasSuffix(w, ": left behind; "+unheard) {
		t.Fatalf("doctor's words: %q", w)
	}
}

// A container that still runs after its job ended is counted on the node's
// line at once, apart from the ones left over a day ago.
func TestStatusCountsAContainerStillRunningAfterItsJobEnded(t *testing.T) {
	st := &proto.State{Self: "gx", Nodes: []proto.NodeState{{Info: proto.NodeInfo{Name: "mariuspc", Runtimes: []proto.Runtime{
		{Kind: proto.RuntimeContainer, Available: true, RecentContainers: []proto.LeftContainer{
			{Name: "measure-7", CreatedBy: "0hjob", EndedS: 720, State: "running", Recent: true, CreatorState: "canceled"},
		}}}}, Status: proto.NodeOnline}}}
	var out bytes.Buffer
	a := &App{Out: &out, Err: &out}
	a.printStatus(st, time.Now())
	if want := "1 container still runs after its job ended (kran doctor names them)"; !strings.Contains(out.String(), want) {
		t.Fatalf("status:\n%s\nwant %q", out.String(), want)
	}
	if strings.Contains(out.String(), "left over a day ago") {
		t.Fatalf("counted as left over a day ago:\n%s", out.String())
	}
}
