package workspace

import (
	"bytes"
	"os"
	"strconv"
)

// procActivity sums the CPU ticks and context switches of a process: it
// changes whenever the process ran or came back from a wait (each read it
// waited for on a slow disk), and stays when the process is stuck. false:
// the process cannot be read.
func procActivity(pid int) (uint64, bool) {
	dir := "/proc/" + strconv.Itoa(pid)
	status, err := os.ReadFile(dir + "/status")
	if err != nil {
		return 0, false
	}
	var sum uint64
	found := false
	for _, line := range bytes.Split(status, []byte{'\n'}) {
		key, value, ok := bytes.Cut(line, []byte{':'})
		if !ok || !bytes.HasSuffix(key, []byte("voluntary_ctxt_switches")) { // and nonvoluntary_
			continue
		}
		if n, err := strconv.ParseUint(string(bytes.TrimSpace(value)), 10, 64); err == nil {
			sum, found = sum+n, true
		}
	}
	// stat: "pid (name) state ppid …", utime and stime are the 14th and 15th
	// fields; the name may hold spaces, so count from its closing bracket.
	if stat, err := os.ReadFile(dir + "/stat"); err == nil {
		if i := bytes.LastIndexByte(stat, ')'); i >= 0 {
			if f := bytes.Fields(stat[i+1:]); len(f) > 12 {
				for _, v := range f[11:13] {
					if n, err := strconv.ParseUint(string(v), 10, 64); err == nil {
						sum += n
					}
				}
			}
		}
	}
	return sum, found
}
