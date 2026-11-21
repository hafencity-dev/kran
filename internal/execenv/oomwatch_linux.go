package execenv

import (
	"path/filepath"

	"golang.org/x/sys/unix"
)

// watchMemEvents calls read whenever the kernel changes dir/memory.events
// (cgroup v2 notifies the file when a counter changes), until stop is
// closed: an OOM kill is read as it happens, before the container that
// ended goes with its cgroup, whatever the sample pace on a loaded machine.
// false: no watch (the caller's samples read it).
func watchMemEvents(dir string, read func(), stop <-chan struct{}) bool {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC)
	if err != nil {
		return false
	}
	if _, err := unix.InotifyAddWatch(fd, filepath.Join(dir, "memory.events"), unix.IN_MODIFY); err != nil {
		unix.Close(fd)
		return false
	}
	go func() {
		<-stop
		unix.Close(fd) // ends the blocking read below
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			if n, err := unix.Read(fd, buf); err != nil || n <= 0 {
				return
			}
			read()
		}
	}()
	return true
}
