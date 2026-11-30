package execenv

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// The pool's parent cgroup (SPEC §6.8): on a Mac, whose Docker runs in a VM
// of its own with the cgroupfs driver, every container of kran's jobs and
// every container they create through the Docker socket (kept ones, such as
// the gate's test databases, which run with --restart unless-stopped, too)
// sits under ONE parent cgroup, /<ns>-pool, whose cpuset.cpus is the pool's
// CPUs. So kran's jobs and everything they start together keep at most the
// pool's vCPUs busy, and the bench appliance or the owner's other containers
// keep the rest. Nothing else is set on the parent: no ceiling, no quota, no
// memory limit; a container under it is never throttled by it. A one-shot
// helper (as for returning the VM's memory, vmreturn.go) writes that one
// file. The namespace is the daemon's own, so a scratch daemon never shares
// the production daemon's parent.

// poolParentEvery: how long a write is trusted before a job start writes it
// again (the VM, and with it the parent, may have been restarted).
const poolParentEvery = 10 * time.Minute

// poolParentState is what was last written.
type poolParentState struct {
	mu   sync.Mutex
	key  string // parent and CPUs last written
	at   time.Time
	cpus string // the pool's CPUs last written ("" before any)
}

var poolParentNameRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9_.-]*$`)

// poolParent is the parent cgroup of kran's containers on this node, or ""
// where there is none: only where Docker runs in a VM of its own with the
// cgroupfs driver on cgroup v2 (a Mac). Linux hosts keep Docker's own
// parent in this version (systemd's slices need properties over D-Bus).
func (m *manager) poolParent(dk *dockerEnv) string {
	if dk == nil || !m.vmLayout() || dk.info.CgroupDriver != "cgroupfs" || dk.info.CgroupVersion != "2" {
		return ""
	}
	p := "/" + strings.ReplaceAll(m.ns, "/", "-") + "-pool"
	if !poolParentNameRe.MatchString(p) {
		return ""
	}
	return p
}

// poolParentScript runs as the VM's root in a container with no
// capabilities, no network and a read-only root, with the VM's cgroup2 root
// bind-mounted. $1 is the parent (one level below the root, refused
// otherwise), $2 the CPUs ("all": the root's own), $3 "widen" to write only
// where the parent exists. It prints the parent's effective CPUs.
const poolParentScript = `set -eu
p=$1; c=$2
case "$p" in /*/*|*..*|/|"") echo "refused: $p"; exit 3;; esac
case "$c" in all) c=$(cat /kran/host/cgroup/cpuset.cpus.effective);; *[!0-9,-]*|"") echo "refused: $c"; exit 3;; esac
d=/kran/host/cgroup$p
if [ ! -d "$d" ]; then
  [ "${3:-}" = widen ] && { echo "absent"; exit 0; }
  mkdir "$d"
fi
echo "$c" > "$d/cpuset.cpus"
echo "ok $(cat "$d/cpuset.cpus.effective")"`

func (m *manager) poolParentArgs(parent, cpus, mode string) []string {
	return []string{"run", "--rm", "--name", m.ns + "-poolparent", "--label", "kran.ns=" + m.ns, "--label", "kran.role=poolparent",
		"--pull=never", "--network", "none", "--user", "0:0", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "64m", "--pids-limit", "16",
		"--mount", "type=bind,src=/sys/fs/cgroup,dst=/kran/host/cgroup",
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", poolParentScript, "sh", parent, cpus, mode}
}

// writePoolParent writes the parent's cpuset.cpus through the helper; the
// helper itself stays at Docker's own parent, never under the one it writes.
func (m *manager) writePoolParent(ctx context.Context, dk *dockerEnv, parent, cpus, mode string) (string, error) {
	if m.tun.poolParentWrite != nil {
		return m.tun.poolParentWrite(ctx, parent, cpus, mode)
	}
	if !poolParentNameRe.MatchString(parent) {
		return "", fmt.Errorf("pool parent %q refused", parent)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	dk.run(ctx, nil, "rm", "--force", m.ns+"-poolparent") // one left by a write cut short
	out, err := dk.run(ctx, nil, m.poolParentArgs(parent, cpus, mode)...)
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, err
	}
	if !strings.HasPrefix(s, "ok ") && s != "absent" {
		return s, errors.New("the helper said: " + s)
	}
	return s, nil
}

// ensurePoolParent makes the parent's CPUs the pool's before a job's
// container is created under it: written when the pool or the parent
// changed, or poolParentEvery has passed (a Docker or VM restart removes the
// parent; Refresh writes it again at that interval too). A write that fails
// leaves the job at Docker's own parent (it reports false).
func (m *manager) ensurePoolParent(ctx context.Context, dk *dockerEnv, parent, cpus string) bool {
	key := parent + "|" + cpus
	m.pp.mu.Lock()
	fresh := m.pp.key == key && m.now().Sub(m.pp.at) < poolParentEvery
	m.pp.mu.Unlock()
	if fresh {
		return true
	}
	out, err := m.writePoolParent(ctx, dk, parent, cpus, "")
	if err != nil {
		m.logf("pool parent %s: could not set its CPUs to %s (%v); this job stays at Docker's own parent", parent, cpus, err)
		return false
	}
	m.pp.mu.Lock()
	changed := m.pp.cpus != cpus
	m.pp.key, m.pp.at, m.pp.cpus = key, m.now(), cpus
	m.pp.mu.Unlock()
	if changed {
		m.logf("pool parent %s: containers of kran's jobs and what they create run on CPUs %s (%s)", parent, cpus, out)
	}
	return true
}

// refreshPoolParent writes the last pool's CPUs again (Refresh: after a
// Docker or VM restart, which removes the parent, kept containers that
// Docker started again sit in a new parent without the pool's CPUs until a
// write). Nothing before the first job start of this daemon.
func (m *manager) refreshPoolParent(ctx context.Context, dk *dockerEnv) {
	parent := m.poolParent(dk)
	m.pp.mu.Lock()
	cpus := m.pp.cpus
	m.pp.mu.Unlock()
	if parent == "" || cpus == "" {
		return
	}
	m.ensurePoolParent(ctx, dk, parent, cpus)
}

// widenPoolParent gives the parent every CPU again (cpu_cap "ask": no
// pool), where it exists; once per daemon start.
func (m *manager) widenPoolParent(ctx context.Context, dk *dockerEnv) {
	parent := m.poolParent(dk)
	if parent == "" {
		return
	}
	key := parent + "|all"
	m.pp.mu.Lock()
	done := m.pp.key == key
	m.pp.mu.Unlock()
	if done {
		return
	}
	out, err := m.writePoolParent(ctx, dk, parent, "all", "widen")
	if err != nil {
		m.logf("pool parent %s: could not give it every CPU again: %v", parent, err)
		return
	}
	m.pp.mu.Lock()
	m.pp.key, m.pp.at, m.pp.cpus = key, m.now(), ""
	m.pp.mu.Unlock()
	if out != "absent" {
		m.logf("pool parent %s: every CPU again (cpu_cap is not a pool) (%s)", parent, out)
	}
}

// poolCPUsOf is the CPU list of a job's pool: its cpuset, or every CPU a
// container may use where the pool is all of them ("" when not known).
func poolCPUsOf(spec *superSpec, dk *dockerEnv) string {
	if spec.CPUSet != "" {
		return spec.CPUSet
	}
	dk.mu.Lock()
	ids := append([]int(nil), dk.cpuIDs...)
	dk.mu.Unlock()
	if len(ids) == 0 {
		return ""
	}
	sort.Ints(ids)
	return cpuList(ids)
}
