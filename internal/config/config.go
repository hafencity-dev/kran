// Package config loads and saves config.toml and peers.toml (SPEC §5).
// Writes are atomic (temp+rename, 0600) and read-modify-write cycles take a
// file lock, so the daemon, `kran link` and `kran setup` can overlap safely.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/hafencity-dev/kran/internal/paths"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Config is config.toml. Every field is optional; Defaults() is the baseline.
type Config struct {
	Name    string        `toml:"name"`
	Accept  AcceptConfig  `toml:"accept"`
	Submit  SubmitConfig  `toml:"submit"`
	UI      UIConfig      `toml:"ui"`
	Runtime RuntimeConfig `toml:"runtime"`
}

type AcceptConfig struct {
	Enabled     bool   `toml:"enabled"`
	ReserveCPUs int    `toml:"reserve_cpus"`
	ReserveMem  string `toml:"reserve_mem"`
	// Lend is what this machine lends to other jobs of what its running
	// jobs booked and do not use (SPEC §6.3): "cpus", "mem"; nil = the
	// default, CPUs only; [] = nothing.
	Lend *[]string `toml:"lend"`
	// CPUAsks and MemAsks bound what the jobs here may ask for together,
	// as a multiple of what kran may book (0 = the default: 3 and 1.25).
	CPUAsks float64 `toml:"cpu_asks"`
	MemAsks float64 `toml:"mem_asks"`
	// CPULendAfter and CPULendWindow: once a job here has been measured for
	// CPULendAfter, its CPU booking follows the most it used within the
	// last CPULendWindow (SPEC §6.3). Durations; "" = 45s and 90s.
	CPULendAfter  string `toml:"cpu_lend_after,omitempty"`
	CPULendWindow string `toml:"cpu_lend_window,omitempty"`
	// RealUseBooking: this machine books its jobs' memory by what they
	// really use after their warm-up and lends the rest (SPEC §6.3),
	// whatever Lend says of memory. nil: on (the default). false: memory is
	// lent only where Lend names "mem".
	RealUseBooking *bool `toml:"real_use_booking"`
	// DiskReserve is the free space kran keeps on the disks it fills
	// (this machine's, and the Docker disk) by trimming its caches and
	// idle slots, e.g. "30GiB"; "" = max(25 GiB, 20%), at most 50 GiB.
	DiskReserve string `toml:"disk_reserve"`
	// IOPressureMax: this machine takes no new job while its I/O pressure
	// (PSI some avg10, percent) has stayed above this for IOPressureWindow;
	// jobs already running are never touched. 0 = off; default 50. Measured
	// 2026-11-23 on mariuspc (WSL2 on a vhdx): 9 jobs booked at 61-86 % I/O
	// pressure and 7 % CPU failed on timeouts of their own.
	IOPressureMax int `toml:"io_pressure_max"`
	// IOPressureWindow is how long it must stay above (a duration; "" = 60s).
	IOPressureWindow string `toml:"io_pressure_window"`
	MaxJobs          int    `toml:"max_jobs"`
	// SlotsPerRepo is how many workspace slots one repository may have
	// here per location (SPEC §6.7); 0 = one per two CPUs, at least 4.
	SlotsPerRepo int `toml:"slots_per_repo"`
	// MeasuredBooking: book a flagged job at what kran measured for it,
	// capped by the flag (SPEC §6.6); false books the flag. nil: true.
	MeasuredBooking *bool `toml:"measured_booking"`
	Nice            int   `toml:"nice"`
	// CPUCap is what bounds a container job's CPUs here (SPEC §6.8):
	// "pool" lets every job use every CPU kran may use on this machine
	// (its CPUs less the reserve, one cpuset for all job containers) and
	// divides them under contention by weights in proportion to the jobs'
	// asks; "ask" (the default in this version, also "") caps each job at
	// its ask (`docker run --cpus`), as kran did before; "share" is the
	// pool with a ceiling per job, its share of the pool by ask beside the
	// container jobs running there, rewritten as jobs start and end, so a
	// job whose threads sleep and wake keeps its share against busy
	// neighbours.
	CPUCap string `toml:"cpu_cap,omitempty"`
	// CPUPool bounds the CPUs kran may use here (SPEC §6.8): the CPU pool
	// and what jobs are booked against, as if the CPU reserve were at
	// least the machine's CPUs less this many. 0 (the default): the
	// machine's CPUs less its reserve. For a Mac, the performance cores
	// its own work leaves free: a VM's vCPUs all slow down together once
	// more of them are busy than the host has free fast cores, which no
	// weight or ceiling inside the VM can see (measured 2026-11-30).
	CPUPool float64 `toml:"cpu_pool,omitempty"`
	// CPUShareLend: under "share", a job whose use stays well below its
	// share lends the part above its ask to the others until it needs it
	// again (SPEC §6.8). nil: on.
	CPUShareLend *bool `toml:"cpu_share_lend"`
	// StartDrained: a machine whose pause state was never set (by
	// `kran drain` or `kran resume`, from anywhere) starts drained, so it
	// joins the mesh without taking a job until it is resumed. After that
	// the last drain or resume holds across restarts.
	StartDrained bool `toml:"start_drained"`
	// What this machine takes from other machines (SPEC §6.11): only jobs
	// that name it, never a job matching a Refuse term, and (when set)
	// only jobs matching a Take term. Terms: "key", "key=value" (labels),
	// "owner:<kind|id>".
	PinnedOnly bool     `toml:"pinned_only"`
	Refuse     []string `toml:"refuse"`
	Take       []string `toml:"take"`
	// EnvAllow: the forwarded variable names other machines' jobs get
	// here (names, or prefixes ending in "*"); every other forwarded name
	// is dropped on this machine, kran's own are always kept
	// (proto.KeptEnv). Empty: all (SPEC §6.5).
	EnvAllow []string `toml:"env_allow"`
	// PauseFrom names the linked machines that may drain or resume this
	// one or set its reserve (SPEC §6.9, §6.13); empty: every linked
	// machine. Its own user always may.
	PauseFrom []string `toml:"pause_from"`
	// Hold keeps room back for a class of jobs (SPEC §6.12).
	Hold HoldConfig `toml:"hold"`
}

