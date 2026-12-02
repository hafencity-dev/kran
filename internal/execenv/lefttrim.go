package execenv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// `kran trim --left-containers` (SPEC §6.8, "containers jobs leave
// behind"): the node removes, only when asked, the containers jobs created
// through kran's proxy and left behind: the creator ended longer ago than
// the bound (known from its job's status, never from the container's age),
// not kept on purpose (proto.KeptOnPurpose), not started and not exec'd
// into since its creator ended, heard unused for the bound after the last
// span in which the node did not follow the engine's events (leftheard.go),
// and sharing no network, network namespace
// or named volume with a container of a job that runs on the node. Removal
// is the engine's stop and then its remove, without the volumes; kran sends
// no signal of its own: where the engine cannot stop one (an AppArmor
// profile of the host that takes signals only from unconfined processes,
// 2026-12-02), it says so with the way by hand.

const (
	// leftStopWait is the engine's grace before it kills (stop's t).
	leftStopWait = 10 * time.Second
	// leftOpMax bounds one container's stop and remove.
	leftOpMax = leftStopWait + 20*time.Second
)

// defaultNetworks are networks every container may be on without being
// attached to another one's work.
var defaultNetworks = map[string]bool{"bridge": true, "host": true, "none": true, "default": true, "nat": true}

// attached is what the containers of jobs running on the node use: their
// IDs, the user-defined networks they are on, the containers whose network
// namespace they share, and their named volumes.
type attached struct {
	ids, nets, nsOf, vols map[string]bool
}

func (a attached) why(in ctrInspect) string {
	if a.ids[in.ID] {
		return "it belongs to a job that runs here"
	}
	nets := make([]string, 0, len(in.NetworkSettings.Networks))
	for n := range in.NetworkSettings.Networks {
		nets = append(nets, n)
	}
	sort.Strings(nets)
	for _, n := range nets {
		if !defaultNetworks[n] && a.nets[n] {
			return "a container of a job that runs here is on its network " + n
		}
	}
	if a.nsOf[in.ID] || a.nsOf[strings.TrimPrefix(in.Name, "/")] {
		return "a container of a job that runs here shares its network namespace"
	}
	if t, ok := strings.CutPrefix(in.HostConfig.NetworkMode, "container:"); ok && (a.ids[t] || a.idPrefix(t)) {
		return "it shares the network namespace of a container of a job that runs here"
	}
	for _, m := range in.Mounts {
		if m.Type == "volume" && m.Name != "" && a.vols[m.Name] {
			return "a container of a job that runs here uses its volume " + m.Name
		}
	}
	return ""
}

func (a attached) idPrefix(t string) bool {
	for id := range a.ids {
		if len(t) >= 12 && strings.HasPrefix(id, t) {
			return true
		}
	}
	return false
}

// attachments reads what the containers of the jobs that run on the node
// use: their own (kran.job of this namespace) and those they created.
func (m *manager) attachments(ctx context.Context, api *dockerAPI) (attached, error) {
	a := attached{ids: map[string]bool{}, nets: map[string]bool{}, nsOf: map[string]bool{}, vols: map[string]bool{}}
	var running []string
	own, err := api.containers(ctx, "kran.job")
	if err != nil {
		return a, err
	}
	for _, c := range own {
		if c.Labels["kran.ns"] != m.ns || c.State != "running" {
			continue
		}
		if _, _, run := m.creatorEnd(c.Labels["kran.job"]); run {
			running = append(running, c.ID)
		}
	}
	made, err := api.containers(ctx, createdByLabel)
	if err != nil {
		return a, err
	}
	for _, c := range made {
		if !createdLive(c.State) {
			continue
		}
		if _, _, run := m.creatorEnd(c.Labels[createdByLabel]); run {
			running = append(running, c.ID)
		}
	}
	for _, id := range running {
		rctx, cancel := context.WithTimeout(ctx, leftReadMax)
		in, err := api.inspect(rctx, id)
		cancel()
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return a, err
		}
		a.ids[in.ID] = true
		for n := range in.NetworkSettings.Networks {
			a.nets[n] = true
		}
		if t, ok := strings.CutPrefix(in.HostConfig.NetworkMode, "container:"); ok {
			a.nsOf[t] = true
		}
		for _, mt := range in.Mounts {
			if mt.Type == "volume" && mt.Name != "" {
				a.vols[mt.Name] = true
			}
		}
	}
	return a, nil
}

