package daemon

// Adapters over internal/config: the daemon only sees NodeConfig,
// PeerConfig and PeerSource, so tests can feed them directly.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/scheduler"
	"github.com/hafencity-dev/kran/internal/workspace"
)

// NodeConfig is this node's config.toml with defaults applied.
type NodeConfig struct {
	Name   string
	ID     string
	Accept AcceptConfig
	Prefer string // auto | local | remote
	// ScansAtOnce is submit.scans_at_once (0: the default).
	ScansAtOnce int
	// UIListen is the UI listener address ("" = disabled, "tailscale" =
	// the tailscale IP on port 7270).
	UIListen         string
	ContainerEnabled string // auto | true | false
	// NativeOff: runtime.native.enabled = "false": other machines' jobs do
	// not run natively here (this machine's own do).
	NativeOff   bool
	CacheBudget int64 // runtime.container.cache_budget in bytes (0 = automatic)
	// CacheTrimMargin: runtime.container.cache_trim_margin in bytes (0 = automatic)
	CacheTrimMargin int64
	// OthersWindow and OthersWakes: runtime.container.others_window and
	// others_wakes (0 and nil = the defaults).
	OthersWindow time.Duration
	OthersWakes  *int
	// JobSpoolBudget: runtime.job_spool_budget in bytes (0 = the default,
	// below zero = no bound); BlobCap: runtime.blob_cap (0 = the default).
	JobSpoolBudget, BlobCap int64
	// OriginSpoolBudget: runtime.origin_spool_budget in bytes (0 = the
	// default, below zero = no bound).
	OriginSpoolBudget int64
	// FreshHomeFor: runtime.container.fresh_home_for (SPEC §6.8).
	FreshHomeFor []string
	// FsyncOff: runtime.container.fsync = "off" (SPEC §6.8).
	FsyncOff bool
	// VMReturnOff: runtime.container.vm_return = "off" (SPEC §6.3).
	VMReturnOff bool
	// BuildCacheOff: runtime.container.build_cache_trim = "off" (SPEC §6.2).
	BuildCacheOff bool
	// BuildCacheOn: runtime.container.build_cache_trim = "on".
	BuildCacheOn bool
	// HostTrimOffUntil: runtime.container.host_trim_off_until (zero: on).
	HostTrimOffUntil time.Time
	DiskReserve      int64 // accept.disk_reserve in bytes (0 = automatic)
	SlotsPerRepo     int   // accept.slots_per_repo (0 = one per two CPUs, at least 4)
}

type AcceptConfig struct {
	Enabled     bool
	ReserveCPUs float64
	ReserveMem  int64
	MaxJobs     int
	Nice        int
	// CPUCap is accept.cpu_cap ("" = "ask" in this version; SPEC §6.8).
	CPUCap string
	// CPUPool is accept.cpu_pool (0: none): the reserve in force is at
	// least the machine's CPUs less this many (reserve.go).
	CPUPool float64
	// CPUShareLend is accept.cpu_share_lend (nil: on).
	CPUShareLend *bool
	// IOPressureMax and IOPressureWindow: accept.io_pressure_max (percent,
	// 0 = off) and io_pressure_window (0 = 60 s); SPEC §6.3.
	IOPressureMax    float64
	IOPressureWindow time.Duration
	// StartDrained is accept.start_drained (config.AcceptConfig).
	StartDrained bool
	// Rule is accept.pinned_only, refuse and take (SPEC §6.11).
	Rule proto.AcceptRule
	// PauseFrom is accept.pause_from (SPEC §6.9, §6.13): who may drain or
	// resume this machine or set its reserve; empty: every linked machine.
	PauseFrom []string
	// Lend is accept.lend (nil: the default, CPUs only); CPUAsks and
	// MemAsks accept.cpu_asks and mem_asks (0: the defaults).
	Lend             *[]string
	CPUAsks, MemAsks float64
	// CPULendAfter and CPULendWindow are accept.cpu_lend_after and
	// cpu_lend_window (0: the defaults, 45 s and 90 s; SPEC §6.3).
	CPULendAfter, CPULendWindow time.Duration
	// MeasuredBooking is accept.measured_booking (nil: on; SPEC §6.6).
	MeasuredBooking *bool
	// RootlessEngine: the owner's opt-in file (config.RootlessOptInFile,
	// SPEC §6.15) is in the config dir: this machine offers --needs
	// rootless-engine once its probe reads "ok".
	RootlessEngine bool
	// RealUse is accept.real_use_booking (SPEC §6.3): memory is booked by
	// real use and lent here whatever Lend says of memory. Loaded configs
	// have it on unless turned off; a NodeConfig built by hand without it
	// lends memory only where Lend names it.
	RealUse bool
}

// measuredBooking reports whether this node books flagged jobs by
// measurement (proto.NodeState.MeasuredBooking): on unless turned off.
func (a AcceptConfig) measuredBooking() bool {
	return a.MeasuredBooking == nil || *a.MeasuredBooking
}

