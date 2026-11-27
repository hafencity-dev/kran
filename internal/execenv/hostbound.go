package execenv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The host under a Mac's VM disk (SPEC §6.2, §6.3): the VM's disk is a
// file on the Mac that grows as the guest writes. When the volume holding
// it keeps less than proto.VMHostDiskFloor free, the runtime takes no new
// job (checkHostDiskFloor, and the scheduler by the same reading) and each
// trim pass deletes kran's own state, in this order: idle workspace slots
// in the guest, finished job dirs and blobs on the host, then a guest
// fstrim so the blocks the guest freed go back to the Mac. It never removes
// a volume, an image or a container, never prunes Docker, and never stops,
// restarts or resizes the VM.

const (
	// hostTrimMargin: a pass trims towards the floor plus this, so the next
	// few gigabytes a job writes do not start another pass at once.
	hostTrimMargin = 5 * gib
	// hostTrimEvery spaces the passes while the host stays short (job dirs
	// are walked to size them; the reaper runs every 30 s).
	hostTrimEvery = 5 * time.Minute
	// hostTrimMinAge: job dirs that finished, and blobs used, within this
	// stay (a job's output is still read, a sync may commit a blob soon).
	hostTrimMinAge = time.Hour
	// hostFstrimEvery and hostFstrimTimeout bound the guest fstrim.
	hostFstrimEvery   = time.Hour
	hostFstrimTimeout = 10 * time.Minute
)

// hostTrimState is the last pass and the fstrim's last attempt. The fstrim
// runs in a goroutine of its own (it may take minutes; the reaper's other
// work must not wait for it); fstrimWord is its last word.
type hostTrimState struct {
	mu            sync.Mutex
	last          *proto.VMHostTrim
	passAt        time.Time
	fstrimTry     time.Time
	fstrimAt      time.Time
	fstrimWord    string
	fstrimRunning bool
	fstrimWG      sync.WaitGroup // tests wait for it
}

// vmHostDisk is the node's fresh reading of the host under its VM's disk,
// or nil.
func (m *manager) vmHostDisk() *proto.VMHostDisk {
	if m.opts.VMDisk == nil {
		return nil
	}
	h := m.opts.VMDisk()
	if !h.Fresh(m.now()) || len(h.Files) == 0 {
		return nil
	}
	return h
}

// checkHostDiskFloor refuses a container slot while the host under the VM's
// disk is below proto.VMHostDiskFloor (running jobs are not touched).
func (m *manager) checkHostDiskFloor() error {
	h := m.vmHostDisk()
	if h == nil || !h.Short() {
		return nil
	}
	return fmt.Errorf("%w: the volume under %s's Linux VM disk has %s free, below the %s kran keeps there; the VM takes no new job while kran trims its own workspaces, job dirs and blobs",
		ErrDiskFloor, m.opts.NodeName, fmtGiB(h.HostFree), fmtGiB(proto.VMHostDiskFloor))
}

// hostTrimSteps are the pass's steps, in order; tests replace them.
type hostTrimSteps struct {
	// hostFree reads the host volume under the VM's disk again.
	hostFree func() int64
	// sameVolume: kran's state dir is on that volume, so its job dirs
	// and blobs count there.
	sameVolume bool
	guestSlots func(ctx context.Context, want int64) (n int, freed int64)
	jobDirs    func(want int64) (n int, freed int64)
	blobs      func(want int64) (n int, freed int64)
	// fstrim is nil when it is not due.
	fstrim func(ctx context.Context) string
}

// runHostTrim runs the steps in their order towards the floor plus the
// margin: the guest's idle slots first (what the guest frees comes back to
// the host only through fstrim, so they count by the guest's own figure),
// then the host's job dirs and blobs while the host still lacks room, then
// fstrim.
func runHostTrim(ctx context.Context, s hostTrimSteps, before int64) proto.VMHostTrim {
	target := proto.VMHostDiskFloor + hostTrimMargin
	r := proto.VMHostTrim{HostFreeBefore: before}
	if s.guestSlots != nil {
		r.Slots, r.SlotsFreed = s.guestSlots(ctx, target-before)
	}
	free := before
	if s.sameVolume && ctx.Err() == nil {
		if free < target && s.jobDirs != nil {
			r.JobDirs, r.JobDirsFreed = s.jobDirs(target - free)
			free = s.hostFree()
		}
		if free < target && s.blobs != nil {
			r.Blobs, r.BlobsFreed = s.blobs(target - free)
			free = s.hostFree()
		}
	}
	if s.fstrim != nil && ctx.Err() == nil {
		r.Fstrim = s.fstrim(ctx)
	}
	r.HostFreeAfter = s.hostFree()
	return r
}

