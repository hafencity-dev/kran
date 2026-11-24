package doctor

import (
	"context"

	"github.com/hafencity-dev/kran/internal/proto"
)

// checkFsyncOff lists the nodes whose container jobs run with fsync off
// (runtime.container.fsync = "off", SPEC §6.8): a red that depends on
// durability reads differently there.
func (c *checker) checkFsyncOff(ctx context.Context) {
	c.connect(ctx)
	if c.state == nil {
		return
	}
	for _, n := range c.state.Nodes {
		if c.o.Node != "" && n.Info.Name != c.o.Node {
			continue
		}
		for _, rt := range n.Info.Runtimes {
			if rt.Kind == proto.RuntimeContainer && rt.FsyncOff {
				c.add(Result{ID: "fsync", Title: n.Info.Name + " fsync", Node: n.Info.Name, Level: Info,
					Detail: "container jobs run with fsync off: fsync, fdatasync, sync_file_range, msync, syncfs and sync return 0 for the job's own files without reaching the disk; the shared caches, toolchains and home still sync; a test that depends on durability can fail here and nowhere else (runtime.container.fsync in config.toml)"})
			}
		}
	}
}
