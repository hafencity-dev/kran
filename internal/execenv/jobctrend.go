package execenv

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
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
// grace, then the engine's KILL) every container the job created and
// attached to (its foreground work: the job's proxy passed an attach stream
// to it, attachRecord; the create cannot tell, `compose up -d` and `docker
// create` ask to attach too) that still runs, unless something else may
// still need it: a restart policy or kran.keep (kept on purpose), an exec
// running in it, another job's open attach to it, or another running
// container on one of its user-defined networks, in its network namespace
// or on one of its named volumes.
// Stopping a container someone needs is the worse failure; one left running
// is named by the node at once (leftctr.go).

const (
	// jobCtrEndGraceMax bounds the engine's grace per container.
	jobCtrEndGraceMax = 10 * time.Second
	// attachFile is a job's attach record in its job dir (and, for a
	// container job, in its container: ctrAttachFile).
	attachFile    = "attached"
	ctrAttachFile = "/run/kran/docker/attached"
)

// attachReadMax bounds reading attach records; attachRecordMax one record.
const (
	attachReadMax   = 10 * time.Second
	attachRecordMax = 1 << 20
)

// jobCtrEndBudget bounds the whole step, whatever the engine does (a var:
// tests shorten it).
var jobCtrEndBudget = 45 * time.Second

// attaches is an attach record read: every container ref the job attached
// to, and the refs with an attach still open.
type attaches struct {
	ever []string
	open map[string]int
}

// readAttachRecord reads a record in a job dir: its newest attachRecordMax
// bytes, from a whole line (as archiveFile for a container's; review of
// eeecbf2, N-2: a native job's record grows by 144 bytes a foreground run).
func readAttachRecord(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if fi.Size() <= attachRecordMax {
		return io.ReadAll(io.LimitReader(f, attachRecordMax))
	}
	if _, err := f.Seek(fi.Size()-attachRecordMax, io.SeekStart); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, attachRecordMax))
	if err != nil {
		return nil, err
	}
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[i+1:]
	}
	return b, nil
}

func parseAttaches(b []byte) attaches {
	a := attaches{open: map[string]int{}}
	seen := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		ev, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || ref == "" {
			continue
		}
		switch ev {
		case "attach":
			if !seen[ref] {
				seen[ref] = true
				a.ever = append(a.ever, ref)
			}
			a.open[ref]++
		case "detach":
			if a.open[ref] > 0 {
				a.open[ref]--
			}
		}
	}
	return a
}

// refIs reports whether ref (as a client named it: an id, a prefix of
// one, or a name) is the container id/name.
func refIs(ref, id, name string) bool {
	ref = strings.TrimPrefix(ref, "/")
	return ref == id || ref == name || len(ref) >= 4 && strings.HasPrefix(id, ref)
}

func (a attaches) attached(id, name string) bool {
	for _, r := range a.ever {
		if refIs(r, id, name) {
			return true
		}
	}
	return false
}

func (a attaches) openTo(id, name string) bool {
	for r, n := range a.open {
		if n > 0 && refIs(r, id, name) {
			return true
		}
	}
	return false
}

// jobCtrEnd is what endJobContainers did with one container.
type jobCtrEnd struct {
	ID, Name string
	Stopped  bool
	Why      string // why it was left running, or the engine's refusal
}

// endJobContainers stops the foreground containers job created that still
// run, as the rule above says: own is the job's attach record, held the
// records of the node's other running jobs (by job id); grace is the job's
// kill grace (at most jobCtrEndGraceMax). It never blocks longer than
// jobCtrEndBudget.
func endJobContainers(ctx context.Context, api *dockerAPI, job string, grace time.Duration, own attaches, held map[string]attaches) []jobCtrEnd {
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
		if c.Labels[createdByLabel] == job && own.attached(c.ID, strings.TrimPrefix(firstName(c.Names), "/")) {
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
		case heldBy(held, c.ID, r.Name) != "":
			r.Why = "left running: job " + heldBy(held, c.ID, r.Name) + " holds a docker attach to it"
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
// heldBy is a job of others with an attach to the container still open.
func heldBy(others map[string]attaches, id, name string) string {
	jobs := make([]string, 0, len(others))
	for j := range others {
		jobs = append(jobs, j)
	}
	sort.Strings(jobs)
	for _, j := range jobs {
		if others[j].openTo(id, name) {
			return j
		}
	}
	return ""
}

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