// Defaults of what a node lends and how much may be asked for together
// (SPEC §6.3): CPUs, an overcommitted one slows and kills nothing, at most
// three times the CPUs kran may book; memory up to 1.5x asks (guarded by
// real live memory, MemCurve remaining-peak, lendStop, and closed-loop
// squeeze).
const (
	defaultCPUAsks = 3.0
	defaultMemAsks = 1.5
)

// cpuLend is how this node books a lending job's CPUs by its use
// (proto.NodeState.CPULend, SPEC §6.3).
func (a AcceptConfig) cpuLend() *proto.CPULend {
	after, window := a.CPULendAfter, a.CPULendWindow
	if after <= 0 {
		after = config.DefaultCPULendAfter
	}
	if window <= 0 {
		window = config.DefaultCPULendWindow
	}
	return &proto.CPULend{AfterSeconds: after.Seconds(), WindowSeconds: window.Seconds()}
}

// lends is what this node lends (proto.NodeState.Lends).
//
// Booking memory by real use (accept.real_use_booking, on by default)
// lends memory whatever accept.lend says: what a job booked beyond its real
// use is room other jobs may use (SPEC §6.3). accept.lend then decides the
// CPUs.
func (a AcceptConfig) lends() []string {
	out := []string{proto.LendCPUs}
	if a.Lend != nil {
		out = append([]string{}, *a.Lend...)
	}
	if a.RealUse && !proto.LendsWhat(out, proto.LendMem) {
		out = append(out, proto.LendMem)
	}
	return out
}

// askLimit is the most the jobs here may ask for together now: while a job
// of this node's hold class is booked here (classUse), the CPUs at most
// scheduler.CPUAsksBesideClass × the CPUs kran may use (SPEC §6.3, §6.12),
// as this node's own admission bounds them, so an origin that does not
// know that rule places by it too.
func (a AcceptConfig) askLimit(capacity proto.Resources, classUse *proto.Resources) *proto.Resources {
	c, m := a.CPUAsks, a.MemAsks
	if c <= 0 {
		c = defaultCPUAsks
	}
	if m <= 0 {
		m = defaultMemAsks
	}
	if a.Rule.Hold != nil && classUse != nil && (classUse.CPUs > 0 || classUse.Mem > 0) {
		c = min(c, scheduler.CPUAsksBesideClass)
	}
	return &proto.Resources{CPUs: capacity.CPUs * c, Mem: int64(float64(capacity.Mem) * m)}
}

// DefaultUIListen is the default UI address.
const DefaultUIListen = "127.0.0.1:7270"

func defaultNodeConfig() NodeConfig {
	return NodeConfig{
		Name:             defaultNodeName(),
		Accept:           AcceptConfig{Enabled: true, ReserveCPUs: 2, ReserveMem: 8 << 30, Nice: 10, IOPressureMax: config.DefaultIOPressureMax, IOPressureWindow: 60 * time.Second, RealUse: true},
		Prefer:           "auto",
		UIListen:         DefaultUIListen,
		ContainerEnabled: "auto",
	}
}

func defaultNodeName() string { return config.DefaultName() }

