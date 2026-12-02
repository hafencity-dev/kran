package execenv

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A job's foreground containers end with the job (SPEC §6.8). A foreground
// `docker run` in a job is a container whose only client is the job's own
// docker CLI. When the job ends, kran's TERM reaches that CLI, never the
// container: the CLI forwards it, and a PID 1 without a TERM handler (a
// `python` started through `--entrypoint prlimit`) does not die of it; the
// KILL that follows the grace cannot be forwarded. On 2026-12-02 such a
// container ran on for twelve hours at one core. So when a container job
// ends, for any reason, its supervisor stops through the engine (TERM, the
// grace, then the engine's KILL) every container the job created in the
// foreground (foregroundLabel) that still runs, unless something else may
// still need it: a restart policy or kran.keep (kept on purpose), an exec
// running in it, or another running container on one of its user-defined
// networks, in its network namespace or on one of its named volumes.
// Stopping a container someone needs is the worse failure; one left running
// is named by the node at once (leftctr.go).

const (
	// jobCtrEndGraceMax bounds the engine's grace per container.
	jobCtrEndGraceMax = 10 * time.Second
	// jobCtrEndBudget bounds the whole step, whatever the engine does.
	jobCtrEndBudget = 45 * time.Second
)

// jobCtrEnd is what endJobContainers did with one container.
type jobCtrEnd struct {
	ID, Name string
	Stopped  bool
	Why      string // why it was left running, or the engine's refusal
}

// endJobContainers stops the foreground containers job created that still
// run, as the rule above says; grace is the job's kill grace (at most
// jobCtrEndGraceMax). It never blocks longer than jobCtrEndBudget.
func endJobContainers(ctx context.Context, api *dockerAPI, job string, grace time.Duration) []jobCtrEnd {
	if api == nil || job == "" {
		return nil
	}
	grace = min(max(grace, 0), jobCtrEndGraceMax)
	ctx, cancel := context.WithTimeout(ctx, jobCtrEndBudget)
	defer cancel()
	all, err := api.containersWhere(ctx, map[string][]string{"status": {"running", "paused", "restarting"}})
	if err != nil {
		return []jobCtrEnd{{Why: "the engine did not list its containers: " + err.Error()}}
	}
	var mine []containerSummary
	others := []containerSummary{}
	for _, c := range all {
		if c.State != "running" && c.State != "paused" && c.State != "restarting" {
			continue
		}
		if c.Labels[createdByLabel] == job && c.Labels[foregroundLabel] == "1" {
			mine = append(mine, c)
		} else {
			others = append(others, c)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].ID < mine[j].ID })
	var out []jobCtrEnd
	for _, c := range mine {
		r := jobCtrEnd{ID: shortID(c.ID), Name: strings.TrimPrefix(firstName(c.Names), "/")}
		rctx, rcancel := context.WithTimeout(ctx, leftReadMax)
		in, err := api.inspect(rctx, c.ID)
		rcancel()
		switch {
		case err != nil:
			r.Why = "left running: it could not be read: " + err.Error()
		case proto.KeptOnPurpose(in.HostConfig.RestartPolicy.Name, in.Config.Labels) != "":
			r.Why = "left running: kept on purpose (" + proto.KeptOnPurpose(in.HostConfig.RestartPolicy.Name, in.Config.Labels) + ")"
		case len(in.ExecIDs) > 0:
			r.Why = "left running: a docker exec runs in it"
		default:
			r.Why = sharedWith(c, others)
		}
		if r.Why == "" {
			sctx, scancel := context.WithTimeout(ctx, grace+20*time.Second)
			err := api.send(sctx, "POST", fmt.Sprintf("/containers/%s/stop?t=%d", url.PathEscape(c.ID), int(grace/time.Second)))
			scancel()
			if err != nil && !isNotFound(err) {
				r.Why = "the engine did not stop it: " + engineWords(err)
			} else {
				r.Stopped = true
			}
		}
		out = append(out, r)
	}
	return out
}

// sharedWith says which other running container uses something of c: one
// of its user-defined networks, its network namespace (either way), or one
// of its named volumes; "" for none.
func sharedWith(c containerSummary, others []containerSummary) string {
	vols := map[string]bool{}
	for _, m := range c.Mounts {
		if m.Type == "volume" && m.Name != "" {
			vols[m.Name] = true
		}
	}
	mode, _ := strings.CutPrefix(c.HostConfig.NetworkMode, "container:")
	for _, o := range others {
		name := strings.TrimPrefix(firstName(o.Names), "/")
		for n := range o.NetworkSettings.Networks {
			if _, on := c.NetworkSettings.Networks[n]; on && !defaultNetworks[n] {
				return "left running: the running container " + name + " is on its network " + n
			}
		}
		if t, ok := strings.CutPrefix(o.HostConfig.NetworkMode, "container:"); ok && (t == c.ID || strings.HasPrefix(c.ID, t) && len(t) >= 12 || t == strings.TrimPrefix(firstName(c.Names), "/")) {
			return "left running: the running container " + name + " shares its network namespace"
		}
		if mode != c.HostConfig.NetworkMode && (mode == o.ID || strings.HasPrefix(o.ID, mode) && len(mode) >= 12 || mode == name) {
			return "left running: it shares the network namespace of the running container " + name
		}
		for _, m := range o.Mounts {
			if m.Type == "volume" && vols[m.Name] {
				return "left running: the running container " + name + " uses its volume " + m.Name
			}
		}
	}
	return ""
}