// trimForHost is the reaper's pass for a host short under the VM's disk.
func (m *manager) trimForHost(ctx context.Context) {
	h := m.vmHostDisk()
	if h == nil || !h.Short() {
		return
	}
	now := m.now()
	m.ht.mu.Lock()
	due := m.ht.passAt.IsZero() || now.Sub(m.ht.passAt) >= hostTrimEvery
	fstrimDue := m.ht.fstrimTry.IsZero() || now.Sub(m.ht.fstrimTry) >= hostFstrimEvery
	if due {
		m.ht.passAt = now
		if fstrimDue {
			m.ht.fstrimTry = now
		}
	}
	m.ht.mu.Unlock()
	if !due {
		return
	}
	file := h.Files[0]
	hostFree := func() int64 {
		if free, err := m.hostFreeOf(file); err == nil {
			return free
		}
		return h.HostFree
	}
	before := hostFree()
	m.logf("disk: the volume under the Linux VM's disk on %s has %s free, below the %s kran keeps there: trimming kran's own idle workspaces in the VM, then its old job dirs and blobs, then fstrim in the VM",
		m.opts.NodeName, fmtGiB(before), fmtGiB(proto.VMHostDiskFloor))
	steps := hostTrimSteps{
		hostFree:   hostFree,
		sameVolume: sameDevice(m.l.state, file),
		guestSlots: m.hostTrimGuestSlots,
		jobDirs:    m.hostTrimJobDirs,
		blobs:      func(want int64) (int, int64) { return m.blobs.trimOlder(want, m.now().Add(-hostTrimMinAge)) },
	}
	if fstrimDue {
		steps.fstrim = func(ctx context.Context) string { return m.startFstrim(ctx, h.Instance) }
	}
	r := runHostTrim(ctx, steps, before)
	r.At = now.UTC()
	m.ht.mu.Lock()
	m.ht.last = &r
	m.ht.mu.Unlock()
	m.logf("disk: trim for the host under the Linux VM's disk: %s", hostTrimWords(r))
}

// startFstrim starts the guest fstrim in a goroutine of its own, once at a
// time; its word goes to the status when it ends.
func (m *manager) startFstrim(ctx context.Context, inst string) string {
	m.ht.mu.Lock()
	defer m.ht.mu.Unlock()
	if m.ht.fstrimRunning {
		return "fstrim still running in the VM"
	}
	m.ht.fstrimRunning = true
	m.ht.fstrimWord = "fstrim running in the VM since " + m.now().UTC().Format("15:04") + " UTC"
	m.ht.fstrimWG.Add(1)
	go func() {
		defer m.ht.fstrimWG.Done()
		s := m.fstrimGuest(ctx, inst)
		m.ht.mu.Lock()
		m.ht.fstrimRunning = false
		m.ht.fstrimWord = s
		if strings.HasPrefix(s, "fstrim ran") {
			m.ht.fstrimAt = m.now()
		}
		m.ht.mu.Unlock()
		m.logf("disk: %s", s)
	}()
	return "fstrim started in the VM"
}