// HoldConfig is [accept.hold]: CPUs and Mem stay free for the jobs that
// match For (the accept rule's terms); every other job fits only while
// they stay free after it.
type HoldConfig struct {
	CPUs int      `toml:"cpus"`
	Mem  string   `toml:"mem"`
	For  []string `toml:"for"`
	// LendToRestartable lends the held room to jobs of other machines
	// outside the class that may be started again, while no job of the
	// class needs it; a job of the class that arrives ends as many of them
	// as it needs at once (SPEC §6.12). Off by default. LendMaxRun (default
	// 10m) bounds the estimated run of a job that borrows the room;
	// LendAfterQuiet (default 3m) is how long no job of the class must have
	// run there before the room is lent again.
	LendToRestartable bool   `toml:"lend_to_restartable"`
	LendMaxRun        string `toml:"lend_max_run"`
	LendAfterQuiet    string `toml:"lend_after_quiet"`
	// LendYieldGrace (default 1m): a final loan is protected for
	// LendMaxRun, but only until this long after a job of the class came
	// and waits for its room.
	LendYieldGrace string `toml:"lend_yield_grace,omitempty"`
	// ClassAtOnce is how many jobs of the class run here at once (SPEC
	// §6.12): nil (unset) or 2 keeps room for one more side of the class
	// from loans while one runs; 1 lends all the held room a running job
	// of the class leaves. A pointer, so an explicit 0 is told from unset
	// (and refused).
	ClassAtOnce *int `toml:"class_at_once,omitempty"`
	// PreferElsewhere: while a job of the class runs here, a job outside
	// it goes to another machine where it fits as well; it still runs
	// here when it fits nowhere else (SPEC §6.12). Off by default.
	PreferElsewhere bool `toml:"prefer_elsewhere,omitempty"`
}

