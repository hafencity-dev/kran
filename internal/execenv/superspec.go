package execenv

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// superSpec is the supervisor's complete input (jobs/<id>/spec.json). The
// manager resolves everything (env, toolchains, docker arguments) up front
// so the supervisor only executes and never needs the daemon again.
type superSpec struct {
	JobID     string            `json:"job_id"`
	Node      string            `json:"node"`
	Namespace string            `json:"namespace"`
	Runtime   proto.RuntimeKind `json:"runtime"`

	Argv  []string   `json:"argv"`
	Env   []string   `json:"env"`
	Dir   string     `json:"dir"`
	TTY   *proto.TTY `json:"tty,omitempty"`
	Stdin bool       `json:"stdin"`

	MemMax int64 `json:"mem_max"` // 0 = no cap
	// Tmpfs is the size of a container job's own exec tmpfs at ctrTmpfs
	// (0 = none; tmpfs.go).
	Tmpfs int64 `json:"tmpfs,omitempty"`
	// RuntimeMem is all the memory of the kernel the job runs on (a
	// container job: the engine's, the Linux VM's on a Mac); 0 = not known.
	// A cap at or above it can never be what ended the job.
	RuntimeMem int64 `json:"runtime_mem,omitempty"`
	// MemDefault: MemMax is the node's default cap for a job without --mem
	// (proto.DefaultMemCap), not one asked for.
	MemDefault bool `json:"mem_default,omitempty"`
	// Borrower and LendsMem: its place in the kill order (SPEC §6.3, §6.8;
	// StartRequest).
	Borrower bool `json:"borrower,omitempty"`
	LendsMem bool `json:"lends_mem,omitempty"`
	// Kept: StartRequest.Kept.
	Kept bool `json:"kept,omitempty"`
	// NodeLendsMem: StartRequest.NodeLendsMem.
	NodeLendsMem bool    `json:"node_lends_mem,omitempty"`
	CPUs         float64 `json:"cpus"`
	Nice         int     `json:"nice"`
	// A container job's CPUs (cpupool.go, SPEC §6.8): CPUAskCap caps it at
	// CPUs (accept.cpu_cap = "ask"); otherwise it gets CPUShares (a weight
	// in proportion to CPUs), runs on CPUSet, the CPUs every job container
	// shares ("" = every CPU a container may use), under a quota of
	// CPUPoolMax, the pool's size.
	CPUAskCap  bool    `json:"cpu_ask_cap,omitempty"`
	CPUShares  int     `json:"cpu_shares,omitempty"`
	CPUSet     string  `json:"cpuset,omitempty"`
	CPUPoolMax float64 `json:"cpu_pool_max,omitempty"`
	// CPUShare: accept.cpu_cap = "share" (cpushare.go): CPUPoolMax is the
	// job's ceiling at its start, rewritten while it runs; CPUSharePool the
	// pool's size it was planned with.
	CPUShare     bool    `json:"cpu_share,omitempty"`
	CPUSharePool float64 `json:"cpu_share_pool,omitempty"`
	// CgroupParent: the pool's parent cgroup the job's containers (and what
	// they create) are started under ("" = Docker's own; poolparent.go).
	CgroupParent string `json:"cgroup_parent,omitempty"`

	LeaseTTL  time.Duration `json:"lease_ttl"`
	KillGrace time.Duration `json:"kill_grace"`
	// HandoverTTL: how long the supervisor waits for a heartbeat after the
	// daemon marked the job handed over (0: HandoverTTL).
	HandoverTTL time.Duration `json:"handover_ttl,omitempty"`
	// NoHandover: hand-over marks are ignored (StartRequest.NoHandover).
	NoHandover  bool          `json:"no_handover,omitempty"`
	SampleEvery time.Duration `json:"sample_every"`

	Setup *setupStep `json:"setup,omitempty"`
	// Cgroup: the supervisor runs in its own delegated systemd scope named
	// Scope and puts the job into a child cgroup.
	Cgroup bool   `json:"cgroup"`
	Scope  string `json:"scope,omitempty"`
	// CtlPath is the control socket (stdin, resize, signals).
	CtlPath string      `json:"ctl_path"`
	Docker  *dockerStep `json:"docker,omitempty"`
	// NativeDocker: a native job's own Docker socket (nativeproxy.go).
	NativeDocker *nativeDocker `json:"native_docker,omitempty"`
	// Slot is recorded so a restarted daemon knows which slot the job holds.
	Slot proto.SlotRef `json:"slot"`
	// DiskPaths are host paths on the disks the job writes to; DiskExec,
	// docker CLI arguments printing `df -B1 --output=avail,size` of the
	// Docker disk (volume layout). A failed job is checked against them.
	DiskPaths []string `json:"disk_paths,omitempty"`
	DiskExec  []string `json:"disk_exec,omitempty"`
	// ToolchainNote explains a toolchain substitution, printed nowhere but
	// kept for `kran doctor` and debugging.
	ToolchainNote string `json:"toolchain_note,omitempty"`
}

