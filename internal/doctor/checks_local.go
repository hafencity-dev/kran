package doctor

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hafencity-dev/kran/internal/config"
	"github.com/hafencity-dev/kran/internal/paths"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/service"
)

func (c *checker) checkIdentity(ctx context.Context) {
	if config.NodeID() == "" {
		r := Result{ID: "identity.node", Title: "node ID", Level: Fail, Detail: "no node ID yet; this machine has not been set up", Fix: "kran setup"}
		r.fix = func(context.Context) error { _, _, err := config.EnsureNodeID(); return err }
		c.add(r)
	} else {
		c.add(Result{ID: "identity.node", Title: "node ID", Level: OK})
	}
	if _, err := config.PublicKey(); err != nil {
		r := Result{ID: "identity.key", Title: "kran SSH key", Level: Fail, Detail: "missing: " + paths.KeyFile(), Fix: "kran setup"}
		r.fix = func(context.Context) error {
			cfg, err := config.Load("")
			if err != nil {
				return err
			}
			_, _, err = config.EnsureKey(cfg.Name)
			return err
		}
		c.add(r)
	} else {
		c.add(Result{ID: "identity.key", Title: "kran SSH key", Level: OK})
	}
	if _, err := config.Load(""); err != nil {
		c.add(Result{ID: "config", Title: "config.toml", Level: Fail, Detail: err.Error(), Fix: "edit " + paths.ConfigFile() + " or delete it to use defaults"})
	}
}

// checkFiles verifies SPEC §9: private dirs and files, 0600 sockets.
func (c *checker) checkFiles(ctx context.Context) {
	type item struct {
		path string
		max  os.FileMode // permitted bits
		dir  bool
	}
	items := []item{
		{paths.ConfigDir(), 0o700, true}, {paths.StateDir(), 0o700, true}, {paths.RuntimeDir(), 0o700, true},
		{paths.KeyFile(), 0o600, false}, {paths.PeersFile(), 0o600, false}, {paths.ConfigFile(), 0o600, false},
		{paths.Socket(), 0o600, false}, {paths.PeerSocket(), 0o600, false}, {paths.TokenFile(), 0o600, false}, {paths.DBFile(), 0o600, false},
	}
	var bad []string
	for _, it := range items {
		st, err := os.Stat(it.path)
		if err != nil {
			continue
		}
		if st.Mode().Perm()&^it.max != 0 {
			bad = append(bad, fmt.Sprintf("%s is %04o, should be %04o", it.path, st.Mode().Perm(), it.max))
		}
	}
	if len(bad) == 0 {
		c.add(Result{ID: "files.perms", Title: "file permissions", Level: OK})
		return
	}
	r := Result{ID: "files.perms", Title: "file permissions", Level: Warn, Detail: strings.Join(bad, "; "),
		Fix: "chmod the listed paths (kran doctor --fix does it)"}
	r.fix = func(context.Context) error {
		for _, it := range items {
			st, err := os.Stat(it.path)
			if err != nil || st.Mode().Perm()&^it.max == 0 {
				continue
			}
			if err := os.Chmod(it.path, st.Mode().Perm()&it.max); err != nil {
				return err
			}
		}
		return nil
	}
	c.add(r)
}

