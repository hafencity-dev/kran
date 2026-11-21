package execenv

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// watchMemEvents calls read whenever the kernel changes dir/memory.events
// (cgroup v2 notifies the file when a counter changes), until stop is
// closed: an OOM kill is read as it happens, before the container that
// ended goes with its cgroup, whatever the sample pace on a loaded machine.
// done is closed when the watch has ended; nil (and false) for no watch (the
// caller's samples read it).
//
// The inotify descriptor is non-blocking and owned by an os.File, so Go's
// poller wakes the reader when stop closes it: a blocked read never
// outlives the watch, and a descriptor number reused after the close is
// never read (review, OOM round 2, F1).
func watchMemEvents(dir string, read func(), stop <-chan struct{}) (done <-chan struct{}, ok bool) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, false
	}
	if _, err := unix.InotifyAddWatch(fd, filepath.Join(dir, "memory.events"), unix.IN_MODIFY); err != nil {
		unix.Close(fd)
		return nil, false
	}
	ended := make(chan struct{})
	f := os.NewFile(uintptr(fd), "inotify:"+dir)
	go func() {
		<-stop
		f.Close() // the reader below returns from its Read
	}()
	go func() {
		defer close(ended)
		buf := make([]byte, 4096)
		for {
			if n, err := f.Read(buf); err != nil || n <= 0 {
				return
			}
			select {
			case <-stop:
				return
			default:
			}
			read()
		}
	}()
	return ended, true
}