// loadNodeConfig reads config.toml (missing file = defaults) and the node
// ID from <config dir>/node_id.
func loadNodeConfig(dir string) (NodeConfig, error) {
	c, err := config.Load(filepath.Join(dir, "config.toml"))
	if err != nil {
		return defaultNodeConfig(), err
	}
	after, window := c.CPULendDurations()
	nc := NodeConfig{
		Name: c.Name,
		Accept: AcceptConfig{
			Enabled:      c.Accept.Enabled,
			ReserveCPUs:  float64(c.Accept.ReserveCPUs),
			ReserveMem:   c.ReserveMemBytes(),
			MaxJobs:      c.Accept.MaxJobs,
			Nice:         c.Accept.Nice,
			CPUCap:       c.Accept.CPUCap,
			CPUPool:      c.Accept.CPUPool,
			CPUShareLend: c.Accept.CPUShareLend,

			IOPressureMax:    float64(c.Accept.IOPressureMax),
			IOPressureWindow: c.IOPressureWindowDuration(),

			StartDrained:    c.Accept.StartDrained,
			Rule:            proto.AcceptRule{PinnedOnly: c.Accept.PinnedOnly, Refuse: c.Accept.Refuse, Take: c.Accept.Take, EnvAllow: c.Accept.EnvAllow},
			PauseFrom:       c.Accept.PauseFrom,
			MeasuredBooking: c.Accept.MeasuredBooking,
			Lend:            c.Accept.Lend,
			CPUAsks:         c.Accept.CPUAsks,
			MemAsks:         c.Accept.MemAsks,
			CPULendAfter:    after,
			CPULendWindow:   window,
			RealUse:         c.RealUse(),
			RootlessEngine:  config.RootlessOptIn(dir),
		},
		Prefer:           c.Submit.Prefer,
		ScansAtOnce:      c.Submit.ScansAtOnce,
		SlotsPerRepo:     c.Accept.SlotsPerRepo,
		UIListen:         c.UI.Listen,
		ContainerEnabled: c.Runtime.Container.Enabled,
		FreshHomeFor:     c.Runtime.Container.FreshHomeFor,
		FsyncOff:         c.Runtime.Container.Fsync == "off",
		VMReturnOff:      c.Runtime.Container.VMReturn == "off",
		BuildCacheOff:    c.Runtime.Container.BuildCacheTrim == "off",
		BuildCacheOn:     c.Runtime.Container.BuildCacheTrim == "on",
		OthersWakes:      c.Runtime.Container.OthersWakes,
		NativeOff:        c.Runtime.Native.Enabled == "false",
	}
	if h := c.Accept.Hold; h.Set() {
		nc.Accept.Rule.Hold = &proto.AcceptHold{CPUs: float64(h.CPUs), Mem: h.MemBytes(), For: h.For, Lend: h.Lend(), PreferElsewhere: h.PreferElsewhere}
	}
	if v := c.Runtime.Container.HostTrimOffUntil; v != "" {
		nc.HostTrimOffUntil, _ = time.Parse(time.RFC3339, v)
	}
	if v := c.Runtime.Container.OthersWindow; v != "" {
		nc.OthersWindow, _ = time.ParseDuration(v)
	}
	if b := c.Runtime.Container.CacheBudget; b != "" {
		nc.CacheBudget, _ = config.ParseSize(b)
	}
	if b := c.Runtime.Container.CacheTrimMargin; b != "" {
		nc.CacheTrimMargin, _ = config.ParseSize(b)
	}
	if b := c.Runtime.OriginSpoolBudget; b != "" {
		if nc.OriginSpoolBudget, _ = config.ParseSize(b); nc.OriginSpoolBudget == 0 {
			nc.OriginSpoolBudget = -1
		}
	}
	if b := c.Runtime.JobSpoolBudget; b != "" {
		if nc.JobSpoolBudget, _ = config.ParseSize(b); nc.JobSpoolBudget == 0 {
			nc.JobSpoolBudget = -1
		}
	}
	if b := c.Runtime.BlobCap; b != "" {
		nc.BlobCap, _ = config.ParseSize(b)
	}
	if b := c.Accept.DiskReserve; b != "" {
		nc.DiskReserve, _ = config.ParseSize(b)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "node_id")); err == nil {
		nc.ID = strings.TrimSpace(string(b))
	}
	return nc, nil
}

// ParseSize parses "8GiB", "512MiB", … (config.ParseSize).
func ParseSize(s string) (int64, error) { return config.ParseSize(s) }

// PeerConfig is one [[peer]] of peers.toml.
type PeerConfig struct {
	Name      string    `toml:"name"`
	ID        string    `toml:"id"`
	Addresses []string  `toml:"addresses"`
	User      string    `toml:"user"`
	HostKey   string    `toml:"host_key"`
	KranPath  string    `toml:"kran_path"`
	Direction string    `toml:"direction"` // both | outbound | inbound
	LinkedAt  time.Time `toml:"linked_at"`
	// PreferredAddress won the last address race; tried first.
	PreferredAddress string `toml:"preferred_address"`
}

func (p PeerConfig) dials() bool { return p.Direction != "inbound" }

func (p PeerConfig) sameConnection(o PeerConfig) bool {
	return p.ID == o.ID && p.User == o.User && p.HostKey == o.HostKey &&
		p.Direction == o.Direction && strings.Join(p.Addresses, ",") == strings.Join(o.Addresses, ",")
}

// PeerSource supplies the peer list. Stamp is cheap and changes whenever
// Load would return something different (file mtime and size).
type PeerSource interface {
	Stamp() string
	Load() ([]PeerConfig, error)
}

type filePeerSource struct{ path string }

func (f filePeerSource) Stamp() string {
	st, err := os.Stat(f.path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size())
}

func (f filePeerSource) Load() ([]PeerConfig, error) {
	ps, err := config.LoadPeers(f.path)
	if err != nil {
		return nil, err
	}
	var out []PeerConfig
	seen := map[string]bool{}
	for _, p := range ps.Peer {
		if p.Name == "" || seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		dir := p.Direction
		if dir == "" {
			dir = "both"
		}
		out = append(out, PeerConfig{Name: p.Name, ID: p.ID, Addresses: p.Addresses, User: p.User, HostKey: p.HostKey,
			KranPath: p.KranPath, Direction: dir, LinkedAt: p.LinkedAt, PreferredAddress: p.PreferredAddress})
	}
	return out, nil
}

// savePreferred records the address that won the race in peers.toml.
func (f filePeerSource) savePreferred(name, addr string) error {
	return config.UpdatePeers(f.path, func(ps *config.Peers) error {
		if p, ok := ps.Find(name); ok {
			p.PreferredAddress = addr
		}
		return nil
	})
}

// scanSlots is how many working trees the machine scans at once.
func (c NodeConfig) scanSlots() int {
	if c.ScansAtOnce > 0 {
		return c.ScansAtOnce
	}
	return workspace.ScanSlots
}