// Lend is the hold's lending rule (nil: it lends nothing).
func (h HoldConfig) Lend() *proto.HoldLend {
	if !h.LendToRestartable {
		return nil
	}
	l := &proto.HoldLend{MaxRun: proto.DefaultHoldLendMaxRun, Quiet: proto.DefaultHoldLendQuiet, YieldGrace: proto.DefaultHoldLendYieldGrace}
	if d, err := time.ParseDuration(h.LendMaxRun); err == nil && h.LendMaxRun != "" {
		l.MaxRun = d.Seconds()
	}
	if d, err := time.ParseDuration(h.LendAfterQuiet); err == nil && h.LendAfterQuiet != "" {
		l.Quiet = d.Seconds()
	}
	if d, err := time.ParseDuration(h.LendYieldGrace); err == nil && h.LendYieldGrace != "" && d > 0 {
		l.YieldGrace = d.Seconds()
	}
	if h.ClassAtOnce != nil && *h.ClassAtOnce == 1 {
		l.ClassAtOnce = 1
	}
	return l
}

// Set reports whether a hold is configured.
func (h HoldConfig) Set() bool { return h.CPUs > 0 || h.Mem != "" || len(h.For) > 0 }

// MemBytes is accept.hold.mem in bytes (0 when unset or invalid).
func (h HoldConfig) MemBytes() int64 {
	n, _ := ParseSize(h.Mem)
	return n
}

type SubmitConfig struct {
	Prefer string `toml:"prefer"` // auto | local | remote
	// RerunEvicted: this machine's jobs may be started again when kran's
	// own memory lending ends one (SPEC §6.1 step 8, §6.3); only such a job
	// is placed on lent memory. Off by default: a command with side
	// effects must not run twice unasked. kran run --rerun-evicted and
	// --no-rerun-evicted override it per job.
	RerunEvicted bool `toml:"rerun_evicted"`
	// ScansAtOnce is how many working trees this machine scans at once for
	// jobs it places elsewhere (SPEC §6.7); 0 = the default, 2. Never
	// written when unset: an older build refuses the key.
	ScansAtOnce int `toml:"scans_at_once,omitempty"`
}

type UIConfig struct {
	// Listen is host:port, "" (disabled) or "tailscale".
	Listen string `toml:"listen"`
}

