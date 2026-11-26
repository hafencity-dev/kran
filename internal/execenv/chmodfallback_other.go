//go:build !linux

package execenv

import "golang.org/x/sys/unix"

// chmodNoFollowFallback: macOS has fchmodat's AT_SYMLINK_NOFOLLOW, so the
// fallback is only reached for a file that cannot be opened; the name is
// checked and refused when it is a symlink.
func chmodNoFollowFallback(dirfd int, name string, mode uint32) error {
	var st unix.Stat_t
	if err := unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return unix.ELOOP
	}
	return unix.Fchmodat(dirfd, name, mode, 0)
}
