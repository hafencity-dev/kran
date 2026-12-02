package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	// Read afresh every time, never cached: a VM that crashed and came back
	// under a running daemon must not look like the boot the mark was made
	// in. A helper being recreated or a busy VM fails one read; three tries
	// a second apart cover that. When all fail the ID stays unknown and the
	// slot is cleared (wipeTornSlot): one extra sync, where a guess could
	// keep a torn file.
	return retryRead(3, time.Second, func() string {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		out, err := dk.run(ctx, nil, "exec", m.syncName(), "cat", bootIDPath)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	})
}

// markFsyncOff records that a job with fsync off uses the slot, with the
// boot ID of the kernel it runs on, before the job starts.
// The mark is on disk, fsynced with its directory, before the job starts;
// when that fails the caller keeps fsync on for the job.
func (m *manager) markFsyncOff(ctx context.Context, s *slot) error {
	id := m.bootID(ctx, s.loc)
	if id == "" {
		id = tornMark
	}
	m.pool.mu.Lock()
	meta := s.meta
	m.pool.mu.Unlock()
	if meta.NoFsyncBoot == id {
		return nil
	}
	meta.NoFsyncBoot = id
	if err := writeSlotMeta(m.pool.metaPath(s), meta); err != nil {
		return err
	}
	m.pool.mu.Lock()
	s.meta.NoFsyncBoot = id
	m.pool.mu.Unlock()
	return nil
}

// writeSlotMeta writes a slot's metadata; with a fsync-off mark in it, the
// file and its directory are synced, so the mark outlives a crash (a torn
// or lost mark would keep a torn slot).
func writeSlotMeta(path string, meta slotMeta) error {
	if meta.NoFsyncBoot == "" {
		return writeJSONAtomic(path, meta)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	tmp := path + ".tmp-" + randHex(4)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// retryRead runs read up to tries times, pause apart, until it answers.
func retryRead(tries int, pause time.Duration, read func() string) string {
	for i := 0; i < tries; i++ {
		if i > 0 {
			time.Sleep(pause)
		}
		if s := read(); s != "" {
			return s
		}
	}
	return ""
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
	err := m.withOwnerRepair(ctx, s, func() error {
		if h := m.tun.wipeFault; h != nil {
			if err := h(s); err != nil {
				return err
			}
		}
		if s.loc == locHost {
			return removeAllForce(m.pool.hostPath(s))
		}
		_, err := m.volumeApply(ctx, applyReq{Op: "remove", Slot: m.pool.ref(s).Path}, nil)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrSlotUnusable) {
			return err
		}
		return fmt.Errorf("clearing slot %s/%d: %w", short(s.repo), s.index, err)
	}
	os.Remove(m.pool.setupKeyPath(s))
	m.pool.mu.Lock()
	s.meta.NoFsyncBoot = ""
	s.manifest, s.synced, s.crossed, s.fresh = nil, nil, true, true
	meta := s.meta
	m.pool.mu.Unlock()
	writeSlotMeta(m.pool.metaPath(s), meta)
	return nil
}