type RuntimeConfig struct {
	// JobSpoolBudget bounds the bytes that finished jobs' dirs hold on this
	// machine, e.g. "5GiB" (output spools go first, then whole dirs, oldest
	// first; running jobs never); "" = 5 GiB, "0" = no bound.
	JobSpoolBudget string `toml:"job_spool_budget"`
	// OriginSpoolBudget bounds the bytes that the output spools of jobs
	// this machine submitted and that are final hold here, e.g. "10GiB"
	// (oldest first; never one younger than a day); "" = 10 GiB, "0" = no
	// bound (the 7-day age still applies).
	OriginSpoolBudget string `toml:"origin_spool_budget,omitempty"`
	// BlobCap bounds the blob cache of synced files, e.g. "8GiB"; "" = 20
	// GiB (8 GiB on a Mac, whose Linux VM's disk shares the volume), at
	// most a tenth of the disk.
	BlobCap string `toml:"blob_cap"`
	// Native: whether other machines' jobs may run natively here, with
	// the owner's own toolchains, caches and volume (auto | true | false;
	// false: they run here only in the Linux container). This machine's
	// own jobs are not affected.
	Native struct {
		Enabled string `toml:"enabled"` // auto | true | false
	} `toml:"native"`
	Container struct {
		Enabled string `toml:"enabled"` // auto | true | false
		// CacheBudget bounds the shared caches of container jobs
		// (toolchains, module and package caches), e.g. "20GiB";
		// "" = min(20 GiB, a quarter of the Docker disk).
		CacheBudget string `toml:"cache_budget"`
		// CacheTrimMargin: below kran's disk reserve plus this much free
		// on the Docker disk, the caches are trimmed while container jobs
		// run (what may go beside them), up to reserve plus margin, e.g.
		// "10GiB"; "" = max(5 GiB, 5% of the Docker disk).
		CacheTrimMargin string `toml:"cache_trim_margin,omitempty"`
		// BuildCacheTrim is "on", "off" or unset: a node whose Docker disk
		// comes within the trim margin of kran's floor removes Docker's
		// build cache that nothing used for a day, once, as a step of its
		// own trim pass (SPEC §6.2). Never an image, a volume or a
		// container. Unset: on only where the engine is kran's own (the
		// lima or colima VM whose disk the node reads), off on a host's
		// Docker, Docker Desktop, OrbStack; "on" switches it on there too.
		BuildCacheTrim string `toml:"build_cache_trim,omitempty"`
		// OthersWindow: how far back the containers jobs left running in a
		// runtime with memory of its own are judged by what they held, e.g.
		// "10m" (between 1m and 1h); "" = 10 minutes.
		OthersWindow string `toml:"others_window,omitempty"`
		// OthersWakes: how many of those containers' largest steps back to
		// their peaks stay counted (0-16); unset = 2.
		OthersWakes *int `toml:"others_wakes"`
		// FreshHomeFor names the jobs (terms as accept.refuse) that run
		// with a fresh, empty home of their own and a PATH without the
		// shared volumes' bin directories: nothing an earlier job left in
		// the shared home runs before or as their first line (SPEC §6.8).
		FreshHomeFor []string `toml:"fresh_home_for"`
		// Fsync is "on" (default: jobs sync as written) or "off": the
		// job's own fsync-family calls are answered with 0 and not done
		// (a seccomp filter; files that outlive the job still sync,
		// SPEC §6.8, "fsync off").
		Fsync string `toml:"fsync"`
		// VMReturn is "on" (default) or "off": on a Mac whose VM takes
		// back what its guest frees (free page reporting), the node
		// reclaims the guest's page cache beyond a quarter of the VM, and
		// beyond a thirty-second while the Mac is short of memory, and
		// compacts the guest's free memory so the hypervisor can take it
		// (SPEC §6.3, "returning a VM's memory").
		VMReturn string `toml:"vm_return"`
		// HostTrimOffUntil (RFC 3339) keeps the reaper's trim for the host
		// under a Mac's VM disk off until then, e.g. through a measurement
		// window on that Mac; "" = on. The placement bound holds
		// regardless (SPEC §6.2, §6.3).
		HostTrimOffUntil string `toml:"host_trim_off_until"`
	} `toml:"container"`
}

// The I/O-pressure gate defaults (SPEC §6.3): percent and window.
const (
	DefaultIOPressureMax    = 50
	DefaultIOPressureWindow = "60s"
)

// How a job's CPU booking follows its use (SPEC §6.3): after this long of
// readings, by the most it used within the window; and the bounds of both.
const (
	DefaultCPULendAfter  = 45 * time.Second
	DefaultCPULendWindow = 90 * time.Second
	minCPULendAfter      = proto.CPULendAfterMin
	maxCPULendAfter      = proto.CPULendAfterMax
	minCPULendWindow     = proto.CPULendWindowMin
	// MaxCPULendWindow: a job's CPU peaks are kept this long at most.
	MaxCPULendWindow = proto.CPULendWindowMax
)

// CPULendDurations are accept.cpu_lend_after and cpu_lend_window (45 s and
// 90 s when unset or invalid).
func (c *Config) CPULendDurations() (after, window time.Duration) {
	after, window = DefaultCPULendAfter, DefaultCPULendWindow
	if d, err := time.ParseDuration(c.Accept.CPULendAfter); err == nil && d >= minCPULendAfter && d <= maxCPULendAfter {
		after = d
	}
	if d, err := time.ParseDuration(c.Accept.CPULendWindow); err == nil && d >= minCPULendWindow && d <= MaxCPULendWindow {
		window = d
	}
	return after, window
}

// IOPressureWindowDuration is accept.io_pressure_window (60 s when unset or invalid).
func (c *Config) IOPressureWindowDuration() time.Duration {
	if d, err := time.ParseDuration(c.Accept.IOPressureWindow); err == nil && d > 0 {
		return d
	}
	d, _ := time.ParseDuration(DefaultIOPressureWindow)
	return d
}