func (c *checker) checkService(ctx context.Context) {
	c.connect(ctx)
	if c.o.Service == nil {
		return
	}
	m, err := c.o.Service()
	if err != nil {
		lvl := Warn
		if c.daemon != nil {
			lvl = Info
		}
		c.add(Result{ID: "service", Title: "background service", Level: lvl, Detail: err.Error(), Fix: "run `kran daemon` in a terminal or under your own supervisor"})
		return
	}
	st, err := m.Status(ctx)
	if err != nil {
		c.add(Result{ID: "service", Title: "background service", Level: Warn, Detail: err.Error()})
		return
	}
	switch {
	case st.NoGUI && !st.Running && (!st.Installed || st.Mode == "launchd-agent"):
		// A LaunchAgent cannot load without a GUI login. kran copes: incoming
		// connections start the daemon, so this is a mode, not a fault.
		d := "on-demand: no GUI login session on this Mac, so the daemon starts when a job or a linked machine connects"
		if c.daemon != nil {
			d += " (running now)"
		}
		c.add(Result{ID: "service", Title: "background service", Level: OK,
			Detail: d + "; to keep it running permanently: kran service install --system"})
	case !st.Installed:
		r := Result{ID: "service", Title: "background service", Level: Fail, Detail: "not installed, so kran stops when you log out or reboot", Fix: "kran service install"}
		r.fix = func(ctx context.Context) error { _, err := m.Install(ctx); return err }
		c.add(r)
	case !st.Running:
		r := Result{ID: "service", Title: "background service", Level: Fail, Detail: "installed but not running" + logTail(st.LogPath), Fix: "kran service start"}
		r.fix = func(ctx context.Context) error { return m.Start(ctx) }
		c.add(r)
	case c.daemon == nil:
		c.add(Result{ID: "service", Title: "background service", Level: Fail,
			Detail: fmt.Sprintf("running (pid %d) but the daemon does not answer on %s%s", st.PID, paths.Socket(), logTail(st.LogPath)),
			Fix:    "kran service restart --force"})
	default:
		c.add(Result{ID: "service", Title: "background service", Level: OK, Detail: fmt.Sprintf("%s, pid %d", modeText(st.Mode, st.Manager), st.PID)})
	}
	if st.Installed && st.Outdated {
		detail := st.UnitPath + " was written by an older kran: the daemon runs without the scheduling priority that keeps it responsive (and its links up) on a loaded machine"
		r := Result{ID: "service.unit", Title: "service definition", Level: Warn, Detail: detail,
			Fix: "kran doctor --fix (or kran service install), then kran service restart"}
		r.fix = func(ctx context.Context) error { _, err := m.Refresh(ctx); return err }
		c.add(r)
	}
	if st.Linger != nil && !*st.Linger {
		r := Result{ID: "linger", Title: "stays running after logout", Level: Warn,
			Detail: "systemd stops your user services when you log out, so jobs from other machines would stop being accepted",
			Fix:    "loginctl enable-linger $USER"}
		r.fix = func(ctx context.Context) error { return service.EnableLinger(ctx, service.Options{}) }
		c.add(r)
	}
}

// logTail returns the last few lines of a log file for context.
func logTail(path string) string {
	if path == "" {
		path = paths.LogFile()
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if len(lines) > 3 {
			lines = lines[1:]
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "; last log lines (" + filepath.Base(path) + "): " + strings.Join(lines, " | ")
}

func (c *checker) checkLocalResources(ctx context.Context) {
	free, total, err := c.o.DiskFree(paths.StateDir())
	if err != nil {
		return
	}
	floor := proto.DiskFloor(total)
	detail := fmt.Sprintf("%s free of %s", gib(free), gib(total))
	if free < floor {
		c.add(Result{ID: "disk", Title: "disk space", Level: Warn, Detail: detail + fmt.Sprintf("; below kran's floor of %s, so this machine refuses remote jobs", gib(floor)),
			Fix: "free space or run `docker system prune` / clear build caches; kran trims its own blob cache automatically"})
		return
	}
	c.add(Result{ID: "disk", Title: "disk space", Level: OK, Detail: detail})
}

func gib(n int64) string { return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30)) }

// modeText names how the daemon is supervised.
func modeText(mode, manager string) string {
	switch mode {
	case "launchd-agent":
		return "launchd agent"
	case "launchd-system":
		return "launchd system daemon"
	case "systemd":
		return "systemd user unit"
	}
	return manager
}

// checkNativeVolume advises a Mac that offers its native runtime to other
// machines' jobs while the volume their copies live on matches file names
// regardless of case: a repository with names that differ only in case is
// copied wrongly there, and native jobs use the owner's own toolchains and
// keyring. Advice, not a refusal: runtime.native.enabled = false keeps
// other machines' jobs in the Linux container (SPEC §6.8).
func (c *checker) checkNativeVolume() {
	if c.o.GOOS != "darwin" {
		return
	}
	if cfg, err := c.o.Config(); err == nil && cfg != nil && cfg.Runtime.Native.Enabled == "false" {
		return
	}
	insensitive, err := c.o.CaseInsensitive(c.o.SlotsDir)
	if err != nil || !insensitive {
		return
	}
	c.add(Result{ID: "native_case", Title: "native runs on a case-insensitive volume", Level: Info,
		Detail: "this machine runs other machines' jobs natively, and the volume of " + c.o.SlotsDir + " matches file names regardless of case: a repository with names that differ only in case is copied wrongly there, and native jobs use your own toolchains and keyring",
		Fix:    "set enabled = \"false\" under [runtime.native] in config.toml (then kran service restart) to run other machines' jobs here only in the Linux container"})
}

