package execenv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A slot with entries another user owns (SPEC §6.2).
//
// A job container drops to the node's uid (kran-init), but what the job
// starts through its Docker socket does not: `docker run -v "$PWD":/src
// image` writes into the job's workspace as root. Those entries belong to
// uid 0 in the slot, and the sync, which runs as the node's uid (in the
// sync helper for a volume slot, in the daemon for a host slot), may not
// delete or open them: "remove .x/out.json: permission denied" before any
// later job given that slot started, and three of those in a row marked the
// node degraded (seen 2026-12-02).
//
// The cure is on the failure, not on every job: when an apply step of a
// slot that held files fails with a permission error, kran gives the slot's
// entries owned by another user back to the sync's user as root, confined
// to that one slot (repairSlotOwner), and runs the step once more. A slot
// where that is not possible or does not help is taken out of use
// (slotPool.quarantine) and the job gets another: Diff gives a fresh slot
// itself; Commit, which cannot (its blobs went to the first slot's plan),
// answers ErrSlotUnusable, which the daemon turns into "busy", never a
// failure counted against the node.

// ErrSlotUnusable: a slot held entries that kran could not make its own
// again; it is out of use and another slot takes the job.
var ErrSlotUnusable = errors.New("workspace slot taken out of use")

type slotUnusableError struct {
	slot  string // "<repo prefix>/<n>"
	cause error  // the permission error of the apply step; names the entry
	did   string // what kran did about it
}

func (e *slotUnusableError) Error() string {
	return fmt.Sprintf("slot %s holds entries kran may not change (%v); %s", e.slot, e.cause, e.did)
}
func (e *slotUnusableError) Is(t error) bool { return t == ErrSlotUnusable }
func (e *slotUnusableError) Unwrap() error   { return e.cause }

// permissionDenied reports an apply step that failed for a permission: an
// errno the error wraps, in-process or carried across the helper's answer
// (applyResult.Errno). Never the error's words: they hold file names a job
// chooses (a file called "permission denied" is no permission error).
func permissionDenied(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) || errors.Is(err, fs.ErrPermission)
}

// ownerRepair is what a repair did.
type ownerRepair struct {
	Changed int      // entries given back
	Sample  []string // the first of them, relative to the slot
	Skipped int      // entries on another device or at a mount point left alone
	// Linked: regular files of another user with more than one link, left
	// alone (the other name may be a file outside the slot, which a change
	// of the owner would change too); LinkedSample names the first.
	Linked       int
	LinkedSample []string
}

// leftAlone says what the walk left alone, for a reason line ("" when
// nothing).
func (r ownerRepair) leftAlone() string {
	var parts []string
	if r.Linked > 0 {
		parts = append(parts, fmt.Sprintf("%d files of another user with more than one link (%s) were left alone, as one of their names may be outside the slot", r.Linked, strings.Join(r.LinkedSample, ", ")))
	}
	if r.Skipped > 0 {
		parts = append(parts, fmt.Sprintf("%d mount points inside the slot were not entered", r.Skipped))
	}
	return strings.Join(parts, "; ")
}

const ownerSample = 5

