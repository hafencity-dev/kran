package execenv

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Why the kernel's OOM killer ended a job, from the counters of the job's
// own cgroup (memory.events, cgroup v2; SPEC §6.8): "oom" counts the times
// the cgroup's own limit was hit, "oom_kill" every process of it an OOM
// killer ended, a wider one (the machine's, its VM's, kran.slice's)
// included. A kill without a hit of the job's own limit is a wider OOM.
// Without the counters (a container in a Mac's VM, a cgroup kran cannot
// read) the end keeps the wording and the exit it had before: no guess
// starts a job again.
type oomWhy int

const (
	oomUnknown  oomWhy = iota // no reading
	oomOwnLimit               // the job's own cap
	oomWider                  // a wider OOM: the machine or its VM ran out
)

type memEvents struct {
	ok        bool // the file was read
	oom, kill int64
}

// readMemEvents reads dir/memory.events.
func readMemEvents(dir string) memEvents {
	b, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return memEvents{}
	}
	ev := memEvents{ok: true}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		switch k {
		case "oom":
			ev.oom = n
		case "oom_kill", "oom_group_kill":
			ev.kill += n
		}
	}
	return ev
}

// oomWhyOf compares the counters before the step and the last read.
func oomWhyOf(before, after memEvents) oomWhy {
	switch {
	case !before.ok || !after.ok:
		return oomUnknown
	case after.oom > before.oom:
		return oomOwnLimit
	case after.kill > before.kill:
		return oomWider
	}
	return oomUnknown
}

// containerCgroupDir is a container's cgroup on this machine's kernel (a
// Linux host's Docker): systemd's driver, then cgroupfs's; "" when
// neither exists (a Mac's VM, another layout).
func containerCgroupDir(root, id string) string {
	if id == "" {
		return ""
	}
	for _, rel := range []string{"system.slice/docker-" + id + ".scope", "docker/" + id} {
		d := filepath.Join(root, rel)
		if _, err := os.Stat(filepath.Join(d, "memory.events")); err == nil {
			return d
		}
	}
	return ""
}

// largestInSlice reports whether scope uses the most memory of the jobs in
// its slice (its siblings: kran.slice's other job and local scopes), by
// memory.current read now; false when it cannot tell.
func largestInSlice(scope string) bool {
	own, err := readInt64(filepath.Join(scope, "memory.current"))
	if err != nil || own <= 0 {
		return false
	}
	slice := filepath.Dir(scope)
	ents, err := os.ReadDir(slice)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		p := filepath.Join(slice, e.Name())
		if p == scope {
			continue
		}
		if m, err := readInt64(filepath.Join(p, "memory.current")); err == nil && m > own {
			return false
		}
	}
	return true
}

func readInt64(p string) (int64, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}
