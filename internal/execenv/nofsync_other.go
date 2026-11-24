//go:build !(linux && (amd64 || arm64))

package execenv

import (
	"fmt"
	"os"
)

// NoFsync is only served on Linux (amd64, arm64): the job container's
// kernel. Elsewhere it is never started.
func NoFsync(args []string) int {
	fmt.Fprintln(os.Stderr, "kran: internal nofsync needs Linux on amd64 or arm64")
	return 2
}
