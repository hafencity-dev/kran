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
	// wmu: one write at a time (the helpers share one container name),
	// held across the check, the write and the record.
	wmu sync.Mutex
	mu  sync.Mutex
	// failedAt: the last failed write; no new try within poolParentEvery.
	failedAt time.Time
	// noted: the driver note was logged (poolParent).
	noted bool
	key   string // parent and CPUs last written
	at    time.Time
	cpus  string // the pool's CPUs last written ("" before any)
}

var poolParentNameRe = regexp.MustCompile(`^/[a-z0-9][a-z0-9_.-]*$`)

// poolParent is the parent cgroup of kran's containers on this node, or ""
// where there is none: only where Docker runs in a VM of its own with the
// cgroupfs driver on cgroup v2 (a Mac). Linux hosts keep Docker's own
// parent in this version (systemd's slices need properties over D-Bus).
func (m *manager) poolParent(dk *dockerEnv) string {
	if dk == nil || !m.vmLayout() {
		return ""
	}
	if dk.info.CgroupDriver != "cgroupfs" || dk.info.CgroupVersion != "2" || !dk.info.CPUSet || dk.info.rootless() {
		m.pp.mu.Lock()
		note := !m.pp.noted
		m.pp.noted = true
		m.pp.mu.Unlock()
		if note && m.logf != nil {
			m.logf("pool parent: none here (Docker's cgroup driver %q, cgroup v%s, cpuset %v); kran's containers stay at Docker's own parent",
				dk.info.CgroupDriver, dk.info.CgroupVersion, dk.info.CPUSet)
		}
		return ""
	}
	p := "/" + strings.ReplaceAll(m.ns, "/", "-") + "-pool"
	if !poolParentNameRe.MatchString(p) {
		return ""
	}
	return p
}

// The helper runs in two steps, so that the kernel, not only the script,
// bounds what it may write:
//   - poolParentWriteScript runs with no capability and only the parent's own
//     directory bind-mounted (src=/sys/fs/cgroup/<parent>): it can write
//     nothing but that cgroup's files, and writes cpuset.cpus ($1, a CPU list).
//   - poolParentMakeScript runs only when the parent does not exist yet (the
//     write's bind source is missing): with DAC_OVERRIDE, which making a cgroup
//     in the VM's mode-555 cgroup root needs, and the root bind-mounted, it
//     makes the parent ($1, one level below the root, refused otherwise) and
//     writes nothing.
//
// Both run as the VM's root with no network and a read-only root, at
// Docker's own parent (never under the one they write).
const poolParentWriteScript = `set -eu
c=$1
case "$c" in *[!0-9,-]*|"") echo "refused: $c"; exit 3;; esac
echo "$c" > /kran/host/pool/cpuset.cpus
echo "ok $(cat /kran/host/pool/cpuset.cpus.effective)"`

const poolParentMakeScript = `set -eu
p=$1
case "$p" in /*/*|*..*|/|"") echo "refused: $p"; exit 3;; esac
d=/kran/host/cgroup$p
mkdir "$d" 2>/dev/null || [ -d "$d" ]
echo made`

func (m *manager) poolParentBase() []string {
	return []string{"run", "--rm", "--name", m.ns + "-poolparent", "--label", "kran.ns=" + m.ns, "--label", "kran.role=poolparent",
		"--pull=never", "--network", "none", "--user", "0:0", "--cap-drop", "ALL"}
}

