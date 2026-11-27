package execenv

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// VMMemoryReturner is a Manager that can make its Docker VM's guest give
// memory back to the host (SPEC §6.3, "returning a VM's memory"): reclaim
// page cache and compact the free memory, so that a hypervisor with free
// page reporting takes it back. Only a manager whose Docker runs in a VM of
// its own (a Mac) does anything.
type VMMemoryReturner interface {
	ReturnVMMemory(ctx context.Context, reclaim int64, compact bool) (VMReturn, error)
}

// VMReturn is what one step did, read in the guest around it.
type VMReturn struct {
	FreeBefore, FreeAfter int64 // the guest's MemFree
	// Short: the guest's kernel reclaimed less than asked (memory.reclaim
	// answered EAGAIN): what is left is in use.
	Short     bool
	Compacted bool
}

// vmReturnTimeout bounds one step. Reclaiming clean page cache takes well
// under a second per GiB; a step that takes longer is removed.
const vmReturnTimeout = 90 * time.Second

// vmReturnScript runs as root in a container with no capabilities, no
// network and a read-only root, in which the guest's cgroup2 root and its
// /proc/sys/vm are bind-mounted. $1 is the bytes to reclaim from the root
// cgroup (memory.reclaim: the kernel's own reclaim, coldest pages first; a
// guest without swap gives page cache and slab only, never a process's
// memory), $2 is 1 to compact afterwards. It prints MemFree before and
// after, ok or short, and compacted or no.
const vmReturnScript = `set -u
mf() { awk '/^MemFree:/ {print $2 * 1024}' /proc/meminfo; }
b=$(mf)
r=ok
if [ "$1" -gt 0 ]; then echo "$1" > /kran/host/cgroup/memory.reclaim 2>/dev/null || r=short; fi
c=no
if [ "$2" = 1 ]; then echo 1 > /kran/host/vm/compact_memory && c=compacted; fi
echo "$b $(mf) $r $c"`

func (m *manager) vmReturnName() string { return m.volume("memreturn") }

// vmReturnArgs is the one-shot container of a step. Not --privileged and
// with no capability: the guest's root (the VM's Docker maps no user
// namespace) writes the two root-owned files through their owner's
// permission bits, which needs none, and the bind mounts are all it reaches
// beyond its own read-only root; they are what the step writes.
// (Checked on Ubuntu 24.04's Docker with AppArmor's docker-default and the
// default seccomp profile, the guest's own setup.)
func (m *manager) vmReturnArgs(reclaim int64, compact bool) []string {
	c := "0"
	if compact {
		c = "1"
	}
	return []string{"run", "--rm", "--name", m.vmReturnName(), "--label", "kran.ns=" + m.ns, "--label", "kran.role=memreturn",
		"--pull=never", "--network", "none", "--user", "0:0", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "64m", "--pids-limit", "16",
		"--mount", "type=bind,src=/sys/fs/cgroup,dst=/kran/host/cgroup",
		"--mount", "type=bind,src=/proc/sys/vm,dst=/kran/host/vm",
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", vmReturnScript, "sh", strconv.FormatInt(max(0, reclaim), 10), c}
}

// ReturnVMMemory runs one step in the Docker VM. It needs the runner image
// of this version (built with the first container job; never built here).
func (m *manager) ReturnVMMemory(ctx context.Context, reclaim int64, compact bool) (VMReturn, error) {
	if !m.vmLayout() {
		return VMReturn{}, errors.New("this node's Docker does not run in a VM of its own")
	}
	dk, reason := m.docker()
	if dk == nil {
		return VMReturn{}, fmt.Errorf("%w: %s", ErrRuntimeUnavailable, reason)
	}
	ctx, cancel := context.WithTimeout(ctx, vmReturnTimeout)
	defer cancel()
	dk.run(ctx, nil, "rm", "--force", m.vmReturnName()) // one left by a step cut short
	out, err := dk.run(ctx, nil, m.vmReturnArgs(reclaim, compact)...)
	if err != nil {
		if ctx.Err() != nil {
			// Never leave a step running behind the node's back.
			rmCtx, rmCancel := context.WithTimeout(context.Background(), 10*time.Second)
			dk.run(rmCtx, nil, "rm", "--force", m.vmReturnName())
			rmCancel()
		}
		return VMReturn{}, err
	}
	return parseVMReturn(string(out))
}

func parseVMReturn(s string) (VMReturn, error) {
	f := strings.Fields(strings.TrimSpace(s))
	if len(f) != 4 {
		return VMReturn{}, fmt.Errorf("the step printed %q, not its four figures", strings.TrimSpace(s))
	}
	b, err1 := strconv.ParseInt(f[0], 10, 64)
	a, err2 := strconv.ParseInt(f[1], 10, 64)
	if err1 != nil || err2 != nil || (f[2] != "ok" && f[2] != "short") || (f[3] != "compacted" && f[3] != "no") {
		return VMReturn{}, fmt.Errorf("the step printed %q, not its four figures", strings.TrimSpace(s))
	}
	return VMReturn{FreeBefore: b, FreeAfter: a, Short: f[2] == "short", Compacted: f[3] == "compacted"}, nil
}
