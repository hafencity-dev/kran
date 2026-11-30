package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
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

// readDisks measures the disks the job wrote to at its end; one that cannot
// be read is left out.
func (s *supervisor) readDisks() (rs []diskReading) {
	for _, p := range s.spec.DiskPaths {
		if r, err := readDisk(p); err == nil {
			rs = append(rs, r)
		}
	}
	if len(s.spec.DiskExec) > 0 && s.spec.Docker != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, s.spec.Docker.CLI, s.spec.DiskExec...)
		cmd.Env = s.spec.Docker.Env
		if out, err := cmd.Output(); err == nil {
			if free, total, err := parseDF(string(out)); err == nil {
				rs = append(rs, diskReading{what: "the Docker disk", free: free, total: total})
			}
		}
	}
	return rs
}

// diskShortReason says what a failed job's end tells about its disks. short
// is true only for a measured ground: a text mark ("no space left on
// device") alone never says "rerun it", because tests inject it on purpose
// and programs print it for a file they handled. With the mark, the disk
// counts as short when a disk the job writes to was under kran's floor (or
// out of inodes) at its end, or none could be read; without it, when less
// than diskShortFree was left. A mark on a disk with room is a note (short
// false, reason non-empty); no mark and room is "".
func (s *supervisor) diskShortReason() (reason string, short bool) {
	rs := s.readDisks()
	if !s.enospc.Load() {
		for _, r := range rs {
			if r.free < diskShortFree {
				return fmt.Sprintf("disk short: %s when the job failed; rerun it", r.describe(s.spec.Node)), true
			}
		}
		return "", false
	}
	for _, r := range rs {
		if r.short() {
			return fmt.Sprintf("disk short: the job's output says no space left on device and %s when it ended; rerun it", r.describe(s.spec.Node)), true
		}
	}
	if len(rs) == 0 {
		return fmt.Sprintf("disk short: the job's output says no space left on device on %s, and the free space there could not be read; rerun it", s.spec.Node), true
	}
	low := rs[0]
	for _, r := range rs[1:] {
		if r.free < low.free {
			low = r
		}
	}
	return fmt.Sprintf("the job's output mentions no space left on device; %s at its end: not a disk-short eviction", low.describe(s.spec.Node)), false
}
