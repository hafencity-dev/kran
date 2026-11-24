//go:build !(linux && (amd64 || arm64))

package execenv

// fsyncProbe exists only where the filter does (nofsync_test.go).
func fsyncProbe(mode string, args []string) int { return 2 }
