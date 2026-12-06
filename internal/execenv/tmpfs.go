package execenv

import (
	"bufio"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// A container job's own tmpfs (SPEC §6.8): a RAM-backed directory at
// ctrTmpfs, mode 1777, exec allowed, made by the container runtime. Its
// pages count in the container's memory cap, so a job that fills it meets
// ENOSPC at the tmpfs's size, or the OOM killer if memory ran out first.
// kran exports KRAN_TMPFS; the repository decides whether TMPDIR is it.

// ctrTmpfs is the tmpfs's path in the job's container.
const ctrTmpfs = "/kran/tmp"

// tmpfsDefaultMax caps the default size, whatever the job's memory.
const tmpfsDefaultMax = 2 * gib

// tmpfsNearFull is the share (percent) of its size at which a tmpfs the job
// ran into ENOSPC on counts as full.
const tmpfsNearFull = 95

// ctrTmpfsSize is the tmpfs's size in bytes for a job that books memory
// bytes of memory (0 = not known): ask, if given, is the caller's size (0 =
// no tmpfs), else the lesser of tmpfsDefaultMax and a quarter of what the
// job books (the whole default where that is not known). The default rests
// on the booking and not on the memory cap, which is twice the estimate
// where the caller gave no --mem. A tmpfs is never below 4 MiB.
func ctrTmpfsSize(booked int64, ask *int64) int64 {
	if ask != nil {
		if *ask <= 0 {
			return 0
		}
		return max(*ask, 4<<20)
	}
	if booked <= 0 {
		return tmpfsDefaultMax
	}
	return max(min(tmpfsDefaultMax, booked/4), 4<<20)
}

// ctrTmpfsArg is docker's --tmpfs argument: exec (a build's scripts and
// test binaries run from it), no devices, no setuid, sticky and writable
// for every user.
func ctrTmpfsArg(size int64) string {
	return ctrTmpfs + ":rw,exec,nosuid,nodev,mode=1777,size=" + strconv.FormatInt(size, 10)
}

// tmpfsReading is what kran knows of a job's tmpfs.
type tmpfsReading struct {
	seen       bool
	used, size int64
	peak       int64
	at         time.Time
	// highAt: the last reading at or above tmpfsNearFull of the size. A
	// test that hits ENOSPC usually has its cleanup empty the tmpfs within
	// milliseconds, so the last reading says little: this mark stays.
	highAt time.Time
	// What the lines that carried an ENOSPC mark named: a path under the
	// tmpfs, another path, or none.
	sawTmpfs, sawOther, sawNoPath bool
	enospcAt                      time.Time
}

// tmpfsHighWindow is how long before the ENOSPC mark a reading at the cap
// still counts as the cause of it.
const tmpfsHighWindow = 10 * time.Second

// noteEnospc records the lines that carried an ENOSPC mark.
func (s *supervisor) noteEnospc(lines []string) {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	t := &s.tmpfs
	if t.enospcAt.IsZero() {
		t.enospcAt = time.Now()
	}
	for _, l := range lines {
		switch enospcLineKind(l) {
		case enospcTmpfs:
			t.sawTmpfs = true
		case enospcOther:
			t.sawOther = true
		default:
			t.sawNoPath = true
		}
	}
}

type enospcKind int

const (
	enospcNoPath enospcKind = iota
	enospcTmpfs
	enospcOther
)

// enospcLineKind says which file system an ENOSPC line names: Go, cp and tar
// print the path they wrote to.
func enospcLineKind(line string) enospcKind {
	if strings.Contains(line, ctrTmpfs+"/") || strings.Contains(line, ctrTmpfs+":") || strings.Contains(line, ctrTmpfs+"'") || strings.HasSuffix(strings.TrimSpace(line), ctrTmpfs) {
		return enospcTmpfs
	}
	for i := 0; i < len(line); i++ {
		// an absolute path: a slash that starts a word and is followed by one
		if line[i] == '/' && (i == 0 || strings.IndexByte(" \t'\"`(:=[", line[i-1]) >= 0) && i+1 < len(line) && line[i+1] != ' ' && line[i+1] != '/' {
			return enospcOther
		}
	}
	return enospcNoPath
}

// parseTmpfsLine reads one line of the watch: used and size in bytes.
func parseTmpfsLine(l string) (used, size int64, err error) {
	f := strings.Fields(l)
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("unexpected reading %q", l)
	}
	if used, err = strconv.ParseInt(f[0], 10, 64); err == nil {
		size, err = strconv.ParseInt(f[1], 10, 64)
	}
	if err != nil || used < 0 || size <= 0 {
		return 0, 0, fmt.Errorf("unexpected reading %q", l)
	}
	return used, size, nil
}

// How the watch behaves when its exec fails: it backs off from
// tmpfsRetryMin to tmpfsRetryMax, and gives up after tmpfsMaxFails failures
// that came tmpfsGiveUpAfter or more after it started (before that the
// container may simply not run yet). Variables for the tests.
var (
	tmpfsRetryMin    = 20 * time.Millisecond
	tmpfsRetryMax    = time.Second
	tmpfsGiveUpAfter = 5 * time.Second
	tmpfsMaxFails    = 20
)

