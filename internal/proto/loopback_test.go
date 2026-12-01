package proto

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// NodeState carries the closed-port reading under loopback_refusal; a node
// that sends none (older) reads as unknown, and no key is written without
// one (SPEC §6.14).
func TestNodeStateLoopbackRefusalRoundTrip(t *testing.T) {
	in := NodeState{LoopbackRefusal: &LoopbackRefusal{State: LoopbackHangs, MS: 2000.4,
		IPv6: LoopbackReading{State: LoopbackOK, MS: 0.2}, WSL: true, At: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	const want = `"loopback_refusal":{"state":"hangs","ms":2000.4,"ipv6":{"state":"ok","ms":0.2},"wsl":true,"at":"2026-01-02T03:04:05Z"}`
	if !strings.Contains(string(b), want) {
		t.Fatalf("json %s\nwant %s", b, want)
	}
	var back NodeState
	if err := json.Unmarshal(b, &back); err != nil || !reflect.DeepEqual(back.LoopbackRefusal, in.LoopbackRefusal) {
		t.Fatalf("%v %+v", err, back.LoopbackRefusal)
	}
	if b, _ = json.Marshal(NodeState{}); strings.Contains(string(b), "loopback_refusal") {
		t.Fatalf("a key without a reading: %s", b)
	}
	var old NodeState
	if err := json.Unmarshal(b, &old); err != nil || old.LoopbackRefusal != nil || old.LoopbackRefusal.Reading() != LoopbackUnknown {
		t.Fatalf("%v %+v", err, old.LoopbackRefusal)
	}
}

// The clause exists only for "hangs", names WSL only on a WSL kernel and
// says of ::1 only what was read.
func TestLoopbackWords(t *testing.T) {
	const base = "closed 127.0.0.1 ports do not refuse here"
	const wait = ": tests that expect a refusal wait about two minutes"
	for _, c := range []struct {
		r    *LoopbackRefusal
		want string
	}{
		{nil, ""},
		{&LoopbackRefusal{State: LoopbackOK, WSL: true, IPv6: LoopbackReading{State: LoopbackHangs}}, ""},
		{&LoopbackRefusal{State: LoopbackUnknown}, ""},
		{&LoopbackRefusal{State: LoopbackHangs, WSL: true, IPv6: LoopbackReading{State: LoopbackOK}}, base + " (a WSL kernel; this is what mirrored networking does)" + wait + "; ::1 refuses"},
		{&LoopbackRefusal{State: LoopbackHangs, IPv6: LoopbackReading{State: LoopbackHangs}}, base + wait + "; ::1 does not refuse either"},
		{&LoopbackRefusal{State: LoopbackHangs, IPv6: LoopbackReading{State: LoopbackUnknown}}, base + wait},
	} {
		if got := c.r.Words("here"); got != c.want {
			t.Errorf("%+v: %q, want %q", c.r, got, c.want)
		}
	}
}

// A node's words say "here" on the answering machine's own line and name the
// machine on any other.
func TestNodeLoopbackWordsNameTheMachine(t *testing.T) {
	r := &LoopbackRefusal{State: LoopbackHangs}
	for n, want := range map[*NodeState]string{
		{Info: NodeInfo{Name: "me"}, Self: true, LoopbackRefusal: r}: "closed 127.0.0.1 ports do not refuse here:",
		{Info: NodeInfo{Name: "pc"}, LoopbackRefusal: r}:             "closed 127.0.0.1 ports do not refuse on pc:",
	} {
		if got := n.LoopbackWords(); !strings.HasPrefix(got, want) {
			t.Errorf("%s: %q, want %q…", n.Info.Name, got, want)
		}
	}
	if got := (NodeState{Info: NodeInfo{Name: "old"}}).LoopbackWords(); got != "" {
		t.Errorf("no reading: %q", got)
	}
}