// Defaults returns the configuration used when no file exists.
func Defaults() Config {
	c := Config{
		Name:   DefaultName(),
		Accept: AcceptConfig{Enabled: true, ReserveCPUs: 2, ReserveMem: "8GiB", Nice: 10, IOPressureMax: DefaultIOPressureMax, IOPressureWindow: DefaultIOPressureWindow},
		Submit: SubmitConfig{Prefer: "auto"},
		UI:     UIConfig{Listen: "127.0.0.1:7270"},
	}
	c.Runtime.Container.Enabled = "auto"
	c.Runtime.Native.Enabled = "auto"
	return c
}

// DefaultName is the short lowercase hostname.
func DefaultName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "node"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return SanitizeName(h)
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// SanitizeName lowercases and replaces characters not allowed in node names.
func SanitizeName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_")
	if len(out) > 32 {
		out = out[:32]
	}
	if out == "" {
		return "node"
	}
	return out
}

// accept.cpu_cap values (SPEC §6.8).
const (
	CPUCapPool  = "pool"
	CPUCapAsk   = "ask"
	CPUCapShare = "share"
)

// ValidName reports whether s is usable as a node name.
func ValidName(s string) bool { return nameRe.MatchString(s) }

// Validate checks values and returns an error that says how to fix them.
func (c *Config) Validate() error {
	var errs []error
	if !ValidName(c.Name) {
		errs = append(errs, fmt.Errorf("name %q is not valid: use 1-32 chars of a-z, 0-9, - and _ (try %q)", c.Name, SanitizeName(c.Name)))
	}
	if c.Accept.ReserveCPUs < 0 {
		errs = append(errs, errors.New("accept.reserve_cpus must be 0 or more"))
	}
	if c.Accept.SlotsPerRepo < 0 {
		errs = append(errs, errors.New("accept.slots_per_repo must be 0 (one per two CPUs, at least 4) or more"))
	}
	if c.Accept.IOPressureMax < 0 || c.Accept.IOPressureMax > 100 {
		errs = append(errs, errors.New("accept.io_pressure_max must be 0 (off) to 100 (percent of time stalled on I/O)"))
	}
	if w := c.Accept.IOPressureWindow; w != "" {
		if d, err := time.ParseDuration(w); err != nil || d <= 0 {
			errs = append(errs, fmt.Errorf("accept.io_pressure_window = %q: use a duration such as \"60s\"", w))
		}
	}
	for _, d := range []struct {
		key, v   string
		min, max time.Duration
	}{
		{"accept.cpu_lend_after", c.Accept.CPULendAfter, minCPULendAfter, maxCPULendAfter},
		{"accept.cpu_lend_window", c.Accept.CPULendWindow, minCPULendWindow, MaxCPULendWindow},
	} {
		if d.v == "" {
			continue
		}
		if x, err := time.ParseDuration(d.v); err != nil || x < d.min || x > d.max {
			errs = append(errs, fmt.Errorf("%s = %q: use a duration from %s to %s", d.key, d.v, d.min, d.max))
		}
	}
	if c.Accept.MaxJobs < 0 {
		errs = append(errs, errors.New("accept.max_jobs must be 0 (unlimited) or more"))
	}
	if v := c.Accept.CPUCap; v != "" && v != CPUCapPool && v != CPUCapAsk && v != CPUCapShare {
		errs = append(errs, fmt.Errorf("accept.cpu_cap = %q: use \"share\" (every job may use the CPUs kran may use here, each at most its share by ask beside the running jobs), \"pool\" (every job may use every CPU kran may use here, divided by weights) or \"ask\" (each job capped at its ask)", v))
	}
	if c.Accept.Nice < 0 || c.Accept.Nice > 19 {
		errs = append(errs, errors.New("accept.nice must be between 0 and 19"))
	}
	for _, l := range []struct {
		key   string
		terms []string
	}{{"accept.refuse", c.Accept.Refuse}, {"accept.take", c.Accept.Take}} {
		for _, t := range l.terms {
			if !proto.ValidAcceptTerm(t) {
				errs = append(errs, fmt.Errorf("%s: %q is not a term; use \"key\", \"key=value\" (a job label) or \"owner:<kind or id>\"", l.key, t))
			}
		}
	}
	for _, p := range c.Accept.EnvAllow {
		if !proto.ValidEnvPattern(p) {
			errs = append(errs, fmt.Errorf("accept.env_allow: %q is not a variable name or a prefix ending in \"*\" (letters, digits and _, e.g. \"GOFLAGS\" or \"LK_*\")", p))
		}
	}
	for _, n := range c.Accept.PauseFrom {
		if !ValidName(n) {
			errs = append(errs, fmt.Errorf("accept.pause_from: %q is not a machine name (1-32 chars of a-z, 0-9, - and _)", n))
		}
	}
	if v := c.Runtime.Container.HostTrimOffUntil; v != "" {
		if _, err := time.Parse(time.RFC3339, v); err != nil {
			errs = append(errs, fmt.Errorf("runtime.container.host_trim_off_until: %q is not an RFC 3339 time (e.g. 2026-11-27T15:15:00Z)", v))
		}
	}
	switch c.Runtime.Container.Fsync {
	case "", "on", "off":
	default:
		errs = append(errs, fmt.Errorf("runtime.container.fsync: %q is not \"on\" or \"off\"", c.Runtime.Container.Fsync))
	}
	switch c.Runtime.Container.BuildCacheTrim {
	case "", "on", "off":
	default:
		errs = append(errs, fmt.Errorf("runtime.container.build_cache_trim: %q is not \"on\" or \"off\"", c.Runtime.Container.BuildCacheTrim))
	}
	switch c.Runtime.Container.VMReturn {
	case "", "on", "off":
	default:
		errs = append(errs, fmt.Errorf("runtime.container.vm_return: %q is not \"on\" or \"off\"", c.Runtime.Container.VMReturn))
	}
	for _, t := range c.Runtime.Container.FreshHomeFor {
		if !proto.ValidAcceptTerm(t) {
			errs = append(errs, fmt.Errorf("runtime.container.fresh_home_for: %q is not a term; use \"key\", \"key=value\" (a job label) or \"owner:<kind or id>\"", t))
		}
	}
	if h := c.Accept.Hold; h.Set() {
		if h.CPUs < 0 {
			errs = append(errs, errors.New("accept.hold.cpus must be 0 or more"))
		}
		if h.Mem != "" {
			if _, err := ParseSize(h.Mem); err != nil {
				errs = append(errs, fmt.Errorf("accept.hold.mem: %w", err))
			}
		}
		if h.CPUs == 0 && h.Mem == "" {
			errs = append(errs, errors.New("accept.hold holds nothing: set cpus, mem or both"))
		}
		if len(h.For) == 0 {
			errs = append(errs, errors.New("accept.hold.for is empty: name the jobs the room is held for (\"key\", \"key=value\" or \"owner:<kind or id>\")"))
		}
		for _, t := range h.For {
			if !proto.ValidAcceptTerm(t) {
				errs = append(errs, fmt.Errorf("accept.hold.for: %q is not a term; use \"key\", \"key=value\" (a job label) or \"owner:<kind or id>\"", t))
			}
		}
		// class_at_once: 1 or 2 only (an explicit 0 is not "unset"), and
		// 1 only where the hold lends: without lend_to_restartable it would
		// do nothing, and its owner expects loans beside the class.
		if n := h.ClassAtOnce; n != nil && *n != 1 && *n != proto.DefaultHoldClassAtOnce {
			errs = append(errs, fmt.Errorf("accept.hold.class_at_once = %d: use 1 (the class runs one job at a time here: all the held room a running one leaves is lent) or 2 (room for one more is kept from loans, the default), or remove the line", *n))
		}
		if n := h.ClassAtOnce; n != nil && *n == 1 && !h.LendToRestartable {
			errs = append(errs, errors.New("accept.hold.class_at_once = 1 does nothing while the hold lends nothing: set lend_to_restartable = true as well, or remove the line"))
		}
		for _, d := range []struct{ key, v string }{{"accept.hold.lend_max_run", h.LendMaxRun}, {"accept.hold.lend_after_quiet", h.LendAfterQuiet}, {"accept.hold.lend_yield_grace", h.LendYieldGrace}} {
			if d.v == "" {
				continue
			}
			if x, err := time.ParseDuration(d.v); err != nil || x < 0 || (d.key == "accept.hold.lend_yield_grace" && x == 0) {
				errs = append(errs, fmt.Errorf("%s = %q: use a duration such as \"10m\" or \"90s\"", d.key, d.v))
			}
		}
	}
	if c.Accept.Lend != nil {
		for _, l := range *c.Accept.Lend {
			if l != proto.LendCPUs && l != proto.LendMem {
				errs = append(errs, fmt.Errorf("accept.lend: %q is not something kran lends; use [], [\"cpus\"] or [\"cpus\", \"mem\"]", l))
			}
		}
	}
	if c.Accept.CPUPool < 0 {
		errs = append(errs, fmt.Errorf("accept.cpu_pool = %g; use 0 (the machine's CPUs less its reserve) or the CPUs kran may use here, at least 1", c.Accept.CPUPool))
	} else if c.Accept.CPUPool > 0 && c.Accept.CPUPool < 1 {
		errs = append(errs, fmt.Errorf("accept.cpu_pool = %g; use at least 1 CPU (or 0: the machine's CPUs less its reserve)", c.Accept.CPUPool))
	}
	if c.Accept.CPUAsks != 0 && c.Accept.CPUAsks < 1 {
		errs = append(errs, fmt.Errorf("accept.cpu_asks = %g; use 1 or more (0: the default, 3)", c.Accept.CPUAsks))
	}
	if c.Accept.MemAsks != 0 && c.Accept.MemAsks < 1 {
		errs = append(errs, fmt.Errorf("accept.mem_asks = %g; use 1 or more (0: the default, 1.25)", c.Accept.MemAsks))
	}
	if _, err := ParseSize(c.Accept.ReserveMem); err != nil {
		errs = append(errs, fmt.Errorf("accept.reserve_mem: %w", err))
	}
	if c.Submit.ScansAtOnce < 0 {
		errs = append(errs, fmt.Errorf("submit.scans_at_once = %d; use 1 or more (0: the default, 2)", c.Submit.ScansAtOnce))
	}
	switch c.Submit.Prefer {
	case "auto", "local", "remote":
	default:
		errs = append(errs, fmt.Errorf("submit.prefer = %q; use auto, local or remote", c.Submit.Prefer))
	}
	if b := c.Accept.DiskReserve; b != "" {
		if _, err := ParseSize(b); err != nil {
			errs = append(errs, fmt.Errorf("accept.disk_reserve: %w", err))
		}
	}
	if b := c.Runtime.OriginSpoolBudget; b != "" {
		if _, err := ParseSize(b); err != nil {
			errs = append(errs, fmt.Errorf("runtime.origin_spool_budget: %w", err))
		}
	}
	if b := c.Runtime.JobSpoolBudget; b != "" {
		if _, err := ParseSize(b); err != nil {
			errs = append(errs, fmt.Errorf("runtime.job_spool_budget: %w", err))
		}
	}
	if b := c.Runtime.BlobCap; b != "" {
		if n, err := ParseSize(b); err != nil || n <= 0 {
			errs = append(errs, fmt.Errorf("runtime.blob_cap: %q is not a size above zero (e.g. \"8GiB\")", b))
		}
	}
	if b := c.Runtime.Container.CacheBudget; b != "" {
		if _, err := ParseSize(b); err != nil {
			errs = append(errs, fmt.Errorf("runtime.container.cache_budget: %w", err))
		}
	}
	if b := c.Runtime.Container.CacheTrimMargin; b != "" {
		if _, err := ParseSize(b); err != nil {
			errs = append(errs, fmt.Errorf("runtime.container.cache_trim_margin: %w", err))
		}
	}
	if v := c.Runtime.Container.OthersWindow; v != "" {
		if d, err := time.ParseDuration(v); err != nil || d < time.Minute || d > time.Hour {
			errs = append(errs, fmt.Errorf("runtime.container.others_window: %q is not a duration between 1m and 1h (e.g. \"10m\")", v))
		}
	}
	if n := c.Runtime.Container.OthersWakes; n != nil && (*n < 0 || *n > 16) {
		errs = append(errs, fmt.Errorf("runtime.container.others_wakes = %d; use 0 to 16", *n))
	}
	switch c.Runtime.Container.Enabled {
	case "auto", "true", "false":
	default:
		errs = append(errs, fmt.Errorf("runtime.container.enabled = %q; use auto, true or false", c.Runtime.Container.Enabled))
	}
	switch c.Runtime.Native.Enabled {
	case "", "auto", "true", "false":
	default:
		errs = append(errs, fmt.Errorf("runtime.native.enabled = %q; use auto, true or false", c.Runtime.Native.Enabled))
	}
	return errors.Join(errs...)
}

