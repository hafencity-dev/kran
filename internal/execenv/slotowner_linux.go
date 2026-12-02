package execenv

import "golang.org/x/sys/unix"

// The repair walk works by O_PATH descriptors and fchownat on them
// (slotowner.go). It runs where the slots are written as root: in a Linux
// container (the sync helper, the throwaway repair container).
const (
	ownerWalkSupported = true
	oPath              = unix.O_PATH
	atEmptyPath        = unix.AT_EMPTY_PATH
)
