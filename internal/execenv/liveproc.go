package execenv

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The live pass's cutoff by process (SPEC §6.2, "while jobs run"). A Go
// command keeps the paths of its build cache hits for its whole run (a
// later compile or link step opens them), and a tool built on
// go/packages reads the export files `go list -export` named, after that
// child ended. So a GOCACHE entry may go only if no process that may hold
// such a path was running when the entry was last used. The daemon reads
// every running process of every container that mounts the cache volume
// (or a directory in it: a sibling a job started with a bind into its
// home), and the oldest one's age bounds the cutoff; a job that runs for
// hours no longer holds the whole cache back once its long Go commands
// ended. A process that starts after the read looks entries up afresh
// (a deleted one is a cache miss: Go builds it again).
//
// Not counted: the programs below, which never read a cache entry by a
// path an earlier command handed them (shells run commands and wait;
// init, sleep and kran's own helpers hold no cache path). make and xargs
// count: make keeps `$(shell go list -export …)` output in variables and
// xargs hands paths it read to later children. The rule's assumptions: a
// shell script that stored a GOCACHE path from `go list -export` and
// reads it itself much later, and a path kept in a file and read later by
// a new process, are not seen. Every other program counts, whatever it is
// (an unknown one keeps the cutoff where it started, as before).
//
// When any part of the read fails (the API, a container's process list,
// an unexpected shape, a container whose processes are younger than the
// container by more than the clock margin), the pass falls back to the
// cutoff by the oldest running job's start (liveCutoff).
var cacheNonReaders = map[string]bool{
	"docker-init": true, "tini": true, "init": true, "kran": true, "sleep": true,
	"bash": true, "sh": true, "dash": true, "ash": true, "zsh": true, "ksh": true, "mksh": true,
	"timeout": true, "env": true, "nice": true, "ionice": true, "setsid": true, "flock": true,
	"nohup": true, "stdbuf": true, "tee": true,
}

// cacheContainer is what the list of running containers says of one.
type cacheContainer struct {
	ID      string   `json:"Id"`
	Names   []string `json:"Names"`
	Created int64    `json:"Created"` // unix seconds on the Docker host's clock
	Mounts  []struct {
		Type   string `json:"Type"`
		Name   string `json:"Name"`
		Source string `json:"Source"`
	} `json:"Mounts"`
}

// mountsCache: c mounts the cache volume, or a directory in it (by its
// mountpoint on the Docker host).
func (c cacheContainer) mountsCache(volume, mountpoint string) bool {
	for _, mt := range c.Mounts {
		if mt.Type == "volume" && mt.Name == volume {
			return true
		}
		if mountpoint != "" && (mt.Source == mountpoint || strings.HasPrefix(mt.Source, strings.TrimSuffix(mountpoint, "/")+"/")) {
			return true
		}
	}
	return false
}

// containerTop is the body of GET /containers/{id}/top.
type containerTop struct {
	Titles    []string   `json:"Titles"`
	Processes [][]string `json:"Processes"`
}

// topPSArgs: Docker needs the PID column; etimes is the age in seconds.
const topPSArgs = "-eo pid,etimes,comm"

// oldestReader is the age (seconds) of the oldest process in t that may
// hold a cache path (0: none), and of the oldest process at all (the
// container's init); an error when t is not the shape asked for.
func oldestReader(t containerTop) (reader, oldest int64, err error) {
	if len(t.Titles) != 3 || !strings.EqualFold(t.Titles[0], "PID") {
		return 0, 0, fmt.Errorf("unexpected process list titles %q", t.Titles)
	}
	for _, p := range t.Processes {
		if len(p) != 3 {
			return 0, 0, fmt.Errorf("unexpected process line %q", p)
		}
		age, err := strconv.ParseInt(strings.TrimSpace(p[1]), 10, 64)
		if err != nil || age < 0 {
			return 0, 0, fmt.Errorf("unexpected process age %q", p[1])
		}
		oldest = max(oldest, age)
		if cacheNonReaders[strings.TrimSpace(p[2])] {
			continue
		}
		reader = max(reader, age)
	}
	return reader, oldest, nil
}

// A process's age (ps etimes) runs on the kernel's monotonic clock, the
// file times on the wall clock. In a Mac's Docker VM the monotonic clock
// stops while the Mac sleeps and the wall clock jumps forward on wake, so
// after a sleep every age reads too young by the sleep: a go command that
// looked an entry up before the sleep would look as if it started after
// it, and the entry could go. So each counted container's oldest process
// (its init, which starts with it) is held against the container's
// creation on the Docker host's wall clock: when the container is older by
// more than cacheSlipMax (a sleep, or a container that was restarted),
// the read fails and the cutoff by the oldest job's start applies. Both
// times come from the Docker host (its /info SystemTime and the
// container's Created), so no other machine's clock enters it.
func clockSlipped(now, created, oldestAny int64) bool {
	return now-created-oldestAny > int64(cacheSlipMax/time.Second)
}

// cacheSlipMax is the slip a read lets pass: clearly less than the
// cutoff's 5-minute margin beyond Go's hour (so a slip it lets pass still
// leaves 4 minutes against the rounding of the +1 s, of etimes and of
// Created to seconds), and more than a container's gap from its creation
// to its init's start (under a second for docker run; a compose project
// or a loaded VM takes seconds; a longer gap fails the read, which only
// costs the pass its reach, never an entry).
const cacheSlipMax = 60 * time.Second

// apiGetter is dockerAPI.get (a test gives a fake).
type apiGetter func(ctx context.Context, path string, v any) error

// cacheReaderAge reads the age of the oldest process that may hold a path
// into the cache volume, over all running containers that mount it except
// skip (the trim itself). ok is false when anything could not be read.
func cacheReaderAge(ctx context.Context, get apiGetter, volume, skip string) (age int64, ok bool) {
	var vol struct{ Mountpoint string }
	if err := get(ctx, "/volumes/"+url.PathEscape(volume), &vol); err != nil {
		return 0, false
	}
	var info struct{ SystemTime time.Time }
	if err := get(ctx, "/info", &info); err != nil || info.SystemTime.IsZero() {
		return 0, false
	}
	now := info.SystemTime.Unix()
	var list []cacheContainer
	if err := get(ctx, "/containers/json", &list); err != nil {
		return 0, false
	}
	for _, c := range list {
		if !c.mountsCache(volume, vol.Mountpoint) || c.named(skip) {
			continue
		}
		var t containerTop
		if err := get(ctx, "/containers/"+url.PathEscape(c.ID)+"/top?ps_args="+url.QueryEscape(topPSArgs), &t); err != nil {
			return 0, false
		}
		a, first, err := oldestReader(t)
		if err != nil || c.Created <= 0 || clockSlipped(now, c.Created, first) {
			return 0, false
		}
		age = max(age, a)
	}
	return age, true
}

func (c cacheContainer) named(name string) bool {
	for _, n := range c.Names {
		if strings.TrimPrefix(n, "/") == name {
			return true
		}
	}
	return false
}
