//go:build !linux

package execenv

import (
	"fmt"
	"os"
)

// TmpfsWatch is only served on Linux: the job container's kernel.
func TmpfsWatch(args []string) int {
	fmt.Fprintln(os.Stderr, "kran: internal tmpfswatch needs Linux")
	return 2
}
