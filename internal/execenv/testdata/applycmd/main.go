// Command applycmd is a minimal static stand-in for the Linux kran binary in
// container tests: it serves `internal apply`, `internal docker-proxy` and
// `internal cache-trim` and `internal nofsync` like the kran binary does.
package main

import (
	"fmt"
	"os"
	"syscall"

	"github.com/hafencity-dev/kran/internal/execenv"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "internal" {
		switch os.Args[2] {
		case "apply":
			os.Exit(execenv.Apply(os.Args[3:]))
		case "docker-proxy":
			os.Exit(execenv.DockerProxy(os.Args[3:]))
		case "cache-trim":
			os.Exit(execenv.CacheTrim(os.Args[3:]))
		case "nofsync":
			os.Exit(execenv.NoFsync(os.Args[3:]))
		case "tmpfswatch":
			os.Exit(execenv.TmpfsWatch(os.Args[3:]))
		}
	}
	// `fsyncprobe <path|pipe>`: one fsync, its errno on stdout (the nofsync
	// container tests: a /proc file answers EINVAL when the call reaches
	// the kernel, a pipe always does).
	if len(os.Args) == 3 && os.Args[1] == "fsyncprobe" {
		fd := -1
		if os.Args[2] == "pipe" {
			_, w, _ := os.Pipe()
			fd = int(w.Fd())
		} else if f, err := os.Open(os.Args[2]); err == nil {
			fd = int(f.Fd())
		} else {
			fmt.Println("open:", err)
			os.Exit(1)
		}
		if err := syscall.Fsync(fd); err != nil {
			fmt.Println(err)
		} else {
			fmt.Println("0")
		}
		os.Exit(0)
	}
	os.Exit(2)
}