// TrimLeft removes the containers jobs left behind (LeftTrimmer).
func (m *manager) TrimLeft(ctx context.Context, olderThan time.Duration, dry bool) proto.TrimLeftResult {
	if olderThan <= 0 {
		olderThan = proto.LeftAfter
	}
	res := proto.TrimLeftResult{Node: m.opts.NodeName, DryRun: dry, OlderThanS: int64(olderThan / time.Second)}
	dk, why := m.docker()
	if dk == nil || dk.api == nil {
		if why == "" {
			why = "no Docker engine"
		}
		res.Notes = append(res.Notes, "no container was looked at: "+why)
		return res
	}
	now := m.now()
	got, _, err := m.scanLeft(ctx, dk.api, now)
	if err != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("no container was looked at: the engine did not list them: %v", err))
		return res
	}
	actx, cancel := context.WithTimeout(ctx, leftBudget)
	att, aerr := m.attachments(actx, dk.api)
	cancel()
	if aerr != nil {
		// It cannot know what running jobs use: it removes nothing, and
		// says what it would have removed (review F1: the read has a 2 s
		// cap per container and fails under load, when a job's network
		// could be pulled from under it).
		res.Incomplete = true
		res.Notes = append(res.Notes, fmt.Sprintf("nothing was removed: what the running jobs' containers use could not be read (%v); run it again when the engine answers", aerr))
	}
	for _, c := range got {
		if now.Sub(c.ended) <= olderThan {
			continue
		}
		o := proto.TrimLeftCtr{LeftContainer: c.LeftContainer}
		switch {
		case c.Kept != "":
			o.Why = "kept on purpose (" + c.Kept + ")"
		case !c.endKnown:
			o.Why = "when its creator ended is not known here (its job dir is gone): remove it by hand if it is not used: docker rm -f " + c.Name
		case c.in.State.StartedAt.After(c.ended):
			o.Why = fmt.Sprintf("started again %s after its creator ended: something uses it", c.in.State.StartedAt.Sub(c.ended).Round(time.Second))
		case m.touchedAt(c.in.ID).After(c.ended):
			t := m.touchedAt(c.in.ID)
			o.Why = fmt.Sprintf("used %s after its creator ended (a start, exec, attach or network connect the node saw %s ago)",
				t.Sub(c.ended).Round(time.Second), now.Sub(t).Round(time.Second))
		case !m.pendingAfter(c.in.ID, c.ended).IsZero():
			// An exec the node could not yet tell from the engine's own
			// health check (its command is still being learned, or the
			// lookup failed): a use until it is told (leftlearn.go).
			t := m.pendingAfter(c.in.ID, c.ended)
			o.Why = fmt.Sprintf("an exec into it %s after its creator ended is not yet told from its health check, so it counts as a use", t.Sub(c.ended).Round(time.Second))
		case len(c.in.ExecIDs) > 0:
			o.Why = "a docker exec runs in it now: something uses it"
		default:
			if w := att.why(c.in); w != "" {
				o.Why = w
			} else if w := m.unheardWhy(c.ended, now, olderThan); w != "" {
				// The node did not hear the engine for a span after its
				// creator ended: a use then is not known, so it is not taken
				// as unused until heard unused for olderThan after that span
				// (leftheard.go).
				o.Why = w
			}
		}
		if o.Why == "" && aerr != nil {
			o.Why = "would be removed, but what the running jobs' containers use could not be read"
		} else if o.Why == "" {
			if dry {
				o.Removed = true
			} else {
				m.removeLeft(ctx, dk.api, c, &o)
			}
		}
		res.Containers = append(res.Containers, o)
	}
	return res
}

