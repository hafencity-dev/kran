package execenv

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// chmodNoFollowFallback changes the mode of name below dirfd for a file the
// owner can neither read nor write on a kernel without fchmodat2: the file
// is opened O_PATH|O_NOFOLLOW (an fd, not a name, so nothing can be swapped
// in) and chmod'ed through /proc/self/fd. A symlink is refused.
func chmodNoFollowFallback(dirfd int, name string, mode uint32) error {
	fd, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return unix.ELOOP
	}
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), mode)
}
