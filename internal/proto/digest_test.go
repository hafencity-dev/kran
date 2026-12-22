package proto

import "testing"

func TestManifestDigestIsItsFiles(t *testing.T) {
	a := &Manifest{Root: "/a", Entries: []ManifestEntry{{Path: "x", Mode: 0o644, Hash: "11", MTime: 1}, {Path: "y", Mode: 0o644, Hash: "22"}}}
	b := &Manifest{Root: "/b", Entries: []ManifestEntry{{Path: "y", Mode: 0o644, Hash: "22"}, {Path: "x", Mode: 0o644, Hash: "11", MTime: 9}}}
	if a.Digest() == "" || a.Digest() != b.Digest() {
		t.Errorf("the same files in two worktrees: %q, %q", a.Digest(), b.Digest())
	}
	for name, e := range map[string]ManifestEntry{
		"content": {Path: "x", Mode: 0o644, Hash: "12"}, "mode": {Path: "x", Mode: 0o755, Hash: "11"},
		"name": {Path: "z", Mode: 0o644, Hash: "11"}, "link": {Path: "x", Kind: EntrySymlink, Mode: 0o644, Target: "y"},
	} {
		c := &Manifest{Entries: []ManifestEntry{e, a.Entries[1]}}
		if c.Digest() == a.Digest() {
			t.Errorf("another %s, the same digest", name)
		}
	}
	if (*Manifest)(nil).Digest() != "" {
		t.Error("nil")
	}
}
