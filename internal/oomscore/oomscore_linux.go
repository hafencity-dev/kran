package oomscore

import (
	"os"
	"strconv"
)

// Raise sets the oom_score_adj of a process kran has just started (and so
// of every process it starts later). Raising a score needs no privilege.
func Raise(pid, score int) error {
	return os.WriteFile("/proc/"+strconv.Itoa(pid)+"/oom_score_adj", []byte(strconv.Itoa(score)), 0)
}