// repairSlotOwner gives every entry of the slot <base>/<sub> that is not
// owned by uid to uid:gid. Run as root in the sync helper (or in a throwaway
// container for a host slot), it is confined to the slot:
//
//   - sub is validated as "<repo>/<n>" (slotSubpath: no "..", no absolute
//     path, a repo id and an index only);
//   - every component below base is opened with O_NOFOLLOW, and the walk
//     goes by file descriptors only, so a symlink a job planted (in the
//     slot, or in place of the slot or the repo directory) is never
//     followed;
//   - every entry the walk may change is opened once, with
//     O_PATH|O_NOFOLLOW below its parent's descriptor; its type, owner,
//     device and link count are read from THAT descriptor (fstat), and the
//     change goes through the same descriptor (fchownat with AT_EMPTY_PATH),
//     so what is changed is the inode that was looked at, never what the name
//     points to a moment later; nothing in the walk reads or changes by name;
//   - a symlink is given back itself, never its target (the descriptor of a
//     symlink opened with O_PATH|O_NOFOLLOW is the link);
//   - a non-directory of another user with more than one link (a regular
//     file, FIFO, socket, device node) is left alone: one of its names may
//     be outside the slot, which a change of its owner would change too;
//   - an entry whose device differs from the slot's, or that is a mount
//     point of the mount table, is neither entered nor changed;
//   - a directory swapped between its look and its opening is not entered
//     (the opened directory's device and inode are compared) and is changed
//     through the descriptor that was compared.
//
// A host slot is reached through the container engine's bind mount, which
// resolves a symlink in the mount's source on the host: o.Ident, the device
// and inode of the slot directory the daemon opened without following
// (slotIdentity), is compared with the fstat of the slot directory this walk
// opens, once, before the first change; the walk goes on below that very
// descriptor.
//
// o.Chown is a parameter so a test can run the walk without being root.
func repairSlotOwner(base, sub string, o repairOpts) (ownerRepair, error) {
	var rep ownerRepair
	if !ownerWalkSupported {
		return rep, errors.New("the repair walk needs Linux (O_PATH descriptors)")
	}
	uid, gid := o.Uid, o.Gid
	sub, err := slotSubpath(sub)
	if err != nil {
		return rep, err
	}
	if uid <= 0 || gid < 0 {
		return rep, fmt.Errorf("repair to uid %d gid %d refused: not an owner kran syncs as", uid, gid)
	}
	if !filepath.IsAbs(base) || filepath.Clean(base) != base {
		return rep, fmt.Errorf("repair base %q is not a clean absolute path", base)
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return rep, nil
		}
		return rep, err
	}
	comps := strings.Split(sub, "/")
	for _, c := range comps[:len(comps)-1] {
		next, err := unix.Openat(fd, c, dirFlags, 0)
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) {
			return rep, nil
		}
		if err != nil {
			return rep, fmt.Errorf("open %s below %s: %w", c, base, err)
		}
		fd = next
	}
	// The slot directory itself: opened once, and everything below is
	// reached from this descriptor.
	slotFd, err := unix.Openat(fd, comps[len(comps)-1], dirFlags, 0)
	unix.Close(fd)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return rep, nil
		}
		return rep, fmt.Errorf("open slot %s below %s (a symlink is never followed): %w", sub, base, err)
	}
	d := os.NewFile(uintptr(slotFd), sub)
	defer d.Close()
	var st unix.Stat_t
	if err := unix.Fstat(slotFd, &st); err != nil {
		return rep, err
	}
	slotPath := path.Join(base, sub)
	mountsOf := o.Mounts
	if mountsOf == nil {
		mountsOf = readMountPoints
	}
	mounts, err := mountsOf()
	if err != nil {
		// A bind mount from the same file system is not another device:
		// the mount table is what shows it. Without it nothing is changed.
		return rep, fmt.Errorf("the mount table cannot be read (%v), so mount points inside the slot cannot be told; nothing was changed", err)
	}
	w := &ownerWalk{uid: uid, gid: gid, dev: uint64(st.Dev), o: o, rep: &rep}
	for _, mp := range mounts {
		if rel, ok := strings.CutPrefix(mp, slotPath+"/"); ok {
			if w.mounts == nil {
				w.mounts = map[string]bool{}
			}
			w.mounts[rel] = true
		}
	}
	if o.Ident != nil && (uint64(st.Dev) != o.Ident.Dev || uint64(st.Ino) != o.Ident.Ino) {
		// The daemon checked one directory (not a symlink) and a container
		// engine mounted another (a symlink swapped in after the check is
		// resolved by the engine, which the walk never sees): nothing is
		// changed.
		return rep, fmt.Errorf("the slot is not the directory the node checked (device %d inode %d, expected %d and %d): it was replaced; nothing was changed",
			uint64(st.Dev), uint64(st.Ino), o.Ident.Dev, o.Ident.Ino)
	}
	err = w.dir(d, st, ".")
	return rep, err
}

// slotIdent is the device and inode of a slot directory.
type slotIdent struct{ Dev, Ino uint64 }

// repairOpts: the owner to give entries to, how to change one, and what the
// slot's directory must be.
type repairOpts struct {
	Uid, Gid int
	// Chown changes the owner of the inode a descriptor stands for: an
	// O_PATH descriptor (a non-directory) or the open descriptor of a
	// directory. Never a name.
	Chown func(fd int, uid, gid int) error
	Ident *slotIdent // nil: not checked (a slot of the volume, reached by the helper's own path)
	// Mounts lists the mount points of this mount namespace (nil: the
	// process's own, /proc/self/mountinfo).
	Mounts func() ([]string, error)
	// Tests: AfterStat may change what fstat said of the entry rel;
	// BeforeChown runs between the look at a non-directory and its change.
	AfterStat   func(rel string, st *unix.Stat_t)
	BeforeChown func(rel string)
}

