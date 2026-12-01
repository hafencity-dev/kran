package loopback

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// fakeNet answers connects by address; each takes as long as it says on the
// fake clock, so nothing sleeps.
type fakeNet struct {
	t       *testing.T
	now     time.Time
	answers map[string]fakeAnswer
	dialed  []string
	closed  int
}

type fakeAnswer struct {
	err  error // nil: something listens
	took time.Duration
}

type fakeConn struct {
	net.Conn
	f *fakeNet
}

func (c fakeConn) Close() error { c.f.closed++; return nil }

func (f *fakeNet) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	f.dialed = append(f.dialed, network+" "+addr)
	if until, ok := ctx.Deadline(); !ok || time.Until(until) > Deadline {
		f.t.Errorf("%s: a connect without the probe's deadline", addr)
	}
	a, ok := f.answers[addr]
	if !ok {
		f.t.Fatalf("unexpected connect to %s", addr)
	}
	f.now = f.now.Add(a.took)
	if a.err != nil {
		return nil, &net.OpError{Op: "dial", Net: network, Err: a.err}
	}
	return fakeConn{f: f}, nil
}

func (f *fakeNet) prober(kernel string) Prober {
	return Prober{Dial: f.dial, Now: func() time.Time { return f.now }, Kernel: func() string { return kernel }}
}

func refused() error {
	return os.NewSyscallError("connect", syscall.ECONNREFUSED)
}

// A refused connect reads "ok", one with no answer within the deadline
// "hangs", anything else "unknown"; 127.0.0.1 and ::1 are read apart, and
// the time each took is kept (SPEC §6.14).
func TestProbeReadsTheThreeOutcomes(t *testing.T) {
	quick := 300 * time.Microsecond
	for _, c := range []struct {
		name   string
		v4, v6 fakeAnswer
		want   proto.LoopbackRefusal
	}{
		{"refused", fakeAnswer{refused(), quick}, fakeAnswer{refused(), quick},
			proto.LoopbackRefusal{State: "ok", MS: 0.3, IPv6: proto.LoopbackReading{State: "ok", MS: 0.3}}},
		{"no answer on 127.0.0.1", fakeAnswer{context.DeadlineExceeded, Deadline}, fakeAnswer{refused(), quick},
			proto.LoopbackRefusal{State: "hangs", MS: 2000, IPv6: proto.LoopbackReading{State: "ok", MS: 0.3}}},
		{"the kernel's own timeout", fakeAnswer{os.NewSyscallError("connect", syscall.ETIMEDOUT), Deadline}, fakeAnswer{os.ErrDeadlineExceeded, Deadline},
			proto.LoopbackRefusal{State: "hangs", MS: 2000, IPv6: proto.LoopbackReading{State: "hangs", MS: 2000}}},
		{"no ::1", fakeAnswer{os.NewSyscallError("connect", syscall.EPERM), quick}, fakeAnswer{os.NewSyscallError("connect", syscall.EADDRNOTAVAIL), quick},
			proto.LoopbackRefusal{State: "unknown", MS: 0.3, IPv6: proto.LoopbackReading{State: "unknown", MS: 0.3}}},
	} {
		f := &fakeNet{t: t, now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
			answers: map[string]fakeAnswer{"127.0.0.1:1": c.v4, "[::1]:1": c.v6}}
		got := f.prober("6.8.0-generic").Probe(context.Background())
		c.want.At = f.now
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
		if want := []string{"tcp4 127.0.0.1:1", "tcp6 [::1]:1"}; !reflect.DeepEqual(f.dialed, want) {
			t.Errorf("%s: connects %v, want one per address %v", c.name, f.dialed, want)
		}
	}
}

// A port something listens on says nothing about refusals: its connection
// is closed and the next port tried; with a listener on every one the
// reading is "unknown".
func TestProbeSkipsAPortWithAListener(t *testing.T) {
	f := &fakeNet{t: t, answers: map[string]fakeAnswer{
		"127.0.0.1:1": {}, "127.0.0.1:2": {err: context.DeadlineExceeded, took: Deadline},
		"[::1]:1": {}, "[::1]:2": {}, "[::1]:3": {},
	}}
	got := f.prober("").Probe(context.Background())
	if got.State != proto.LoopbackHangs || got.IPv6.State != proto.LoopbackUnknown {
		t.Fatalf("%+v, want hangs on 127.0.0.1 and unknown on ::1", got)
	}
	if f.closed != 4 {
		t.Fatalf("%d connections closed, want the 4 that were made", f.closed)
	}
}

// A probe its caller gave up on (a daemon that stops) reads "unknown", not
// "hangs".
func TestProbeOfACanceledCallerIsUnknown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dial := func(c context.Context, _, _ string) (net.Conn, error) {
		return nil, errors.Join(c.Err(), context.DeadlineExceeded)
	}
	got := Prober{Dial: dial, Kernel: func() string { return "" }}.Probe(ctx)
	if got.State != proto.LoopbackUnknown || got.IPv6.State != proto.LoopbackUnknown {
		t.Fatalf("%+v", got)
	}
}

func TestProbeMarksAWSLKernel(t *testing.T) {
	for kernel, want := range map[string]bool{"6.18.33.2-microsoft-standard-WSL2": true, "4.4.0-19041-Microsoft": true, "6.8.0-generic": false, "": false} {
		f := &fakeNet{t: t, answers: map[string]fakeAnswer{"127.0.0.1:1": {err: refused()}, "[::1]:1": {err: refused()}}}
		if got := f.prober(kernel).Probe(context.Background()); got.WSL != want {
			t.Errorf("kernel %q: wsl %t, want %t", kernel, got.WSL, want)
		}
	}
}

// TestLiveReading prints what the probe reads on the machine that runs it
// (KRAN_LOOPBACK_LIVE=1), for a look at one machine without a daemon.
func TestLiveReading(t *testing.T) {
	if os.Getenv("KRAN_LOOPBACK_LIVE") != "1" {
		t.Skip("set KRAN_LOOPBACK_LIVE=1 to read this machine's loopback")
	}
	r := Prober{}.Probe(context.Background())
	b, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("loopback_refusal %s words=%q", b, r.Words("here"))
}
