package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// A command that fails because a disk it writes to ran full looks like any
// other failure (exit 1, often with the error cut off by `| tail`). The
// supervisor marks such failures (proto.Exit.DiskShort, a reason starting
// "disk short:") so callers can rerun them instead of counting a red test.

// diskShortFree: a disk with less free than this when a failed job ended
// counts as full (kran refuses to start jobs below its 10 GiB floor, so
// the job or its neighbours filled it while it ran).
const diskShortFree = 1 << 30

var enospcMarks = [][]byte{[]byte("No space left on device"), []byte("no space left on device"), []byte("ENOSPC")}

// enospcScan looks for an ENOSPC message in one output stream, also across
// chunk boundaries.
type enospcScan struct{ tail []byte }

func (e *enospcScan) see(b []byte) bool {
	_, found := e.lines(b)
	return found
}

// enospcKeep is how much of the stream's end the scan keeps: a mark split
// across chunks, and the path that came before it on its line.
const enospcKeep = 512

// lines returns the lines that carry a mark that ended in b (found tells if
// there was one).
func (e *enospcScan) lines(b []byte) (lines []string, found bool) {
	old := len(e.tail)
	buf := append(e.tail, b...)
	for _, m := range enospcMarks {
		for from := 0; ; {
			i := bytes.Index(buf[from:], m)
			if i < 0 {
				break
			}
			i += from
			from = i + 1
			if i+len(m) <= old {
				continue // seen with the last chunk
			}
			found = true
			start := bytes.LastIndexByte(buf[:i], '\n') + 1
			end := bytes.IndexByte(buf[i:], '\n')
			if end < 0 {
				end = len(buf)
			} else {
				end += i
			}
			lines = append(lines, string(buf[start:end]))
		}
	}
	if len(buf) > enospcKeep {
		buf = buf[len(buf)-enospcKeep:]
	}
	e.tail = append(e.tail[:0], buf...)
	return lines, found
}

// diskShortInodes: a disk with fewer free inodes than this when a failed
// job ended is out of them (ENOSPC with bytes to spare).
const diskShortInodes = 1024

// diskReading is what the node measured on one disk a job writes to.
type diskReading struct {
	what        string // "the disk" or "the Docker disk"
	free, total int64
	inodes      int64 // free inodes
	inodesKnown bool  // false where the file system has no fixed count
}

// short says whether the reading is below the line a text mark needs: the
// floor kran keeps for accepting jobs (proto.DiskFloor of the disk's size;
// diskShortFree when the size is unknown), or no inodes left.
func (r diskReading) short() bool {
	floor := int64(diskShortFree)
	if r.total > 0 {
		floor = proto.DiskFloor(r.total)
	}
	return r.free < floor || (r.inodesKnown && r.inodes < diskShortInodes)
}

func (r diskReading) describe(node string) string {
	d := fmt.Sprintf("%s on %s had %s free", r.what, node, fmtGiB(r.free))
	if r.inodesKnown && r.inodes < diskShortInodes {
		d += fmt.Sprintf(" and %d inodes free", r.inodes)
	}
	return d
}

// readDisk is the seam for the node's disk reading (tests replace it).
var readDisk = func(path string) (diskReading, error) {
	free, total, err := diskSpace(path)
	if err != nil {
		return diskReading{}, err
	}
	r := diskReading{what: "the disk", free: free, total: total}
	if n, f, err := diskInodes(path); err == nil && n > 0 {
		r.inodes, r.inodesKnown = f, true
	}
	return r, nil
}

// diskProbeTimeout bounds the Docker disk reading.
const diskProbeTimeout = 10 * time.Second

// readDisks measures the disks the job writes to; unread names each one that
// could not be read (an error or a timeout).
func (s *supervisor) readDisks() (rs []diskReading, unread []string) {
	for _, p := range s.spec.DiskPaths {
		if r, err := readDisk(p); err == nil {
			rs = append(rs, r)
		} else {
			unread = append(unread, "the disk holding "+p)
		}
	}
	if len(s.spec.DiskExec) > 0 {
		if r, err := s.readDockerDisk(); err == nil {
			rs = append(rs, r)
		} else {
			unread = append(unread, "the Docker disk")
		}
	}
	return rs, unread
}