type ownerWalk struct {
	uid, gid int
	dev      uint64
	mounts   map[string]bool // mount points below the slot, relative to it
	o        repairOpts
	rep      *ownerRepair
}

// give changes the owner of the inode fd stands for.
func (w *ownerWalk) give(fd int, rel string) error {
	if err := w.o.Chown(fd, w.uid, w.gid); err != nil {
		return fmt.Errorf("give back %s: %w", rel, err)
	}
	w.rep.Changed++
	if len(w.rep.Sample) < ownerSample {
		w.rep.Sample = append(w.rep.Sample, rel)
	}
	return nil
}

// entry looks at the entry name of the directory dirfd and gives it back when
// it is another user's. Its one descriptor is opened O_PATH|O_NOFOLLOW; what
// is read and changed is that descriptor's inode.
func (w *ownerWalk) entry(dirfd int, name, rel string) error {
	if w.mounts[rel] {
		w.rep.Skipped++
		return nil
	}
	pfd, err := unix.Openat(dirfd, name, oPath|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("open %s: %w", rel, err)
	}
	defer unix.Close(pfd)
	var st unix.Stat_t
	if err := unix.Fstat(pfd, &st); err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if w.o.AfterStat != nil {
		w.o.AfterStat(rel, &st)
	}
	if uint64(st.Dev) != w.dev {
		w.rep.Skipped++
		return nil
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		if int(st.Uid) == w.uid {
			return nil
		}
		if st.Nlink > 1 {
			w.rep.Linked++
			if len(w.rep.LinkedSample) < ownerSample {
				w.rep.LinkedSample = append(w.rep.LinkedSample, rel)
			}
			return nil
		}
		if w.o.BeforeChown != nil {
			w.o.BeforeChown(rel)
		}
		return w.give(pfd, rel)
	}
	if beforeOwnerOpen != nil {
		beforeOwnerOpen(rel)
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(dirfd, name, dirFlags, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
			return nil // replaced since the look: nothing is followed
		}
		return fmt.Errorf("open %s: %w", rel, err)
	}
	d := os.NewFile(uintptr(fd), name)
	defer d.Close()
	var st2 unix.Stat_t
	if err := unix.Fstat(fd, &st2); err != nil {
		return fmt.Errorf("stat %s: %w", rel, err)
	}
	if st2.Dev != st.Dev || st2.Ino != st.Ino {
		return nil // another directory than the one looked at
	}
	return w.dir(d, st, rel)
}

// dir gives back the directory d (open, its device and inode compared with
// what was looked at) when it is another user's, then walks what is in it.
func (w *ownerWalk) dir(d *os.File, st unix.Stat_t, rel string) error {
	fd := int(d.Fd())
	if int(st.Uid) != w.uid {
		if err := w.give(fd, rel); err != nil {
			return err
		}
	}
	if afterOwnerOpen != nil {
		afterOwnerOpen(rel)
	}
	names, err := d.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("list %s: %w", rel, err)
	}
	for _, n := range names {
		child := n
		if rel != "." {
			child = rel + "/" + n
		}
		if err := w.entry(fd, n, child); err != nil {
			return err
		}
	}
	return nil
}

// beforeOwnerOpen lets a test swap a directory between its look and its
// opening.
var beforeOwnerOpen func(rel string)

// afterOwnerOpen lets a test swap a directory after it was opened and
// checked.
var afterOwnerOpen func(rel string)

// realRepairOpts is what the helper's repair op runs with.
func realRepairOpts(uid, gid int, ident *slotIdent) repairOpts {
	return repairOpts{Uid: uid, Gid: gid, Chown: chownFd, Ident: ident}
}

// slotIdentity opens the slot directory <root>/<repo>/<n> the way the walk
// does, without following a symlink in any component below root (root is
// kran's own slots directory), and returns its device and inode. A slot that
// is a symlink, or below a repo directory that is one, is refused: a bind
// mount's source is resolved by the container engine, which would mount (and
// the repair would change) whatever the link points to.
func slotIdentity(root, repo string, index int) (slotIdent, error) {
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return slotIdent{}, fmt.Errorf("open %s: %w", root, err)
	}
	for _, c := range []string{repo, strconv.Itoa(index)} {
		next, err := unix.Openat(fd, c, dirFlags, 0)
		unix.Close(fd)
		if err != nil {
			return slotIdent{}, fmt.Errorf("%s below %s is not a plain directory (a symlink there is never followed): %w", c, root, err)
		}
		fd = next
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return slotIdent{}, err
	}
	return slotIdent{Dev: uint64(st.Dev), Ino: uint64(st.Ino)}, nil
}