// poolParentWriteArgs: no capability, only the parent's directory mounted.
func (m *manager) poolParentWriteArgs(parent, cpus string) []string {
	return append(m.poolParentBase(),
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "64m", "--pids-limit", "16",
		"--mount", "type=bind,src=/sys/fs/cgroup"+parent+",dst=/kran/host/pool",
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", poolParentWriteScript, "sh", cpus)
}

// poolParentMakeArgs: DAC_OVERRIDE alone (the VM's cgroup root is mode
// 555, so even its owner needs it to make the parent: measured on
// macbook-temp's Colima VM, 2026-11-30), the root mounted, writes nothing.
func (m *manager) poolParentMakeArgs(parent string) []string {
	return append(m.poolParentBase(), "--cap-add", "DAC_OVERRIDE",
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "64m", "--pids-limit", "16",
		"--mount", "type=bind,src=/sys/fs/cgroup,dst=/kran/host/cgroup",
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", poolParentMakeScript, "sh", parent)
}

// bindSourceMissing: Docker's answer when a bind mount's source does not
// exist (here: the parent has not been made yet).
func bindSourceMissing(err error, out string) bool {
	return err != nil && strings.Contains(err.Error()+" "+out, "bind source path does not exist")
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
	write := func() (string, error) {
		dk.run(ctx, nil, "rm", "--force", m.ns+"-poolparent") // one left by a write cut short
		out, err := dk.run(ctx, nil, m.poolParentWriteArgs(parent, cpus)...)
		return strings.TrimSpace(string(out)), err
	}
	s, err := write()
	if bindSourceMissing(err, s) {
		if mode == "widen" {
			return "absent", nil // nothing to widen
		}
		dk.run(ctx, nil, "rm", "--force", m.ns+"-poolparent")
		mo, merr := dk.run(ctx, nil, m.poolParentMakeArgs(parent)...)
		if merr != nil || strings.TrimSpace(string(mo)) != "made" {
			return strings.TrimSpace(string(mo)), fmt.Errorf("making the parent: %v %s", merr, strings.TrimSpace(string(mo)))
		}
		s, err = write()
	}
	if err != nil {
		return s, err
	}
	if !strings.HasPrefix(s, "ok ") {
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
	return m.ensurePoolParentAt(ctx, dk, parent, cpus, false)
}

// ensurePoolParentAt is ensurePoolParent; force writes whatever the last
// write's age (Refresh).
func (m *manager) ensurePoolParentAt(ctx context.Context, dk *dockerEnv, parent, cpus string, force bool) bool {
	key := parent + "|" + cpus
	m.pp.wmu.Lock()
	defer m.pp.wmu.Unlock()
	m.pp.mu.Lock()
	fresh := m.pp.key == key && m.now().Sub(m.pp.at) < poolParentEvery
	if force { // Refresh: write again unless written within the last minute
		fresh = m.pp.key == key && m.now().Sub(m.pp.at) < time.Minute
	}
	backoff := !force && !m.pp.failedAt.IsZero() && m.now().Sub(m.pp.failedAt) < poolParentEvery
	m.pp.mu.Unlock()
	if fresh {
		return true
	}
	if backoff {
		return false // a write failed lately: jobs stay at Docker's own parent until the next try
	}
	out, err := m.writePoolParent(ctx, dk, parent, cpus, "")
	if err != nil {
		if force {
			// A slow refresh must not put every job start at Docker's own
			// parent: the parent most likely holds the right CPUs still.
			m.logf("pool parent %s: the refresh could not write its CPUs (%v)", parent, err)
			return false
		}
		m.pp.mu.Lock()
		m.pp.failedAt, m.pp.key = m.now(), ""
		m.pp.mu.Unlock()
		m.logf("pool parent %s: could not set its CPUs to %s (%v); jobs stay at Docker's own parent; tried again in %v", parent, cpus, err, poolParentEvery)
		return false
	}
	m.pp.mu.Lock()
	changed := m.pp.cpus != cpus
	m.pp.key, m.pp.at, m.pp.cpus, m.pp.failedAt = key, m.now(), cpus, time.Time{}
	m.pp.mu.Unlock()
	if changed {
		m.logf("pool parent %s: containers of kran's jobs and what they create run on CPUs %s (%s)", parent, cpus, out)
	}
	return true
}

// refreshPoolParent writes the last pool's CPUs again at every Refresh (its
// ten-minute tick): after a Docker or VM restart, which removes the parent,
// kept containers that Docker started again sit in a new parent without the
// pool's CPUs until a write. Nothing before the first job start of this
// daemon.
func (m *manager) refreshPoolParent(ctx context.Context, dk *dockerEnv) {
	parent := m.poolParent(dk)
	m.pp.mu.Lock()
	cpus := m.pp.cpus
	m.pp.mu.Unlock()
	if parent == "" || cpus == "" {
		return
	}
	m.ensurePoolParentAt(ctx, dk, parent, cpus, true)
}

// widenPoolParent gives the parent every CPU again (cpu_cap "ask": no
// pool), where it exists; once per daemon start.
func (m *manager) widenPoolParent(ctx context.Context, dk *dockerEnv) {
	parent := m.poolParent(dk)
	if parent == "" {
		return
	}
	key := parent + "|all"
	m.pp.wmu.Lock()
	defer m.pp.wmu.Unlock()
	m.pp.mu.Lock()
	done := m.pp.key == key
	m.pp.mu.Unlock()
	if done {
		return
	}
	all := poolCPUsOf(&superSpec{}, dk) // every CPU a container may use
	if all == "" {
		m.pp.mu.Lock()
		note := m.pp.key != parent+"|unknown"
		m.pp.key = parent + "|unknown"
		m.pp.mu.Unlock()
		if note {
			m.logf("pool parent %s: not widened: the CPUs a container may use are not known yet (tried again at the next job start)", parent)
		}
		return
	}
	out, err := m.writePoolParent(ctx, dk, parent, all, "widen")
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