// watchTmpfs follows how full the running container's tmpfs is until the
// step ends (stop closes): one `docker exec` of the kran binary in the
// image (`internal tmpfswatch`, no forks) prints the file system's counters
// when they change, and kran keeps the last reading, the peak and the last
// time it was at the cap. A reading taken when the job's output says ENOSPC
// would come too late: the container goes with the job's end.
func (s *supervisor) watchTmpfs(container string, stop <-chan struct{}) {
	d := s.spec.Docker
	if s.spec.Tmpfs <= 0 || d == nil || container == "" {
		return
	}
	s.tmpfsWG.Add(1)
	go func() {
		defer s.tmpfsWG.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		began := time.Now()
		delay, fails := tmpfsRetryMin, 0
		for ctx.Err() == nil {
			runStart := time.Now()
			got := s.tmpfsExecOnce(ctx, d, container)
			if got == 0 && time.Since(began) >= tmpfsGiveUpAfter {
				fails++
				if fails >= tmpfsMaxFails {
					s.logf("tmpfs: no reading after %d tries; kran stops watching it (a full tmpfs will be named only by the job's own output)", fails)
					return
				}
			}
			if got > 0 {
				fails = 0
			}
			if time.Since(runStart) > 5*time.Second {
				delay = tmpfsRetryMin // it ran for a while: not a failure loop
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(delay*2, tmpfsRetryMax)
		}
	}()
}

// tmpfsExecOnce runs the watch until its stream ends and returns how many
// readings it gave.
func (s *supervisor) tmpfsExecOnce(ctx context.Context, d *dockerStep, container string) int {
	cmd := exec.CommandContext(ctx, d.CLI, tmpfsExecArgs(d, container)...)
	cmd.Env = d.Env
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return 0
	}
	n := 0
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		used, size, err := parseTmpfsLine(sc.Text())
		if err != nil {
			continue
		}
		n++
		now := time.Now()
		s.statMu.Lock()
		t := &s.tmpfs
		t.seen, t.used, t.size, t.at = true, used, size, now
		t.peak = max(t.peak, used)
		if used*100 >= size*tmpfsNearFull {
			t.highAt = now
		}
		s.statMu.Unlock()
	}
	cmd.Wait()
	return n
}

// tmpfsSettle waits for the watch to end: it ends with the step.
func (s *supervisor) tmpfsSettle() {
	waitTimeout(&s.tmpfsWG, 3*time.Second)
}

// tmpfsPeak is the most the tmpfs held at any reading (0: none or unread).
func (s *supervisor) tmpfsPeak() int64 {
	s.tmpfsSettle()
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return s.tmpfs.peak
}

// tmpfsFullReason is the end reason of a job whose output says a disk was
// full and which filled its tmpfs; "" if not. Unlike a short disk, a rerun
// fails the same way. The evidence, in this order: a line with the ENOSPC
// mark that names a path under the tmpfs (the cause itself); else, unless
// every such line named another path, a reading at the cap shortly before
// the mark (cleanup may have emptied it again by the end).
func (s *supervisor) tmpfsFullReason() string {
	if s.spec.Tmpfs <= 0 || !s.enospc.Load() {
		return ""
	}
	s.tmpfsSettle()
	s.statMu.Lock()
	t := s.tmpfs
	s.statMu.Unlock()
	full := t.sawTmpfs
	if !full && !(t.sawOther && !t.sawNoPath) {
		full = !t.highAt.IsZero() && t.enospcAt.Sub(t.highAt) <= tmpfsHighWindow
	}
	if !full {
		return ""
	}
	return fmt.Sprintf("tmpfs full: KRAN_TMPFS hit its %s cap (its pages count in the job's memory); write less there, or raise --tmpfs (and --mem with it); rerunning it fails the same way", fmtGiB(s.spec.Tmpfs))
}

// tmpfsHeldNote says how much the tmpfs held at its last reading, for the
// reason of a job the OOM killer ended; "" if it was never read.
func (s *supervisor) tmpfsHeldNote() string {
	if s.spec.Tmpfs <= 0 {
		return ""
	}
	s.tmpfsSettle()
	s.statMu.Lock()
	t := s.tmpfs
	s.statMu.Unlock()
	if !t.seen {
		return ""
	}
	return fmt.Sprintf("; its tmpfs KRAN_TMPFS held %s of %s at the last reading (tmpfs pages count in the job's memory)", fmtGiB(t.used), fmtGiB(t.size))
}

// tmpfsExecArgs is the tmpfs watch's `docker exec`: as the job's user
// where the job's container must have no root process (ExecUser, SPEC
// §6.15); statfs needs no privilege.
func tmpfsExecArgs(d *dockerStep, container string) []string {
	a := []string{"exec"}
	if d.ExecUser != "" {
		a = append(a, "--user", d.ExecUser)
	}
	return append(a, container, ctrRunnerKran, "internal", "tmpfswatch", ctrTmpfs)
}