// readMountPoints lists the mount points of this process's mount namespace.
func readMountPoints() ([]string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	return parseMountinfo(string(b)), nil
}

// parseMountinfo reads the mount points (the fifth field) of
// /proc/self/mountinfo; the kernel escapes space, tab, newline and backslash
// in them as \040, \011, \012 and \134.
func parseMountinfo(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		out = append(out, unescapeMountinfo(f[4]))
	}
	return out
}

func unescapeMountinfo(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// fchownat is the real call; a test records the flags it gets.
var fchownat = unix.Fchownat

// chownFd changes the owner of the inode fd stands for, a symlink itself
// when fd is an O_PATH descriptor of one: fchownat on the descriptor with an
// empty path and AT_EMPTY_PATH. It needs no capability beyond CHOWN (and
// DAC_OVERRIDE/FOWNER for entries the sync user cannot touch), which the
// repair's containers have (measured with exactly those three), so the
// /proc/self/fd form is not needed and the walk needs no /proc but for the
// mount table.
func chownFd(fd, uid, gid int) error {
	return fchownat(fd, "", uid, gid, atEmptyPath)
}

// repairOwner gives the slot's foreign-owned entries back to the sync's
// user with the rights kran can get: a root exec in the sync helper for a
// slot in the volume, a throwaway root container with only that slot
// mounted for a host slot on a Linux node with its own Docker. Where there
// is no way (a native node, a Mac's host slot) the error says so.
func (m *manager) repairOwner(ctx context.Context, s *slot) (ownerRepair, error) {
	if h := m.tun.repairOwner; h != nil {
		return h(ctx, s)
	}
	req := applyReq{Op: "repair", Slot: s.repo + "/" + strconv.Itoa(s.index), Uid: os.Getuid(), Gid: os.Getgid()}
	ctx, cancel := context.WithTimeout(ctx, slotRepairTimeout)
	defer cancel()
	if s.loc == locVolume {
		req.asRoot = true
		need, err := m.volumeRun(ctx, req, nil, nil)
		return ownerRepair{Changed: need.Changed, Sample: need.Sample, Skipped: need.Skipped, Linked: need.Linked, LinkedSample: need.LinkedSample}, err
	}
	if runtime.GOOS != "linux" || m.vmLayout() {
		return ownerRepair{}, errors.New("this node's workspace slots are on the host's own disk, which kran cannot reach as root")
	}
	dk, why := m.docker()
	if dk == nil {
		return ownerRepair{}, fmt.Errorf("no container runtime to get root with (%s)", why)
	}
	if dk.info.rootless() || m.rootless.Load() {
		// Root in a rootless engine's container is the node's own user, and
		// the node's uid there is a subordinate uid of the host: a walk to
		// "the node's uid" would give the slot away to a uid the node cannot
		// remove it as.
		return ownerRepair{}, errors.New("this node's Docker is rootless: root in its containers is the node's own user, so there is no way to give a host slot's entries back to it")
	}
	return m.repairHostSlot(ctx, dk, s, req)
}

// slotRepairTimeout bounds one repair; a slot is a repository's tree.
const slotRepairTimeout = 10 * time.Minute

// hostRepairArgs is the throwaway container of a host slot's repair: root
// inside, with the three capabilities the walk needs and no others, no
// network, a read-only root file system, and nothing mounted but the one
// slot at /slot/<repo>/<n> (base /slot; the apply side confines the walk
// to that subpath again).
func (m *manager) hostRepairArgs(image, hostSlot, sub string) []string {
	return []string{"run", "--rm", "--interactive", "--pull=never", "--user", "0:0", "--network", "none",
		"--cap-drop", "ALL", "--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
		"--security-opt", "no-new-privileges", "--read-only",
		"--cpus", "1", "--memory", "512m", "--pids-limit", "256",
		"--label", "kran.ns=" + m.ns, "--label", "kran.role=trim",
		"--mount", "type=bind,src=" + hostSlot + ",dst=/slot/" + sub,
		"--entrypoint", ctrRunnerKran, image, "internal", "apply", "--base", "/slot"}
}

func (m *manager) repairHostSlot(ctx context.Context, dk *dockerEnv, s *slot, req applyReq) (ownerRepair, error) {
	image := ""
	if m.imageBuilt(ctx, dk) {
		image = m.imageTag()
	} else {
		image = m.previousRunnerImage()
	}
	if image == "" {
		return ownerRepair{}, fmt.Errorf("%w: no runner image to get root with", ErrRuntimeUnavailable)
	}
	sub, err := slotSubpath(req.Slot)
	if err != nil {
		return ownerRepair{}, err
	}
	hostSlot := m.pool.hostPath(s)
	id, err := slotIdentity(m.l.slotsDir(), s.repo, s.index)
	if err != nil {
		return ownerRepair{}, err
	}
	req.Dev, req.Ino = id.Dev, id.Ino
	return m.runHostRepair(ctx, dk, image, hostSlot, sub, req)
}

// runHostRepair starts the throwaway container for hostSlot; req carries
// the identity the walk must find there.
func (m *manager) runHostRepair(ctx context.Context, dk *dockerEnv, image, hostSlot, sub string, req applyReq) (ownerRepair, error) {
	args := m.hostRepairArgs(image, hostSlot, sub)
	cmd := exec.CommandContext(ctx, dk.cli, args...)
	cmd.Env = dk.cliEnv
	need, err := m.runApplyCmd(ctx, cmd, req, nil, nil)
	return ownerRepair{Changed: need.Changed, Sample: need.Sample, Skipped: need.Skipped, Linked: need.Linked, LinkedSample: need.LinkedSample}, err
}

// withOwnerRepair runs op, one apply step on slot s. When it fails with a
// permission error and the slot held files (a failure on an empty slot is
// the node's own, not a foreign entry), the foreign-owned entries are given
// back and op runs once more. A step that still fails for a permission, or
// a repair that could not be done, is a *slotUnusableError naming the
// entry (the permission error's own words) and what kran did.
func (m *manager) withOwnerRepair(ctx context.Context, s *slot, op func() error) error {
	err := op()
	if err == nil || !permissionDenied(err) || ctx.Err() != nil || m.pool.isFresh(s) {
		return err
	}
	name := short(s.repo) + "/" + strconv.Itoa(s.index)
	rep, rerr := m.repairOwner(ctx, s)
	if rerr != nil {
		did := fmt.Sprintf("kran has no way to give them back (%v); the slot is taken out of use and another is given", rerr)
		m.logf("slot %s: %v; %s", name, err, did)
		return &slotUnusableError{slot: name, cause: err, did: did}
	}
	if rep.Changed == 0 {
		did := "none of its entries could be given back (none belongs to another user"
		if left := rep.leftAlone(); left != "" {
			did = "nothing could be given back (" + left
		}
		did += "); the slot is taken out of use and another is given"
		m.logf("slot %s: %v; %s", name, err, did)
		return &slotUnusableError{slot: name, cause: err, did: did}
	}
	m.logf("slot %s: %v; gave %d entries of another user back to the sync user as root (%s)%s, trying the step again",
		name, err, rep.Changed, strings.Join(rep.Sample, ", "), leftNote(rep))
	err = op()
	if err == nil {
		return nil
	}
	if permissionDenied(err) {
		did := fmt.Sprintf("kran gave back %d entries as root (%s)%s and it still fails; the slot is taken out of use and another is given", rep.Changed, strings.Join(rep.Sample, ", "), leftNote(rep))
		m.logf("slot %s: %v; %s", name, err, did)
		return &slotUnusableError{slot: name, cause: err, did: did}
	}
	return err
}

// leftNote is ", <what was left alone>" or "".
func leftNote(r ownerRepair) string {
	if l := r.leftAlone(); l != "" {
		return ", " + l
	}
	return ""
}

// maxSlotReplacements bounds how many slots one Diff takes out of use.
const maxSlotReplacements = 2

// replaceSlot takes the unusable slot s out of use and acquires another for
// its holder (same repo, same worktree hint, same location). The holder's
// ref changes: the caller hands the new one on.
func (m *manager) replaceSlot(ctx context.Context, s *slot) (*slot, error) {
	m.pool.mu.Lock()
	repo, hint, loc := s.repo, s.meta.Hint, s.loc
	m.pool.mu.Unlock()
	m.pool.quarantine(s)
	next, err := m.pool.acquire(ctx, repo, hint, loc)
	if err != nil {
		return nil, err
	}
	m.logf("slot %s/%d taken out of use; the job got slot %s/%d instead", short(repo), s.index, short(repo), next.index)
	return next, nil
}