// ReserveMemBytes returns accept.reserve_mem in bytes (0 when invalid).
func (c *Config) ReserveMemBytes() int64 {
	n, _ := ParseSize(c.Accept.ReserveMem)
	return n
}

// RealUse reports whether this machine books memory by real use
// (accept.real_use_booking): on unless turned off.
func (c *Config) RealUse() bool {
	return c.Accept.RealUseBooking == nil || *c.Accept.RealUseBooking
}

// PreferMode maps submit.prefer to the proto type.
func (c *Config) PreferMode() proto.Prefer { return proto.Prefer(c.Submit.Prefer) }

// Load reads path (default paths.ConfigFile()). A missing file yields the
// defaults; a broken file yields an error naming the file and line.
func Load(path string) (*Config, error) {
	if path == "" {
		path = paths.ConfigFile()
	}
	c := Defaults()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &c, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	dec := toml.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		var de *toml.DecodeError
		if errors.As(err, &de) {
			row, col := de.Position()
			return nil, fmt.Errorf("%s:%d:%d: %s (fix the file or delete it to use defaults)", path, row, col, de.Error())
		}
		var sm *toml.StrictMissingError
		if errors.As(err, &sm) {
			return nil, fmt.Errorf("%s: unknown setting:\n%s", path, sm.String())
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if c.Name == "" {
		c.Name = DefaultName()
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

// Save validates and writes the config atomically with mode 0600.
func Save(path string, c *Config) error {
	if path == "" {
		path = paths.ConfigFile()
	}
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := toml.Marshal(c)
	if err != nil {
		return err
	}
	header := "# kran configuration. Every setting is optional; see docs/ or `kran status`.\n"
	return WriteFileAtomic(path, append([]byte(header), data...), 0o600)
}

// Update runs a locked read-modify-write on config.toml.
func Update(path string, fn func(*Config) error) error {
	if path == "" {
		path = paths.ConfigFile()
	}
	return WithLock(path, func() error {
		c, err := Load(path)
		if err != nil {
			return err
		}
		if err := fn(c); err != nil {
			return err
		}
		return Save(path, c)
	})
}

// SetName writes only the node name into config.toml, keeping every other
// key the user set (defaults stay implicit so they can improve later).
func SetName(path, name string) error {
	if path == "" {
		path = paths.ConfigFile()
	}
	if !ValidName(name) {
		return fmt.Errorf("name %q is not valid: use 1-32 chars of a-z, 0-9, - and _ (try %q)", name, SanitizeName(name))
	}
	return WithLock(path, func() error {
		raw := map[string]any{}
		data, err := os.ReadFile(path)
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			return fmt.Errorf("read %s: %w", path, err)
		default:
			if err := toml.Unmarshal(data, &raw); err != nil {
				return fmt.Errorf("%s is not valid TOML (%v); fix or delete it, then retry", path, err)
			}
		}
		raw["name"] = name
		out, err := toml.Marshal(raw)
		if err != nil {
			return err
		}
		return WriteFileAtomic(path, out, 0o600)
	})
}

// RootlessOptInFile is the file beside config.toml whose presence is the
// owner's opt-in to the --needs rootless-engine class (SPEC §6.15): this
// machine offers it once its daemon's probe reads "ok". A file of its own,
// not a key of config.toml, which an older kran would refuse: a machine
// rolled back to an older kran starts with the file in place (and ignores
// it), and `kran upgrade` refuses such a version while the file is there.
const RootlessOptInFile = "accept-rootless-engine"

// RootlessOptIn reports whether the opt-in file is in the config dir dir.
func RootlessOptIn(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, RootlessOptInFile))
	return err == nil
}
