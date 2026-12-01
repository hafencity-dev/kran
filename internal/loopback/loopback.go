// Package loopback reads how a closed port on this machine's own loopback
// answers (SPEC §6.14): refused at once, as it should, or not at all, as
// under WSL's mirrored networking (microsoft/WSL#10855). It only reads;
// kran changes no route and no network setting.
package loopback

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Deadline bounds one connect. A refusal on loopback takes well under a
// millisecond; where none comes, Linux gives up only after minutes.
const Deadline = 2 * time.Second

// ports are tried in turn until one has no listener. They are privileged
// and as good as never bound, which matters: where the fault was measured,
// a port that had been bound since boot was refused at once, so asking the
// kernel for a free port and closing it again would hide the fault.
var ports = [...]int{1, 2, 3}

// DialFunc connects, as net.Dialer.DialContext does.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Prober is what a probe uses; the zero value probes this machine.
type Prober struct {
	Dial   DialFunc         // nil: the network
	Now    func() time.Time // nil: the clock
	Kernel func() string    // the kernel's release; nil: /proc ("" elsewhere)
}

// Probe connects to a closed port on 127.0.0.1 and one on ::1, each
// bounded by Deadline.
func (p Prober) Probe(ctx context.Context) proto.LoopbackRefusal {
	if p.Dial == nil {
		p.Dial = (&net.Dialer{}).DialContext
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	if p.Kernel == nil {
		p.Kernel = kernelRelease
	}
	v4 := p.read(ctx, "tcp4", "127.0.0.1")
	v6 := p.read(ctx, "tcp6", "::1")
	return proto.LoopbackRefusal{State: v4.State, MS: v4.MS, IPv6: v6,
		WSL: strings.Contains(strings.ToLower(p.Kernel()), "microsoft"), At: p.Now().UTC()}
}

// read is host's answer on the first port nothing listens on: a connect
// that succeeds says nothing about refusals, so the next port is tried.
func (p Prober) read(ctx context.Context, network, host string) proto.LoopbackReading {
	for _, port := range ports {
		cctx, cancel := context.WithTimeout(ctx, Deadline)
		start := p.Now()
		c, err := p.Dial(cctx, network, net.JoinHostPort(host, strconv.Itoa(port)))
		ms := float64(p.Now().Sub(start).Microseconds()) / 1000
		cancel()
		switch {
		case err == nil:
			c.Close()
			continue
		case ctx.Err() != nil: // the caller gave up: that says nothing
			return proto.LoopbackReading{State: proto.LoopbackUnknown}
		case errors.Is(err, syscall.ECONNREFUSED):
			return proto.LoopbackReading{State: proto.LoopbackOK, MS: ms}
		case timedOut(err):
			return proto.LoopbackReading{State: proto.LoopbackHangs, MS: ms}
		default: // no such address, not permitted, …
			return proto.LoopbackReading{State: proto.LoopbackUnknown, MS: ms}
		}
	}
	return proto.LoopbackReading{State: proto.LoopbackUnknown}
}

// timedOut reports whether a connect got no answer in time.
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

func kernelRelease() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}