// hostTrimWords says what a pass did, in its order.
func hostTrimWords(r proto.VMHostTrim) string {
	parts := []string{
		fmt.Sprintf("%d idle %s in the VM (%s there)", r.Slots, plural(r.Slots, "workspace", "workspaces"), fmtGiB(r.SlotsFreed)),
		fmt.Sprintf("%d job %s (%s)", r.JobDirs, plural(r.JobDirs, "dir", "dirs"), fmtGiB(r.JobDirsFreed)),
		fmt.Sprintf("%d %s (%s)", r.Blobs, plural(r.Blobs, "blob", "blobs"), fmtGiB(r.BlobsFreed)),
	}
	s := "removed " + strings.Join(parts, ", ") + fmt.Sprintf("; host free %s before, %s after", fmtGiB(r.HostFreeBefore), fmtGiB(r.HostFreeAfter))
	if r.Fstrim != "" {
		s += "; " + r.Fstrim
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// hostTrimStatus is the last pass for the runtime's status (nil: none ran).
func (m *manager) hostTrimStatus() *proto.VMHostTrim {
	m.ht.mu.Lock()
	defer m.ht.mu.Unlock()
	if m.ht.last == nil {
		return nil
	}
	r := *m.ht.last
	if m.ht.fstrimWord != "" {
		r.Fstrim = m.ht.fstrimWord
	}
	if !m.ht.fstrimAt.IsZero() {
		r.FstrimAt = m.ht.fstrimAt.UTC()
	}
	return &r
}

// hostFreeOf is the free space of the host volume holding file.
func (m *manager) hostFreeOf(file string) (int64, error) {
	if f := m.tun.hostFree; f != nil {
		return f(file)
	}
	free, _, err := diskSpace(file)
	return free, err
}

// sameDevice reports whether a and b are on the same filesystem.
func sameDevice(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA != nil || errB != nil {
		return false
	}
	sa, okA := fa.Sys().(*syscall.Stat_t)
	sb, okB := fb.Sys().(*syscall.Stat_t)
	return okA && okB && sa.Dev == sb.Dev
}

// hostTrimGuestSlots removes idle slots of the kran-slots volume (in the
// guest) until the guest has want more free, through the reserve's own
// removal: none in use, none used within slotReclaimMinIdle, least
// recently used first, at most slotReclaimMax.
func (m *manager) hostTrimGuestSlots(ctx context.Context, want int64) (int, int64) {
	if !m.useVolume() {
		return 0, 0
	}
	dk, _ := m.docker()
	if dk == nil {
		return 0, 0
	}
	return m.trimIdleSlotsFor(ctx, locVolume, func() (int64, error) {
		free, total, err := m.volumeDiskSpace(ctx, dk)
		if err == nil {
			m.setDockerDisk(free, total)
		}
		return free, err
	}, want)
}

// trimIdleSlotsFor removes idle slots at loc until the disk there (space)
// gained want. Without a reading of that disk it removes nothing: it
// could not tell when to stop.
func (m *manager) trimIdleSlotsFor(ctx context.Context, loc slotLoc, space func() (int64, error), want int64) (int, int64) {
	start, err := space()
	if err != nil {
		m.logf("disk: the VM's disk is not read (%v); its idle workspaces stay", err)
		return 0, 0
	}
	free, n := start, 0
	for i := 0; i < slotReclaimMax && free-start < want && ctx.Err() == nil; i++ {
		s := m.pool.evictLRUSkipping(loc, m.pool.now().Add(-slotReclaimMinIdle), m.slotStuck)
		if s == nil {
			break
		}
		m.logf("disk: removing idle slot %s/%d (last used %s) in the Linux VM: the host under its disk is short", short(s.repo), s.index, m.slotLastUsed(s).Format(time.DateTime))
		if err := m.removeSlot(ctx, s); err != nil {
			m.giveBackSlot(ctx, s, err)
			if !slotOwnedError(err) {
				m.logf("disk: removing slot %s/%d: %v", short(s.repo), s.index, err)
				break
			}
			m.markStuck(s, err)
			continue
		}
		m.clearStuck(s)
		n++
		if f, err := space(); err == nil {
			free = f
		} else {
			break
		}
	}
	return n, max(0, free-start)
}

// hostTrimJobDirs removes the job dirs of finished jobs (their output spool
// with them) that ended more than hostTrimMinAge ago, oldest first, until
// want bytes are freed: before their 7-day retention. A job dir without
// a status, or whose supervisor lives, stays.
func (m *manager) hostTrimJobDirs(want int64) (int, int64) {
	ents, err := os.ReadDir(m.l.jobsDir())
	if err != nil {
		return 0, 0
	}
	cut := m.now().Add(-hostTrimMinAge)
	type cand struct {
		id    string
		ended time.Time
	}
	var cands []cand
	for _, e := range ents {
		if !e.IsDir() || validJobID(e.Name()) != nil {
			continue
		}
		dir := m.l.job(e.Name())
		if _, err := os.Stat(filepath.Join(dir, fileSpec)); err != nil {
			continue
		}
		fi, err := os.Stat(filepath.Join(dir, fileStatus))
		if err != nil || !fi.ModTime().Before(cut) {
			continue
		}
		cands = append(cands, cand{e.Name(), fi.ModTime()})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].ended.Before(cands[j].ended) })
	var freed int64
	n := 0
	for _, c := range cands {
		if freed >= want {
			break
		}
		dir := m.l.job(c.id)
		if supervisorAlive(dir) {
			continue
		}
		m.jobsMu.Lock()
		js := m.jobs[c.id]
		m.jobsMu.Unlock()
		if js != nil {
			js.mu.Lock()
			done := js.isDone()
			js.mu.Unlock()
			if !done {
				continue
			}
		}
		size := dirSize(dir)
		var spec superSpec
		if readJSON(filepath.Join(dir, fileSpec), &spec) == nil && spec.CtlPath != "" && !strings.HasPrefix(spec.CtlPath, dir) {
			os.Remove(spec.CtlPath)
		}
		if err := os.RemoveAll(dir); err != nil {
			m.logf("disk: removing job dir %s: %v", c.id, err)
			continue
		}
		m.jobsMu.Lock()
		delete(m.jobs, c.id)
		m.jobsMu.Unlock()
		freed += size
		n++
	}
	return n, freed
}

