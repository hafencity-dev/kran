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

// ctrTmpfsSize is the tmpfs's size in bytes for a job with memory cap
// memMax (0 = none): ask, if given, is the caller's size (0 = no tmpfs),
// else the lesser of tmpfsDefaultMax and a quarter of the cap (the whole
// default where the job has no cap). A tmpfs is never below 4 MiB.
func ctrTmpfsSize(memMax int64, ask *int64) int64 {
	if ask != nil {
		if *ask <= 0 {
			return 0
		}
		return max(*ask, 4<<20)
	}
	if memMax <= 0 {
		return tmpfsDefaultMax
	}
	return max(min(tmpfsDefaultMax, memMax/4), 4<<20)
}

// ctrTmpfsArg is docker's --tmpfs argument: exec (a build's scripts and
// test binaries run from it), no devices, no setuid, sticky and writable
// for every user.
func ctrTmpfsArg(size int64) string {
	return ctrTmpfs + ":rw,exec,nosuid,nodev,mode=1777,size=" + strconv.FormatInt(size, 10)
}

// tmpfsReading is what kran last read of a job's tmpfs.
type tmpfsReading struct {
	seen       bool
	used, size int64
	peak       int64
	at         time.Time
}

// parseTmpfsStat reads `stat -f -c '%S %b %f'`: block size, blocks, free.
func parseTmpfsStat(out string) (used, size int64, err error) {
	f := strings.Fields(out)
	if len(f) != 3 {
		return 0, 0, fmt.Errorf("unexpected stat output %q", out)
	}
	var n [3]int64
	for i := range n {
		if n[i], err = strconv.ParseInt(f[i], 10, 64); err != nil || n[i] < 0 {
			return 0, 0, fmt.Errorf("unexpected stat output %q", out)
		}
	}
	return (n[1] - n[2]) * n[0], n[1] * n[0], nil
}

// tmpfsEvery is how often the watch inside the container reads the tmpfs.
const tmpfsEvery = "0.1"

// watchTmpfs follows how full the running container's tmpfs is until the
// step ends (stop closes): one long `docker exec` prints the file
// system's counters every tmpfsEvery seconds and kran keeps the last
// reading and the peak. A reading taken when the job's output says ENOSPC
// would come too late: the container goes with the job's end, and its files
// with it, while a stream has the last reading from a moment before.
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
		go func() { <-stop; cancel() }()
		script := `while stat -f -c '%S %b %f' ` + ctrTmpfs + `; do sleep ` + tmpfsEvery + `; done`
		// The container may not run yet (docker run was just started): try
		// again until it does or the step ends.
		for ctx.Err() == nil {
			cmd := exec.CommandContext(ctx, d.CLI, "exec", container, "sh", "-c", script)
			cmd.Env = d.Env
			out, err := cmd.StdoutPipe()
			if err != nil || cmd.Start() != nil {
				return
			}
			sc := bufio.NewScanner(out)
			got := false
			for sc.Scan() {
				if used, size, err := parseTmpfsStat(sc.Text()); err == nil {
					got = true
					s.statMu.Lock()
					t := &s.tmpfs
					t.seen, t.used, t.size, t.at = true, used, size, time.Now()
					t.peak = max(t.peak, used)
					s.statMu.Unlock()
				}
			}
			cmd.Wait()
			if got {
				return // it ran and ended: the container is going
			}
			select {
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()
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
// full and whose tmpfs, at the latest reading, was at its cap; "" if not.
// Unlike a short disk, a rerun fails the same way.
func (s *supervisor) tmpfsFullReason() string {
	if s.spec.Tmpfs <= 0 || !s.enospc.Load() {
		return ""
	}
	s.tmpfsSettle()
	s.statMu.Lock()
	t := s.tmpfs
	s.statMu.Unlock()
	if !t.seen || t.size <= 0 || t.used*100 < t.size*tmpfsNearFull {
		return ""
	}
	return fmt.Sprintf("tmpfs full: KRAN_TMPFS hit its %s cap (its pages count in the job's memory); write less there, or give the job more with --tmpfs; rerunning it fails the same way", fmtGiB(t.size))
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