// readDockerDisk asks the sync helper for the Docker disk (volume layout).
func (s *supervisor) readDockerDisk() (diskReading, error) {
	if s.spec.Docker == nil {
		return diskReading{}, errors.New("no docker CLI")
	}
	ctx, cancel := context.WithTimeout(context.Background(), diskProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.spec.Docker.CLI, s.spec.DiskExec...)
	cmd.Env = s.spec.Docker.Env
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return diskReading{}, err
	}
	free, total, err := parseDF(string(out))
	if err != nil {
		return diskReading{}, err
	}
	return diskReading{what: "the Docker disk", free: free, total: total}, nil
}

// diskLook is one reading of the job's disks and when it was taken; rs and
// unread are set once done is closed.
type diskLook struct {
	when   string
	done   chan struct{}
	rs     []diskReading
	unread []string
}

func (s *supervisor) lookAtDisks(when string) *diskLook {
	l := &diskLook{when: when, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		l.rs, l.unread = s.readDisks()
	}()
	return l
}

// A job gives its space back as it ends: its cleanup removes its temp files,
// and a container's /tmp goes with the container. A reading at the end alone
// would call a disk the job filled roomy, so the supervisor also reads the
// disks while the files may still be there: when the output first says a disk
// was full, and before it removes the container of a failed job.

// lookAtMark starts the reading for the first ENOSPC message of a step, off
// the output pump's goroutine.
func (s *supervisor) lookAtMark() {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	if s.atMark == nil {
		s.atMark = s.lookAtDisks("when its output first said so")
	}
}

// lookBeforeRemove reads the disks and returns when the reading is done: the
// container goes next. It does not wait for the output's mark, which the pump
// may not have reached yet.
func (s *supervisor) lookBeforeRemove() {
	l := s.lookAtDisks("before its container was removed")
	<-l.done
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	s.atRemove = l
}

// forgetDiskLooks drops the readings of the step before: what the setup's
// disks looked like says nothing about how the command failed.
func (s *supervisor) forgetDiskLooks() {
	s.diskMu.Lock()
	defer s.diskMu.Unlock()
	s.atMark, s.atRemove = nil, nil
}

// earlyDiskLooks returns the step's readings from before its end, each one
// finished.
func (s *supervisor) earlyDiskLooks() (ls []*diskLook) {
	s.diskMu.Lock()
	for _, l := range []*diskLook{s.atMark, s.atRemove} {
		if l != nil {
			ls = append(ls, l)
		}
	}
	s.diskMu.Unlock()
	for _, l := range ls {
		<-l.done
	}
	return ls
}

// diskShortReason says what a failed job's disks tell. short is true only
// with a ground: a text mark ("no space left on device") on a disk that was
// read with room never says "rerun it", because tests inject it on purpose and
// programs print it for a file they handled. With the mark, the disk counts as
// short when any reading (at the mark, before the container's removal, at the
// end) found a disk the job writes to under kran's floor (or out of inodes),
// or any of its disks could not be read; without it, when less than
// diskShortFree was left at the end. A mark with every disk read with room is
// a note (short false, reason non-empty); no mark and room is "".
func (s *supervisor) diskShortReason() (reason string, short bool) {
	end := s.lookAtDisks("when it ended")
	<-end.done
	if !s.enospc.Load() {
		for _, r := range end.rs {
			if r.free < diskShortFree {
				return fmt.Sprintf("disk short: %s when the job failed; rerun it", r.describe(s.spec.Node)), true
			}
		}
		return "", false
	}
	var (
		low, worst         *diskReading // the least free of all, and of the short ones
		lowWhen, worstWhen string
		unread             []string
	)
	for _, l := range append(s.earlyDiskLooks(), end) {
		for _, r := range l.rs {
			if low == nil || r.free < low.free {
				low, lowWhen = &r, l.when
			}
			if r.short() && (worst == nil || r.free < worst.free) {
				worst, worstWhen = &r, l.when
			}
		}
		for _, u := range l.unread {
			unread = append(unread, u+" "+l.when)
		}
	}
	const says = "the job's output says no space left on device"
	switch {
	case worst != nil:
		return fmt.Sprintf("disk short: %s and %s %s; rerun it", says, worst.describe(s.spec.Node), worstWhen), true
	case len(unread) > 0:
		return fmt.Sprintf("disk short: %s on %s, and the free space could not be read for %s; rerun it", says, s.spec.Node, strings.Join(unread, ", ")), true
	case low == nil:
		return fmt.Sprintf("disk short: %s on %s, and the free space there could not be read; rerun it", says, s.spec.Node), true
	}
	return fmt.Sprintf("the job's output mentions no space left on device; the least kran read was that %s %s (space freed before a reading is not seen)", low.describe(s.spec.Node), lowWhen), false
}
