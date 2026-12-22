package proto

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
)

// Manifest describes a workspace snapshot (SPEC §6.7).
type Manifest struct {
	RepoID  string          `json:"repo_id"`
	Root    string          `json:"root"` // origin absolute path (for same-path container mounts)
	Entries []ManifestEntry `json:"entries"`
	// Keep lists dir prefixes on the target that must survive slot updates
	// even though they are not in the manifest (dependency/cache dirs).
	Keep []string `json:"keep,omitempty"`
}

type EntryKind uint8

const (
	EntryFile    EntryKind = 0
	EntrySymlink EntryKind = 1
	EntryDir     EntryKind = 2 // only for empty dirs that must exist
)

type ManifestEntry struct {
	Path   string    `json:"p"` // slash-separated, relative to root
	Kind   EntryKind `json:"k,omitempty"`
	Mode   uint32    `json:"m"` // permission bits (0755/0644…)
	Size   int64     `json:"s,omitempty"`
	MTime  int64     `json:"t"`           // unix nanoseconds
	Hash   string    `json:"h,omitempty"` // sha256 hex (files)
	Target string    `json:"l,omitempty"` // symlink target (relative, never escapes root)
}

// Size is the bytes of the files the manifest lists.
func (m *Manifest) Size() int64 {
	if m == nil {
		return 0
	}
	var n int64
	for _, e := range m.Entries {
		n += e.Size
	}
	return n
}

// Digest names the files the manifest lists: their paths, kinds, modes and
// contents, not their times nor the root they are in, so two worktrees with
// the same files have the same one. "" for nil.
func (m *Manifest) Digest() string {
	if m == nil {
		return ""
	}
	order := make([]int, len(m.Entries))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return m.Entries[order[a]].Path < m.Entries[order[b]].Path })
	h := sha256.New()
	for _, i := range order {
		e := &m.Entries[i]
		fmt.Fprintf(h, "%q %d %o %s %q\n", e.Path, e.Kind, e.Mode, e.Hash, e.Target)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// Where a node keeps the workspace slots of a runtime's jobs
// (Runtime.SlotLoc, SPEC §6.7).
const (
	SlotLocHost   = "host"   // a directory on the node's own disk
	SlotLocVolume = "volume" // the kran-slots Docker volume (on the Docker disk)
)

// BaseSlotsPerRepo is how many slots a repository may always have per
// location, whatever the disk says, and all an older node has.
const BaseSlotsPerRepo = 4

// SlotState is what a node says about its workspace slots (SPEC §6.7).
type SlotState struct {
	// PerRepo is how many slots one repository may have per location.
	PerRepo int `json:"per_repo"`
	// Tight lists the locations whose disk keeps less than its reserve
	// once the slots made since its last reading are filled.
	Tight []string `json:"tight,omitempty"`
	// Repos: per repository and location, the slots there are, those in
	// use (acquired for a job), and the most it may have now.
	Repos []RepoSlots `json:"repos,omitempty"`
	// TakenOut counts the slots this daemon took out of use since it
	// started (entries of another user it could neither give back nor
	// delete); Unusable is how many of them are still on disk.
	TakenOut int `json:"taken_out,omitempty"`
	Unusable int `json:"unusable,omitempty"`
}

// UnusableWords says, for a human, how many workspace slots the node took out
// of use ("" when none).
func (s *SlotState) UnusableWords() string {
	if s == nil || s.TakenOut == 0 {
		return ""
	}
	w := fmt.Sprintf("%d workspace slots taken out of use since its daemon started (entries of another user kran could neither give back nor delete", s.TakenOut)
	if s.Unusable > 0 {
		w += fmt.Sprintf("; %d not yet removed", s.Unusable)
	}
	return w + ")"
}

type RepoSlots struct {
	Repo  string `json:"repo"`
	Loc   string `json:"loc"`
	Slots int    `json:"slots"`
	Busy  int    `json:"busy"`
	Max   int    `json:"max"`
}

// FreeFor is how many more jobs of repo can get a slot at loc now. A
// repository the node has no slots of yet gets the base: the node does
// not know its size, and makes no more until it does (SPEC §6.7).
func (s *SlotState) FreeFor(repo, loc string) int {
	for _, r := range s.Repos {
		if r.Repo == repo && r.Loc == loc {
			return max(0, r.Max-r.Busy)
		}
	}
	return min(s.PerRepo, BaseSlotsPerRepo)
}

// CapFor is how many slots repo may have at loc now (for a reason).
func (s *SlotState) CapFor(repo, loc string) int {
	for _, r := range s.Repos {
		if r.Repo == repo && r.Loc == loc {
			return r.Max
		}
	}
	return s.FreeFor(repo, loc)
}

// SlotRef identifies an acquired slot on a target.
type SlotRef struct {
	Node   string `json:"node"`
	RepoID string `json:"repo_id"`
	Index  int    `json:"index"`
	Path   string `json:"path"` // target-local path (native) or volume subpath (container)
	// Gen is the acquisition this ref was handed out for (SPEC §6.7): a
	// ref of an earlier one (its slot released meanwhile, e.g. by the
	// reaper, and acquired again) acts on nothing. 0: not checked (an older
	// node, or a slot from before the node's restart).
	Gen uint64 `json:"gen,omitempty"`
}

// SyncPlan is the target's answer to a manifest diff.
type SyncPlan struct {
	Slot    SlotRef  `json:"slot"`
	Missing []string `json:"missing"` // blob hashes the target needs
	Changed int      `json:"changed"` // files that will be written
	Deleted int      `json:"deleted"` // files that will be removed
	Bytes   int64    `json:"bytes"`   // bytes of Missing
	// Committed: nothing was missing, so the target already brought the
	// slot up to date while diffing; slot.commit is not needed (and a
	// no-op if sent). Protocol 1.1; older targets never set it.
	Committed bool `json:"committed,omitempty"`
}
