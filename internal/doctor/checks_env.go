package doctor

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func (c *checker) checkRuntimes(ctx context.Context) {
	c.connect(ctx)
	if c.state != nil {
		for _, n := range c.state.Nodes {
			if c.o.Node != "" && n.Info.Name != c.o.Node || (c.o.Node == "" && !n.Self) {
				continue
			}
			for _, rt := range n.Info.Runtimes {
				if rt.Available {
					c.add(Result{ID: "runtime." + string(rt.Kind), Title: n.Info.Name + " " + string(rt.Kind) + " runtime", Level: OK, Node: n.Info.Name,
						Detail: fmt.Sprintf("%s/%s, %d cpus, %s", rt.OS, rt.Arch, rt.CPUs, gib(rt.Mem))})
					if rt.Caches != nil {
						c.add(cacheResult(n.Info.Name, rt.Caches))
					}
					if r, ok := buildCacheResult(n.Info.Name, rt.BuildCacheTrim); ok {
						c.add(r)
					}
					continue
				}
				lvl := Info
				if n.Info.OS == "darwin" && rt.Kind == "container" {
					lvl = Warn // without it a Mac cannot run Linux jobs
				}
				fix := ""
				if rt.Kind == "container" {
					fix = c.dockerHint()
				}
				c.add(Result{ID: "runtime." + string(rt.Kind), Title: n.Info.Name + " " + string(rt.Kind) + " runtime", Level: lvl, Node: n.Info.Name, Detail: "unavailable: " + rt.Reason, Fix: fix})
			}
		}
		return
	}
	// No daemon: probe docker directly.
	if c.o.Node != "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if _, err := c.o.LookPath("docker"); err != nil {
		c.add(Result{ID: "runtime.docker", Title: "docker", Level: Info, Detail: "not installed; only native jobs can run here", Fix: c.dockerHint()})
		return
	}
	if out, err := c.o.Exec(cctx, "docker", "info", "--format", "{{.ServerVersion}}"); err != nil {
		c.add(Result{ID: "runtime.docker", Title: "docker", Level: Warn, Detail: "installed but the daemon is not reachable: " + firstLine(out), Fix: c.dockerHint()})
	} else {
		c.add(Result{ID: "runtime.docker", Title: "docker", Level: OK, Detail: "server " + strings.TrimSpace(out)})
	}
}

// cacheResult reports the container runtime's shared caches as their
// last trim (hourly, by the node's daemon) left them.
func cacheResult(node string, cs *proto.CacheStatus) Result {
	r := Result{ID: "runtime.container.caches", Title: node + " container caches", Level: OK, Node: node,
		Detail: fmt.Sprintf("%s of %s budget; Docker disk %s free of %s", gib(cs.Used), gib(cs.Budget), gib(cs.DiskFree), gib(cs.DiskTotal))}
	if cs.Reserve > 0 {
		r.Detail += fmt.Sprintf("; kran keeps %s free (accept.disk_reserve)", gib(cs.Reserve))
	}
	if cs.Reclaimed > 0 {
		r.Detail += fmt.Sprintf("; the last trim reclaimed %s", gib(cs.Reclaimed))
	}
	if cs.ScratchRemoved > 0 {
		r.Detail += fmt.Sprintf(", %d jobs' scratch folders (%s) of the shared home among it (quiet for a day; scratch belongs in $TMPDIR)", cs.ScratchRemoved, gib(cs.ScratchBytes))
	}
	floor := proto.DiskFloor(cs.DiskTotal)
	if cs.Floor > 0 {
		floor = cs.Floor
	}
	switch {
	case cs.DiskFree < floor:
		r.Level = Warn
		r.Detail += fmt.Sprintf("; below the floor of %s", gib(floor))
		r.Fix = "free space in the Docker VM (`docker system prune`), give it a bigger disk, or lower runtime.container.cache_budget on " + node + "; kran already removes idle slots there"
	case cs.Margin > 0 && cs.DiskFree < floor+cs.Margin:
		// Within the margin the node trims on its own, once, and says what
		// holds the disk in kran status (SPEC §6.2).
		r.Level = Warn
		r.Detail += fmt.Sprintf("; within %s of the floor of %s", gib(cs.Margin), gib(floor))
		r.Fix = "kran trims its caches, idle workspaces and Docker's build cache unused for a day on " + node + " by itself; what jobs left in Docker (images, volumes) is theirs to remove: `kran status` names the largest holders"
	}
	if cs.Budget > 0 && cs.Used > cs.Budget {
		over := fmt.Sprintf("the caches hold %s, over their budget of %s", gib(cs.Used), gib(cs.Budget))
		var fix string
		if cs.Scanned && cs.Used-cs.Deletable >= cs.Budget*8/10 {
			// Nothing a trim may delete brings them under it.
			fix = fmt.Sprintf("%s of them are not cache entries kran may delete (the persistent home, installed binaries): raise runtime.container.cache_budget on %s above that, or empty the home's files", gib(cs.Used-cs.Deletable), node)
		} else {
			fix = "a full trim deletes the rest while no container job runs; on a node that always runs one, kran pauses new container jobs (never the held class's) for it once the caches stand a quarter over their budget (at most every 6 hours, 15 minutes at most), or lower the load / raise runtime.container.cache_budget on " + node
		}
		r.Level = Warn
		r.Detail += "; " + over
		if r.Fix != "" {
			r.Fix += "; "
		}
		r.Fix += fix
	}
	return r
}