// caseInsensitive probes dir's volume: it creates a file with a lower-case
// name in dir and looks it up in upper case, then removes it by its exact
// name. A missing dir is created as kran would.
func caseInsensitive(dir string) (bool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(dir, ".kran-case-probe-")
	if err != nil {
		return false, err
	}
	name := f.Name()
	f.Close()
	defer os.Remove(name)
	base := filepath.Base(name)
	_, err = os.Stat(filepath.Join(dir, strings.ToUpper(base)))
	return err == nil, nil
}

// checkOriginSpool warns when the output this machine keeps of the final
// jobs it submitted is over runtime.origin_spool_budget, and says why, by
// the daemon's own count (its last hourly pass: the same spools it keeps,
// final jobs only): the daemon trims oldest first, but never a spool
// younger than a day, so a last day that alone exceeds the budget keeps it
// over. Without a daemon that counts (older, or none yet) it says nothing.
func (c *checker) checkOriginSpool() {
	var o *proto.OriginSpoolStatus
	if c.state != nil {
		for _, n := range c.state.Nodes {
			if n.Self {
				o = n.OriginSpool
			}
		}
	}
	if o == nil || o.Budget < 0 {
		return
	}
	detail := fmt.Sprintf("%s of final jobs' output kept here, budget %s", gib(o.Kept), gib(o.Budget))
	if o.Kept <= o.Budget {
		c.add(Result{ID: "origin.spool", Title: "job output kept here", Level: OK, Detail: detail})
		return
	}
	why := "the daemon trims it every hour, oldest first; `kran trim` does it now"
	if o.Day > o.Budget {
		why = fmt.Sprintf("the last day alone holds %s, which stays so that kran logs of the last day works (jobs that stream artifacts through their output fill it)", gib(o.Day))
	}
	c.add(Result{ID: "origin.spool", Title: "job output kept here", Level: Warn, Detail: detail + "; over it: " + why,
		Fix: "raise runtime.origin_spool_budget, or stream large artifacts another way than through stdout"})
}

// checkLoopback warns about every machine whose closed 127.0.0.1 ports do
// not refuse, by its own daemon's reading (SPEC §6.14); it says nothing of
// any other reading, nor of an offline machine or an older kran.
func (c *checker) checkLoopback() {
	if c.state == nil {
		return
	}
	for _, n := range c.state.Nodes {
		if c.o.Node != "" && n.Info.Name != c.o.Node || n.Status == proto.NodeOffline {
			continue
		}
		detail := n.LoopbackWords()
		if detail == "" {
			continue
		}
		if n.LoopbackRefusal.WSL {
			detail += " (upstream bug microsoft/WSL#10855)"
		}
		c.add(Result{ID: "loopback.refusal", Title: "closed loopback ports on " + n.Info.Name, Level: Warn, Node: n.Info.Name, Detail: detail,
			Fix: "kran changes no routing or network setting; the machine's owner chooses a cure (kran's SPEC §6.14 names three)"})
	}
}

// checkRootlessEngine reports every machine whose owner opted in to the
// --needs rootless-engine class (SPEC §6.15), by its own daemon's probe:
// "ok" passes (it offers the need), "blocked" warns with the failed check,
// "unknown" is said as such. A machine that did not opt in (or an older
// kran) sends no reading and is not named.
func (c *checker) checkRootlessEngine() {
	if c.state == nil {
		return
	}
	for _, n := range c.state.Nodes {
		r := n.RootlessEngine
		if c.o.Node != "" && n.Info.Name != c.o.Node || n.Status == proto.NodeOffline || r == nil {
			continue
		}
		res := Result{ID: "rootless.engine", Title: "--needs rootless-engine on " + n.Info.Name, Node: n.Info.Name, Detail: r.Words()}
		switch r.State {
		case proto.RootlessOK:
			res.Level = OK
		case proto.RootlessBlocked:
			res.Level = Warn
			res.Fix = "jobs that --needs rootless-engine are not placed there; read SPEC §6.15 for what the class needs of a machine, or remove accept-rootless-engine beside its config.toml"
		default:
			res.Level = Info
			res.Fix = "the daemon there reads it again within minutes; until then jobs that --needs rootless-engine wait for it or go elsewhere"
		}
		c.add(res)
	}
}

