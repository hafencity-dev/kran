package oomscore

import (
	"os"
	"strconv"
	"strings"
)

// Raise sets the oom_score_adj of a process kran has just started (and so
// of every process it starts later) to score, unless it already has more:
// a score is only ever raised, also where privilege would allow lowering it.
func Raise(pid, score int) error {
	p := "/proc/" + strconv.Itoa(pid) + "/oom_score_adj"
	if b, err := os.ReadFile(p); err == nil {
		if cur, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && cur >= score {
			return nil
		}
	}
	return os.WriteFile(p, []byte(strconv.Itoa(score)), 0)
}
