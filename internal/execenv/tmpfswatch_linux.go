//go:build linux

package execenv

import (
	"bufio"
	"fmt"
	"os"
	"syscall"
	"time"
)

// tmpfsWatchEvery is how often TmpfsWatch reads the counters (40 Hz: a
// statfs call, no fork, no file).
const tmpfsWatchEvery = 25 * time.Millisecond

// tmpfsWatchBeat is how often it repeats an unchanged reading.
const tmpfsWatchBeat = 500 * time.Millisecond

// TmpfsWatch implements `kran internal tmpfswatch <path>`: it runs inside a
// job container (docker exec, started by the supervisor) and prints "used
// size" in bytes for the file system at path whenever it changes, and every
// tmpfsWatchBeat otherwise, until its output is closed. It ends with the
// container.
func TmpfsWatch(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: kran internal tmpfswatch <path>")
		return 2
	}
	out := bufio.NewWriter(os.Stdout)
	var last [2]int64
	var lastAt time.Time
	for {
		var st syscall.Statfs_t
		if err := syscall.Statfs(args[0], &st); err != nil {
			fmt.Fprintln(os.Stderr, "kran: tmpfswatch:", err)
			return 1
		}
		bs := int64(st.Bsize)
		cur := [2]int64{(int64(st.Blocks) - int64(st.Bfree)) * bs, int64(st.Blocks) * bs}
		if now := time.Now(); cur != last || now.Sub(lastAt) >= tmpfsWatchBeat {
			if _, err := fmt.Fprintf(out, "%d %d\n", cur[0], cur[1]); err != nil || out.Flush() != nil {
				return 0
			}
			last, lastAt = cur, now
		}
		time.Sleep(tmpfsWatchEvery)
	}
}