// checkFirstReading fails for every machine that has gone
// proto.FirstReadingBound since its daemon started without reading its
// memory, or the memory inside its Linux VM (SPEC §6.3, "the first
// reading"): it answers busy to every job until it has, so it takes none.
// It says nothing of an offline machine or an older kran.
func (c *checker) checkFirstReading() {
	if c.state == nil {
		return
	}
	now := c.o.Now()
	for _, n := range c.state.Nodes {
		if c.o.Node != "" && n.Info.Name != c.o.Node || n.Status == proto.NodeOffline {
			continue
		}
		detail := n.FirstReadingWords(now)
		if detail == "" {
			continue
		}
		c.add(Result{ID: "metrics.first_reading", Title: "memory not read on " + n.Info.Name, Level: Fail, Node: n.Info.Name, Detail: n.Info.Name + " " + detail,
			Fix: "on " + n.Info.Name + ": read the daemon's log for its metrics lines (a Mac: is the Linux VM running, does `docker stats` answer?); `kran service restart` there takes a new first reading"})
	}
}

// checkShortHostWayOut warns for every machine that reads short of memory,
// runs no job and counts containers jobs created, while jobs wait for
// memory (SPEC §6.3, "a container at rest on a short host"): it names them
// and the way out, since nothing of kran's frees that room.
func (c *checker) checkShortHostWayOut() {
	if c.state == nil {
		return
	}
	for _, n := range c.state.Nodes {
		if c.o.Node != "" && n.Info.Name != c.o.Node {
			continue
		}
		w := c.state.ShortHostWayOut(n)
		if w == "" {
			continue
		}
		c.add(Result{ID: "memory.short_host_containers", Title: "containers hold memory on " + n.Info.Name, Level: Warn, Node: n.Info.Name, Detail: n.Info.Name + " " + w,
			Fix: "collect them with the tool that created them, or stop them on " + n.Info.Name + "; kran stops no container a job left running"})
	}
}

// checkLeftContainers names, for every machine, the containers jobs created
// through kran's Docker proxy whose creators ended more than a day ago
// (SPEC §6.8, "containers jobs leave behind"): what each holds and whether
// it looks kept on purpose. Info when every one is kept on purpose; warn
// when one is left behind or the engine could not stop it.
func (c *checker) checkLeftContainers() {
	if c.state == nil {
		return
	}
	for _, n := range c.state.Nodes {
		if c.o.Node != "" && n.Info.Name != c.o.Node {
			continue
		}
		behind, kept := proto.LeftCounts(n.Info.Runtimes)
		recent := proto.LeftRecent(n.Info.Runtimes)
		if behind+kept+recent == 0 {
			continue
		}
		var lines []string
		stuck := false
		for _, rt := range n.Info.Runtimes {
			for _, l := range append(append([]proto.LeftContainer(nil), rt.RecentContainers...), rt.LeftContainers...) {
				lines = append(lines, l.LeftWords(memWords))
				stuck = stuck || l.Stuck != ""
			}
		}
		level := Info
		if behind > 0 || stuck || recent > 0 {
			level = Warn
		}
		title := fmt.Sprintf("containers jobs left on %s (%d left behind, %d kept on purpose)", n.Info.Name, behind, kept)
		if recent > 0 {
			title += fmt.Sprintf(", %d still running after their job ended", recent)
		}
		c.add(Result{ID: "containers.left_behind", Title: title,
			Level: level, Node: n.Info.Name, Detail: strings.Join(lines, "\n"),
			Fix: "`kran trim --left-containers --dry-run -n " + n.Info.Name + "` says which it would remove (left behind, creator ended over a day ago, nothing running uses them); without --dry-run it removes them. A job keeps one on purpose with a restart policy (unless-stopped, always, on-failure) or the label kran.keep=<reason>. " + proto.LeftUnseen})
	}
}

// memWords says a memory size in MiB or GiB.
func memWords(b int64) string {
	if b >= 1<<30 {
		return fmt.Sprintf("%.1f GiB", float64(b)/(1<<30))
	}
	return fmt.Sprintf("%d MiB", b>>20)
}