// removeLeft stops and removes one container through the engine; where the
// engine cannot, it says why and the way by hand, and the node keeps that
// for its status (kran doctor) while the container exists.
func (m *manager) removeLeft(ctx context.Context, api *dockerAPI, c leftCtr, o *proto.TrimLeftCtr) {
	ctx, cancel := context.WithTimeout(ctx, leftOpMax)
	defer cancel()
	id := c.in.ID
	if c.in.State.Running || c.in.State.Status == "paused" || c.in.State.Status == "restarting" {
		if err := api.send(ctx, http.MethodPost, fmt.Sprintf("/containers/%s/stop?t=%d", url.PathEscape(id), int(leftStopWait/time.Second))); err != nil && !isNotFound(err) {
			m.refuseLeft(ctx, api, c, o, "the engine could not stop it: "+engineWords(err))
			return
		}
	}
	if err := api.send(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id)); err != nil && !isNotFound(err) {
		m.refuseLeft(ctx, api, c, o, "the engine could not remove it: "+engineWords(err))
		return
	}
	o.Removed = true
	m.lc.mu.Lock()
	delete(m.lc.stuck, id)
	list := m.lc.list[:0]
	for _, l := range m.lc.list {
		if l.ID != shortID(id) {
			list = append(list, l)
		}
	}
	m.lc.list = list
	m.lc.mu.Unlock()
	m.logf("trim: removed container %s (created by job %s, which ended %s ago)", c.Name, c.CreatedBy, proto.DaysWords(time.Duration(c.EndedS)*time.Second))
}

// refuseLeft says why the engine could not remove a container and the way
// by hand: its process (the pid as the engine reads it now) killed by the
// account that runs the engine, then docker rm. kran itself sends no signal.
func (m *manager) refuseLeft(ctx context.Context, api *dockerAPI, c leftCtr, o *proto.TrimLeftCtr, why string) {
	pid := c.in.State.Pid
	if in, err := api.inspect(ctx, c.in.ID); err == nil {
		pid = in.State.Pid
	}
	if label := procLabel(pid); label != "" {
		why += "; its process runs under the AppArmor label " + label
	}
	o.Refused, o.Why = true, why
	if pid > 0 {
		// The pid is the one at this trim: the note stays in the node's
		// status for as long as the container exists, and a restart of it
		// gives the pid to another process (review F7).
		o.Manual = fmt.Sprintf("as the account that runs the engine%s: read its pid again first (docker inspect --format '{{.State.Pid}}' %s; it was %d at this trim, %s), kill -KILL that pid, then docker rm %s",
			notRoot(api, m), c.Name, pid, m.now().UTC().Format("2006-01-02 15:04Z"), c.Name)
	} else {
		o.Manual = "docker rm -f " + c.Name + " as the account that runs the engine" + notRoot(api, m)
	}
	m.lc.mu.Lock()
	if m.lc.stuck == nil {
		m.lc.stuck = map[string]string{}
	}
	note := why + "; by hand: " + o.Manual
	m.lc.stuck[c.in.ID] = note
	for i := range m.lc.list {
		if m.lc.list[i].ID == shortID(c.in.ID) {
			m.lc.list[i].Stuck = note
		}
	}
	m.lc.mu.Unlock()
	m.logf("trim: container %s stays: %s", c.Name, why)
}

// notRoot is " (not root)" on a rootless engine, whose account is not
// root; "" on any other, where the account that runs it is root.
func notRoot(_ *dockerAPI, m *manager) string {
	if dk, _ := m.docker(); dk != nil && dk.info.rootless() {
		return " (not root)"
	}
	return ""
}

// procLabel is the security label of a host process (/proc/<pid>/attr/current
// on Linux); "" where it cannot be read or says nothing (unconfined).
var procLabel = func(pid int) string {
	if pid <= 0 {
		return ""
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/attr/current", pid))
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
	if s == "" || s == "unconfined" {
		return ""
	}
	return s
}

// engineWords is the engine's own message for err.
func engineWords(err error) string {
	if de, ok := err.(*dockerError); ok {
		return de.msg
	}
	return err.Error()
}

// send makes a request without a body and reads no answer; 304 (already
// stopped) counts as done. ctx bounds it.
func (d *dockerAPI) send(ctx context.Context, method, path string) error {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	hc := &http.Client{Transport: d.hc.Transport}
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker api %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotModified {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		return &dockerError{status: resp.StatusCode, msg: e.Message}
	}
	return &dockerError{status: resp.StatusCode, msg: strings.TrimSpace(string(b))}
}
