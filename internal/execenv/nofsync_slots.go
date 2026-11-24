package execenv

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
)

// Fsync off (runtime.container.fsync = "off", SPEC §6.8): what the node
// does around the filter in nofsync_linux.go.

const bootIDPath = "/proc/sys/kernel/random/boot_id"

// tornMark stands for a boot ID that could not be read: it equals no real
// one, so the slot is cleared at its next use.
const tornMark = "?"

// fsyncRulesFor is KRAN_INIT_NOFSYNC: what outlives the job really syncs
// (the shared caches, the toolchains, a shared home), the job's workspace
// never does, and everything else (the job's /tmp and container layers,
// gone with it) is its own. A fresh home dies with the job.
func fsyncRulesFor(root, home string, freshHome bool) string {
	rules := []string{"+" + ctrCache, "+" + ctrTools}
	if !freshHome && home != "" && home != "/" {
		rules = append(rules, "+"+home)
	}
	rules = append(rules, "-"+root)
	return strings.Join(rules, "\n")
}

// bootID is the boot ID of the kernel the slots at loc live on: this
// machine's, or for the Docker volume (a Mac) the VM's, read through the
// sync helper. "" when it cannot be read.
func (m *manager) bootID(ctx context.Context, loc slotLoc) string {
	if f := m.tun.bootID; f != nil {
		return f(loc)
	}
	if loc == locHost {
		b, _ := os.ReadFile(bootIDPath)
		return strings.TrimSpace(string(b))
	}
	dk, _ := m.docker()
	if dk == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := dk.run(ctx, nil, "exec", m.syncName(), "cat", bootIDPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// markFsyncOff records that a job with fsync off uses the slot, with the
// boot ID of the kernel it runs on, before the job starts.
func (m *manager) markFsyncOff(ctx context.Context, s *slot) {
	id := m.bootID(ctx, s.loc)
	if id == "" {
		id = tornMark
	}
	m.pool.mu.Lock()
	changed := s.meta.NoFsyncBoot != id
	s.meta.NoFsyncBoot = id
	meta := s.meta
	m.pool.mu.Unlock()
	if changed {
		writeJSONAtomic(m.pool.metaPath(s), meta)
	}
}

// wipeTornSlot deletes the files of a slot a job with fsync off used in an
// earlier boot of the kernel it lives on, so a file torn by a crash never
// survives (node_modules, .next/cache, a build directory: whatever the slot
// kept between jobs). The next sync fills it again. The slot is the
// caller's (just acquired). The mark is read at acquisition, which is also
// the first use after a daemon start, so the check "at daemon start" needs
// no pass of its own.
func (m *manager) wipeTornSlot(ctx context.Context, s *slot) error {
	m.pool.mu.Lock()
	mark := s.meta.NoFsyncBoot
	m.pool.mu.Unlock()
	if mark == "" {
		return nil
	}
	if cur := m.bootID(ctx, s.loc); cur != "" && cur == mark {
		return nil
	}
	m.logf("slot %s/%d: a job with fsync off ran in it before the last boot of its machine; deleting its files, so nothing torn by a crash is kept", short(s.repo), s.index)
	if s.loc == locHost {
		if err := removeAllForce(m.pool.hostPath(s)); err != nil {
			return fmt.Errorf("clearing slot %s/%d: %w", short(s.repo), s.index, err)
		}
	} else if _, err := m.volumeApply(ctx, applyReq{Op: "remove", Slot: m.pool.ref(s).Path}, nil); err != nil {
		return fmt.Errorf("clearing slot %s/%d: %w", short(s.repo), s.index, err)
	}
	os.Remove(m.pool.setupKeyPath(s))
	m.pool.mu.Lock()
	s.meta.NoFsyncBoot = ""
	s.manifest, s.synced, s.crossed, s.fresh = nil, nil, true, true
	meta := s.meta
	m.pool.mu.Unlock()
	writeJSONAtomic(m.pool.metaPath(s), meta)
	return nil
}
