package execenv

import (
	"path"
	"strings"
)

// fsyncRules decides, per file, whether a job's fsync-family call really
// runs (SPEC §6.8, "fsync off"). A rule is a directory with a verdict: "+"
// (real: what outlives the job: the shared caches, the toolchains, the
// shared home) or "-" (answered with 0 and not done: the job's workspace).
// The longest directory that contains the file decides; on a tie "-" wins
// (a workspace that is the home itself is the job's); a file under no rule
// is the job's own (its /tmp, its container's layers: gone with it), so
// its calls are answered too.
type fsyncRules struct {
	real, fake []string
}

// parseFsyncRules reads the newline-separated rules of KRAN_INIT_NOFSYNC
// ("+/kran/cache", "-/work/proj"). Entries that are not an absolute path
// with a verdict are ignored; an ignored "-" costs only speed, an ignored
// "+" would fake a durable file, so a malformed entry makes ok false and
// the caller keeps fsync on.
func parseFsyncRules(s string) (r fsyncRules, ok bool) {
	ok = true
	for _, line := range strings.Split(s, "\n") {
		if line == "" {
			continue
		}
		if len(line) < 2 || !path.IsAbs(line[1:]) {
			ok = false
			continue
		}
		p := path.Clean(line[1:])
		switch line[0] {
		case '+':
			r.real = append(r.real, p)
		case '-':
			r.fake = append(r.fake, p)
		default:
			ok = false
		}
	}
	return r, ok
}

func under(p, dir string) bool {
	return p == dir || dir == "/" || strings.HasPrefix(p, dir+"/")
}

func longest(p string, dirs []string) int {
	n := -1
	for _, d := range dirs {
		if under(p, d) && len(d) > n {
			n = len(d)
		}
	}
	return n
}

// isReal reports whether the call on the file at p must run for real.
func (r fsyncRules) isReal(p string) bool {
	p = path.Clean(p)
	return longest(p, r.real) > longest(p, r.fake)
}