// dirSize is the bytes the regular files under dir hold on the disk.
func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok {
				n += int64(st.Blocks) * 512
			} else {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// dockerRootRe is a docker root dir kran passes to a shell in the guest:
// an absolute path of plain characters only.
var dockerRootRe = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// fstrimGuest runs fstrim in the VM on the filesystem holding Docker's root
// dir, through the lima instance's own limactl and sudo -n, live: the VM
// keeps running, cwd is /, no --all (it never walks /Users). It says what
// it did, or why it was left out, in one sentence.
func (m *manager) fstrimGuest(ctx context.Context, inst string) string {
	if inst == "" {
		return "fstrim left out: the VM is not a lima instance, so kran has no privileged way into it"
	}
	limactl := m.limaAgentPath(inst)
	if limactl == "" {
		return "fstrim left out: the lima host agent of " + filepath.Base(inst) + " does not run, so kran has no limactl for it"
	}
	ictx, cancel := context.WithTimeout(ctx, 15*time.Second)
	root, err := m.dockerRootDir(ictx)
	cancel()
	if err != nil {
		return "fstrim left out: Docker's root dir in the VM is not known (" + oneLine(err.Error()) + ")"
	}
	if !dockerRootRe.MatchString(root) || strings.HasPrefix(root, "/Users") {
		return fmt.Sprintf("fstrim left out: Docker's root dir in the VM is not a plain path (%q)", root)
	}
	run := m.tun.fstrimRun
	if run == nil {
		run = runLimaFstrim
	}
	before := int64(-1)
	if h := m.vmHostDisk(); h != nil {
		if f, err := m.hostFreeOf(h.Files[0]); err == nil {
			before = f
		}
	}
	fctx, fcancel := context.WithTimeout(ctx, hostFstrimTimeout)
	res, err := run(fctx, limactl, filepath.Dir(inst), filepath.Base(inst), root)
	fcancel()
	line := oneLine(res)
	if err != nil {
		if strings.Contains(res, "password is required") || strings.Contains(res, "a terminal is required") {
			return "fstrim left out: sudo in the VM asks for a password"
		}
		if line == "" {
			line = oneLine(err.Error())
		}
		return "fstrim failed: " + line
	}
	s := "fstrim ran in the VM: " + line
	if h := m.vmHostDisk(); h != nil && before >= 0 {
		if f, err := m.hostFreeOf(h.Files[0]); err == nil {
			s += fmt.Sprintf(" (host free %s before, %s after)", fmtGiB(before), fmtGiB(f))
		}
	}
	return s
}

// dockerRootDir is Docker's root dir in the VM (`docker info`).
func (m *manager) dockerRootDir(ctx context.Context) (string, error) {
	if f := m.tun.dockerRoot; f != nil {
		return f(ctx)
	}
	dk, why := m.docker()
	if dk == nil {
		return "", errors.New("Docker is not reachable: " + why)
	}
	out, err := dk.run(ctx, nil, "info", "--format", "{{.DockerRootDir}}")
	return strings.TrimSpace(string(out)), err
}

// runLimaFstrim is `limactl shell --workdir / <name> sudo -n fstrim -v
// <root>` with the instance's LIMA_HOME, run from /.
func runLimaFstrim(ctx context.Context, limactl, limaHome, name, root string) (string, error) {
	cmd := exec.CommandContext(ctx, limactl, "shell", "--workdir", "/", name, "sudo", "-n", "fstrim", "-v", root)
	cmd.Dir = "/"
	cmd.Env = append(os.Environ(), "LIMA_HOME="+limaHome)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// limaAgentPath is the binary of the instance's running host agent
// (ha.pid): the limactl that runs the VM, "" when none runs.
func (m *manager) limaAgentPath(inst string) string {
	b, err := os.ReadFile(filepath.Join(inst, "ha.pid"))
	if err != nil {
		return ""
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return ""
	}
	look := m.tun.procPath
	if look == nil {
		look = procCommPath
	}
	p := look(pid)
	if !filepath.IsAbs(p) || filepath.Base(p) != "limactl" {
		return ""
	}
	return p
}

// procCommPath is the executable path of pid as ps reports it (macOS: the
// full path in comm).
func procCommPath(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/bin/ps", "-o", "comm=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func oneLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// trimOlder deletes blobs last used before cut, least recently used first,
// until want bytes are freed (the host under a VM's disk is short): before
// the blob cap asks for it.
func (b *blobStore) trimOlder(want int64, cut time.Time) (int, int64) {
	if want <= 0 {
		return 0, 0
	}
	b.trimMu.Lock()
	defer b.trimMu.Unlock()
	blobs, total := b.list()
	sort.Slice(blobs, func(i, j int) bool { return blobs[i].mtime.Before(blobs[j].mtime) })
	var freed int64
	n := 0
	for _, bl := range blobs {
		if freed >= want || !bl.mtime.Before(cut) {
			break
		}
		if err := os.Remove(bl.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		freed += bl.size
		n++
	}
	b.total.Store(total - freed)
	return n, freed
}
