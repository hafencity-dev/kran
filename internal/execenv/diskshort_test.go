package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

func TestEnospcScan(t *testing.T) {
	var e enospcScan
	if e.see([]byte("write /tmp/x: No space left")) {
		t.Fatal("matched half a message")
	}
	if !e.see([]byte(" on device\n")) {
		t.Fatal("missed a message split across chunks")
	}
	var f enospcScan
	if f.see([]byte(strings.Repeat("ok\n", 1000))) || !f.see([]byte("npm ERR! code ENOSPC")) {
		t.Fatal("ENOSPC")
	}
}

// fakeDisk makes the node's disk reading one the test chooses (err: statfs
// fails).
func fakeDisk(t *testing.T, r diskReading, err error) {
	t.Helper()
	old := readDisk
	readDisk = func(string) (diskReading, error) { return r, err }
	t.Cleanup(func() { readDisk = old })
}

const testDiskTotal = 500 << 30

func roomyDisk() diskReading {
	return diskReading{what: "the disk", free: 200 << 30, total: testDiskTotal, inodes: 1 << 20, inodesKnown: true}
}

// A text mark never says "rerun it" by itself: the disk the job wrote to
// must also have been short when it ended (measured); a mark on a disk with
// room is a note, and no mark with room says nothing.
func TestDiskShortVerdict(t *testing.T) {
	mark := true
	low := roomyDisk()
	low.free = 2 << 30 // under the 10 GiB floor, over the 1 GiB line
	noInodes := roomyDisk()
	noInodes.inodes = 3
	tiny := roomyDisk()
	tiny.free = 100 << 20
	cases := []struct {
		name   string
		marked bool
		disk   diskReading
		err    error
		short  bool
		reason []string // substrings of the reason
		not    []string
	}{
		{"mark, disk short", mark, low, nil, true, []string{"disk short: ", "had 2 GiB free", "rerun it"}, nil},
		{"mark, inodes gone, bytes free", mark, noInodes, nil, true, []string{"disk short: ", "3 inodes free", "rerun it"}, nil},
		{"mark, disk roomy: a note", mark, roomyDisk(), nil, false, []string{"mentions no space left on device", "200 GiB free", "not a disk-short eviction"}, []string{"rerun it", "disk short:"}},
		{"mark, statfs fails", mark, diskReading{}, errors.New("statfs"), true, []string{"disk short: ", "could not be read", "rerun it"}, nil},
		{"no mark, disk short", !mark, tiny, nil, true, []string{"disk short: ", "100 MiB free", "rerun it"}, nil},
		{"no mark, under the floor but over 1 GiB", !mark, low, nil, false, nil, []string{"rerun it"}},
		{"no mark, roomy", !mark, roomyDisk(), nil, false, nil, []string{"rerun it"}},
		{"no mark, inodes gone: not widened", !mark, noInodes, nil, false, nil, []string{"rerun it"}},
		{"no mark, statfs fails", !mark, diskReading{}, errors.New("statfs"), false, nil, []string{"rerun it"}},
	}
	for _, c := range cases {
		fakeDisk(t, c.disk, c.err)
		s := &supervisor{spec: superSpec{Node: "n", DiskPaths: []string{"x"}}}
		s.enospc.Store(c.marked)
		r, short := s.diskShortReason()
		if short != c.short {
			t.Errorf("%s: short %v, want %v (%q)", c.name, short, c.short, r)
		}
		for _, w := range c.reason {
			if !strings.Contains(r, w) {
				t.Errorf("%s: reason %q lacks %q", c.name, r, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(r, w) {
				t.Errorf("%s: reason %q has %q", c.name, r, w)
			}
		}
	}
}

// Whole jobs on the test machine's real disk (the supervisor is its own
// process, so no fake here): a failed job with the mark carries the measured
// free space and says "rerun it" only when that disk is short; an exit 0 with
// the mark says nothing; a failure without the mark says nothing.
func TestDiskShortExit(t *testing.T) {
	te := newTestEnv(t)
	ref := te.slot(testRepo, nil, proto.RuntimeNative)
	free, total, err := diskSpace(te.dir)
	if err != nil {
		t.Skip("cannot read the test disk")
	}
	roomy := free >= proto.DiskFloor(total)+(1<<30) // margin: other tests run beside this one
	for _, c := range []struct {
		script string
		want   string // "short", "note", "none"
	}{
		{"echo 'write /tmp/a: no space left on device' >&2; exit 1", "note"},
		{"echo 'FAIL x'; exit 1", "none"},
		{"echo 'No space left on device (handled)'; exit 0", "none"},
	} {
		exit := waitExit(t, te.start(ref, sh(c.script)), 30*time.Second)
		switch {
		case c.want == "none" && (exit.DiskShort || exit.Reason != ""):
			t.Errorf("%q: %+v", c.script, exit)
		case c.want == "note" && !strings.Contains(exit.Reason, " free"):
			t.Errorf("%q: no measured figure: %+v", c.script, exit)
		case c.want == "note" && roomy && (exit.DiskShort || strings.Contains(exit.Reason, "rerun it")):
			t.Errorf("%q: a roomy disk, but %+v", c.script, exit)
		case c.want == "note" && exit.DiskShort && (!strings.HasPrefix(exit.Reason, "disk short: ") || exit.Code != 1):
			t.Errorf("%q: %+v", c.script, exit)
		}
	}
}

// The text mark is still found when a read ends in the middle of it, and
// the verdict then rests on the measured disk.
func TestDiskShortMarkAcrossReads(t *testing.T) {
	var e enospcScan
	s := &supervisor{spec: superSpec{Node: "n", DiskPaths: []string{"x"}}}
	for _, chunk := range []string{"write: No sp", "ace left on", " device\n"} {
		if e.see([]byte(chunk)) {
			s.enospc.Store(true)
		}
	}
	if !s.enospc.Load() {
		t.Fatal("mark split over three reads not found")
	}
	tiny := roomyDisk()
	tiny.free = 1 << 30
	fakeDisk(t, tiny, nil)
	if r, short := s.diskShortReason(); !short || !strings.Contains(r, "rerun it") {
		t.Errorf("split mark, short disk: %q %v", r, short)
	}
	fakeDisk(t, roomyDisk(), nil)
	if r, short := s.diskShortReason(); short || strings.Contains(r, "rerun it") {
		t.Errorf("split mark, roomy disk: %q %v", r, short)
	}
}

// The Docker disk (volume layout) is asked through the sync helper.
func TestDiskShortDockerDisk(t *testing.T) {
	fake := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '     Avail 1B-blocks\\n%s 103865303040\\n' \"$FREE\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &supervisor{spec: superSpec{Node: "devmac", DiskExec: []string{"exec", "kran-sync", "df"},
		Docker: &dockerStep{CLI: fake, Env: []string{"FREE=104857600"}}}}
	if r, short := s.diskShortReason(); !short || !strings.Contains(r, "Docker disk on devmac had 100 MiB free") {
		t.Errorf("full Docker disk: %q", r)
	}
	s.spec.Docker.Env = []string{"FREE=53687091200"}
	if r, short := s.diskShortReason(); r != "" || short {
		t.Errorf("roomy Docker disk: %q", r)
	}
	// With the mark: 5 GiB of 97 is under the floor, 50 GiB is not.
	s.enospc.Store(true)
	s.spec.Docker.Env = []string{"FREE=5368709120"}
	if r, short := s.diskShortReason(); !short || !strings.Contains(r, "Docker disk on devmac had 5 GiB free") {
		t.Errorf("marked, low Docker disk: %q", r)
	}
	s.spec.Docker.Env = []string{"FREE=53687091200"}
	if r, short := s.diskShortReason(); short || !strings.Contains(r, "not a disk-short eviction") {
		t.Errorf("marked, roomy Docker disk: %q", r)
	}
}