// buildCacheResult says when the node's own pass for a disk near its floor
// left Docker's build cache alone (SPEC §6.2): the engine is not kran's own,
// or the step is switched off; and names the setting.
func buildCacheResult(node string, t *proto.BuildCacheTrim) (Result, bool) {
	if t == nil || !t.Off {
		return Result{}, false
	}
	r := Result{ID: "runtime.container.build_cache", Title: node + " Docker build cache", Level: Warn, Node: node}
	if t.Shared {
		r.Detail = "the Docker disk is near the floor and its build cache is not trimmed: this Docker engine is not kran's own (a host's Docker, Docker Desktop, OrbStack), so the step is off"
		r.Fix = `set runtime.container.build_cache_trim = "on" on ` + node + ` to let kran remove the build cache nothing used for a day there, or run ` + "`docker builder prune --filter until=24h`" + ` by hand`
	} else {
		r.Detail = `the Docker disk is near the floor and its build cache is not trimmed: runtime.container.build_cache_trim is "off"`
		r.Fix = `remove the setting (or set it "on") on ` + node + ` to let kran remove the build cache nothing used for a day`
	}
	return r, true
}

func (c *checker) dockerHint() string {
	if c.o.GOOS == "darwin" {
		return "start your container runtime, e.g. `colima start` or open Docker Desktop"
	}
	return "start docker: `sudo systemctl start docker` (your user must be in the docker group)"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

func (c *checker) checkToolchains(ctx context.Context) {
	if c.o.Node != "" {
		return
	}
	var found, missing []string
	for _, t := range []string{"git", "go", "node", "pnpm", "python3", "cargo", "mise", "docker"} {
		if _, err := c.o.LookPath(t); err == nil {
			found = append(found, t)
		} else {
			missing = append(missing, t)
		}
	}
	lvl := Info
	fix := ""
	if contains(missing, "git") {
		lvl, fix = Warn, "install git: kran needs it to detect repositories and build the file list"
	}
	d := "found " + strings.Join(found, ", ")
	if len(missing) > 0 {
		d += "; not found: " + strings.Join(missing, ", ") + " (only matters if your jobs use them; `mise` lets kran fetch pinned versions)"
	}
	c.add(Result{ID: "toolchains", Title: "toolchains on PATH", Level: lvl, Detail: d, Fix: fix})
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// checkSyncHelper reads the container runtime's sync helper on this machine
// (a macOS node keeps container slots in a volume and writes them through
// it): every helper binary there is named after the start of its SHA-256,
// so one whose content does not match was copied in short (a daemon restart
// cut the copy, live on 2026-11-20) and makes every sync fail at once. No
// helper (Linux, no Docker): nothing to say.
func (c *checker) checkSyncHelper(ctx context.Context) {
	if c.o.Node != "" {
		return
	}
	if _, err := c.o.LookPath("docker"); err != nil {
		return
	}
	ns := os.Getenv("KRAN_NAMESPACE")
	if ns == "" {
		ns = "kran"
	}
	name := ns + "-sync"
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := c.o.Exec(cctx, "docker", "exec", name, "sh", "-c",
		`for f in /usr/local/bin/kran-sync-*; do [ -f "$f" ] && sha256sum "$f"; done; true`)
	if err != nil {
		return // no helper running here
	}
	var bad, good []string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !strings.HasPrefix(path.Base(f[1]), "kran-sync-") || strings.Contains(path.Base(f[1]), ".part") {
			continue // a temporary file of an install in progress or cut short: never run (review S2)
		}
		want := strings.TrimPrefix(path.Base(f[1]), "kran-sync-")
		if want == "" || !strings.HasPrefix(f[0], want) {
			bad = append(bad, fmt.Sprintf("%s (its SHA-256 starts %s)", f[1], f[0][:min(16, len(f[0]))]))
			continue
		}
		good = append(good, f[1])
	}
	switch {
	case len(bad) > 0:
		c.add(Result{ID: "runtime.container.sync_helper", Title: "sync helper binary", Level: Fail,
			Detail: "not whole, copied in short: " + strings.Join(bad, ", ") + "; every sync of a container job here fails with \"no reply from the sync helper\"",
			Fix:    "docker rm -f " + name + " (kran starts it again with the whole binary at the next job)"})
	case len(good) > 0:
		c.add(Result{ID: "runtime.container.sync_helper", Title: "sync helper binary", Level: OK, Detail: "whole: " + strings.Join(good, ", ")})
	}
}
