//go:build !linux

package execenv

// No O_PATH and no AT_EMPTY_PATH here: the repair walk is not run (the helper
// that runs it is a Linux binary in a Linux container), and says so.
const (
	ownerWalkSupported = false
	oPath              = 0
	atEmptyPath        = 0
)
