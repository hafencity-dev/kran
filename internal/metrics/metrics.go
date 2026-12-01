// Package metrics probes static node info and samples live metrics on Linux
// and macOS, including the Docker VM (container runtime capacity) and NVIDIA
// GPUs. SPEC §6.3, proto.NodeInfo/NodeMetrics.
package metrics

import (
	"context"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

type Prober interface {
	// Info returns static node info (cheap after the first call; Refresh
	// re-probes). Runtimes are filled by the daemon from execenv.
	Info(ctx context.Context) (proto.NodeInfo, error)
	Refresh(ctx context.Context) error
	// Sample returns current live metrics (non-blocking; a background loop
	// started by Run keeps them fresh every 2 s).
	Sample() proto.NodeMetrics
	// JobUsage samples cpu/mem of a process tree / cgroup / container.
	JobUsage(ref UsageRef) (proto.Resources, error)
	Run(ctx context.Context) error
}

// UsageRef identifies what to measure; exactly one field set.
type UsageRef struct {
	CgroupPath string // Linux: /sys/fs/cgroup/... of a scope
	PGID       int    // process group
	Container  string // docker container name
}

type Options struct {
	StateDir string // volume used for disk metrics
	Logf     func(format string, args ...any)
	// RuntimeHelper names a long-lived container of this node's own in
	// the container runtime (kran's sync helper). When that runtime has
	// memory of its own, the prober reads its kernel's /proc/meminfo in
	// there (SPEC §6.2); "" or not running: no reading from inside.
	RuntimeHelper string
	// ActiveJobs lists the jobs that run on this node now and whose live
	// readings include the containers they created through kran's proxy
	// (SPEC §6.3): such a container is not counted among the runtime's
	// other containers until its creator has ended or no longer reads it.
	// nil: none.
	ActiveJobs func() []string
	// RunningJobs lists every job that runs on this node now, whatever its
	// readings say: a container whose creator runs counts at its peak (SPEC
	// §6.3, "a container at rest is booked by its use"). nil: none.
	RunningJobs func() []string
	// OthersWindow: how far back a container jobs left running is judged
	// by what it held (0: DefaultOthersWindow).
	OthersWindow time.Duration
	// OthersWakes: how many of those containers' largest steps back to
	// their peaks stay counted (nil: DefaultOthersWakes).
	OthersWakes *int
}

func New(opts Options) Prober { return newProber(opts) }
