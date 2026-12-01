package workspace

import (
	"context"
	"io/fs"
	"path"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Explanation is what the steps of one scan of a tree took and found.
type Explanation struct {
	// List: git's listing (or the walk of a tree without git); Include:
	// the sync.include entries; Stat: the stat of every path kept, with the
	// listings of submodules.
	List, Include, Stat time.Duration
	Listed, Included    int // paths each of the first two steps named
	Files, Links, Dirs  int // what the stats kept, and the directories above
}

// Explain times the steps of a scan of ws before any hashing (`kran scan
// --explain`). It reads the tree only: no hash cache is read or written.
func Explain(ctx context.Context, ws proto.Workspace, include, exclude []string) (Explanation, error) {
	return explain(ctx, &scanner{list: newListRunner()}, time.Now, ws, include, exclude)
}

func explain(ctx context.Context, s *scanner, now func() time.Time, ws proto.Workspace, include, exclude []string) (x Explanation, err error) {
	excl := NewMatcher(exclude)
	keep := func(rel string) bool { return !HardExcluded(rel, false) && !excl.Match(rel, false) }
	at := now()
	lap := func(d *time.Duration) { t := now(); *d, at = t.Sub(at), t }
	var names []string
	if ws.Git {
		names, err = gitList(ctx, s.list, ws.Root, "")
	} else {
		names, err = plainWalk(ctx, ws.Root)
	}
	lap(&x.List)
	if err != nil {
		return x, err
	}
	x.Listed = len(names)
	inc, err := includeList(ctx, ws.Root, include)
	lap(&x.Include)
	if err != nil {
		return x, err
	}
	x.Included = len(inc)
	cands, err := s.collect(ctx, ws.Root, ws.Git, append(names, inc...), keep)
	lap(&x.Stat)
	if err != nil {
		return x, err
	}
	dirs := map[string]bool{}
	for _, c := range cands {
		switch mode := c.fi.Mode(); {
		case mode.IsRegular():
			x.Files++
		case mode&fs.ModeSymlink != 0:
			x.Links++
		default:
			continue
		}
		for d := path.Dir(c.rel); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	x.Dirs = len(dirs)
	return x, nil
}