type setupStep struct {
	Run     string   `json:"run"`  // for messages
	Argv    []string `json:"argv"` // native: [/bin/sh -c run]
	Dir     string   `json:"dir"`
	KeyFile string   `json:"key_file,omitempty"` // receives Key after success
	Key     string   `json:"key,omitempty"`
}

// dockerStep runs the job as `docker run` (container runtime).
type dockerStep struct {
	CLI       string   `json:"cli"`
	Env       []string `json:"env"` // environment of the docker CLI process
	Name      string   `json:"name"`
	RunArgs   []string `json:"run_args"`   // argv after the binary for the job container
	SetupName string   `json:"setup_name"` // container name of the setup step
	SetupArgs []string `json:"setup_args,omitempty"`
	API       string   `json:"api,omitempty"` // docker API unix socket for stats/inspect
	// ExecUser: what kran runs in the job's container with `docker exec`
	// (the tmpfs watch) runs as this uid:gid ("": the container's user,
	// root). Set for the rootless-engine class (SPEC §6.15).
	ExecUser string `json:"exec_user,omitempty"`
}

// event is one line of jobs/<id>/events.
type event struct {
	Ev        string         `json:"ev"` // ready | phase | exit
	Time      time.Time      `json:"t"`
	PID       int            `json:"pid,omitempty"`
	State     proto.JobState `json:"state,omitempty"`
	Message   string         `json:"msg,omitempty"`
	Cgroup    string         `json:"cgroup,omitempty"`
	Container string         `json:"container,omitempty"`
}

type liveSample struct {
	Time time.Time `json:"t"`
	CPUs float64   `json:"cpus"`
	Mem  int64     `json:"mem"`
	// Created: CPUs and Mem include the running containers the job created
	// through kran's Docker proxy (created.go); false from a supervisor
	// that does not read them (an older one, a native job).
	Created bool `json:"created,omitempty"`
}

func (s *superSpec) marshal() ([]byte, error) { return json.MarshalIndent(s, "", "  ") }

// redacted is the spec as it may stay on disk once the supervisor holds it
// in memory: without the job's environment (forwarded variables, possibly
// credentials). Nothing but the supervisor reads env, argv values of -e,
// or the docker CLI's env from spec.json.
func (s superSpec) redacted() superSpec {
	s.Env = nil
	if s.Docker != nil {
		d := *s.Docker
		d.Env = nil
		d.RunArgs = redactEnvArgs(d.RunArgs)
		d.SetupArgs = redactEnvArgs(d.SetupArgs)
		s.Docker = &d
	}
	return s
}

// redactEnvArgs drops the values of -e/--env options of a docker run argv
// built by containerSpec (options end at --workdir; the image and the job's
// own argv follow).
func redactEnvArgs(args []string) []string {
	out := append([]string(nil), args...)
	for i := 0; i < len(out); i++ {
		a := out[i]
		switch {
		case a == "--workdir":
			return out
		case (a == "-e" || a == "--env") && i+1 < len(out):
			i++
			out[i], _, _ = strings.Cut(out[i], "=")
		case strings.HasPrefix(a, "--env="):
			k, _, _ := strings.Cut(strings.TrimPrefix(a, "--env="), "=")
			out[i] = "--env=" + k
		}
	}
	return out
}
