package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

// A text mark on a disk that was read with room never says "rerun it": a
// reading must have found the disk short, or a disk could not be read; a mark
// with room is a note, and no mark with room says nothing. (The readings from
// before the end: the tests below.)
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
		{"mark, disk roomy: a note", mark, roomyDisk(), nil, false, []string{"mentions no space left on device", "200 GiB free when it ended", "is not seen"}, []string{"rerun it", "disk short:", "eviction"}},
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

// settableDisk is a node disk reading the test changes between looks.
type settableDisk struct {
	mu  sync.Mutex
	now diskReading
}

func (d *settableDisk) set(r diskReading) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.now = r
}

func useDisk(t *testing.T, first diskReading) *settableDisk {
	t.Helper()
	d := &settableDisk{now: first}
	old := readDisk
	readDisk = func(string) (diskReading, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.now, nil
	}
	t.Cleanup(func() { readDisk = old })
	return d
}

// lowDisk is under the floor and over the 1 GiB line, as a disk a job just
// filled on a node with little to spare.
func lowDisk() diskReading {
	r := roomyDisk()
	r.free = 2 << 30
	return r
}

func lookingSupervisor(t *testing.T, spec superSpec) *supervisor {
	t.Helper()
	spool, err := openSpool(filepath.Join(t.TempDir(), fileOut))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { spool.Close() })
	return &supervisor{spec: spec, spool: spool, logf: t.Logf}
}

// A job that fills a disk, says so and frees its files as it ends: the disk is
// short when the words appear and roomy at the end. The pump's reading at the
// words keeps the job marked.
func TestDiskShortAtTheWordsRoomyAtTheEnd(t *testing.T) {
	for _, c := range []struct {
		atWords diskReading
		short   bool
	}{{lowDisk(), true}, {roomyDisk(), false}} {
		disk := useDisk(t, c.atWords)
		s := lookingSupervisor(t, superSpec{Node: "n", DiskPaths: []string{"x"}})
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString("write /tmp/x: no space left on device\n"); err != nil {
			t.Fatal(err)
		}
		w.Close()
		gate := make(chan struct{})
		close(gate)
		var wg sync.WaitGroup
		wg.Add(1)
		s.pump(&wg, r, proto.FrameStderr, true, gate)
		if s.atMark == nil {
			t.Fatal("no reading when the words appeared")
		}
		<-s.atMark.done
		disk.set(roomyDisk()) // the job's cleanup
		exit := s.mainExit(stepResult{code: 1})
		if exit.DiskShort != c.short || strings.Contains(exit.Reason, "rerun it") != c.short {
			t.Errorf("%d GiB free at the words: %+v", c.atWords.free>>30, exit)
		}
		if c.short && !strings.Contains(exit.Reason, "had 2 GiB free when its output first said so") {
			t.Errorf("reason %q", exit.Reason)
		}
	}
}

// A container's /tmp goes with the container, so a failed job's disks are read
// before it is removed, whether or not the pump has seen the words yet.
func TestDiskShortReadBeforeTheContainerGoes(t *testing.T) {
	cli, dir := fakeDockerCLI(t, "")
	removed := filepath.Join(dir, "removed")
	script := "#!/bin/sh\ncase \"$1\" in\ninspect) echo '{\"ExitCode\":1,\"StartedAt\":\"2026-01-01T00:00:00Z\"}';;\nrm) : > " + removed + ";;\nesac\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := readDisk
	readDisk = func(string) (diskReading, error) {
		if _, err := os.Stat(removed); err == nil {
			return roomyDisk(), nil // the volume's space is back
		}
		return lowDisk(), nil
	}
	t.Cleanup(func() { readDisk = old })
	s := &supervisor{spec: superSpec{Node: "n", DiskPaths: []string{"x"}, Docker: &dockerStep{CLI: cli}}}
	res := stepResult{code: 1}
	s.dockerFinish("job", &res)
	if _, err := os.Stat(removed); err != nil {
		t.Fatal("the fake container was not removed")
	}
	s.enospc.Store(true) // the pump reaches the words only now
	exit := s.mainExit(res)
	if !exit.DiskShort || !strings.Contains(exit.Reason, "had 2 GiB free before its container was removed") {
		t.Errorf("%+v", exit)
	}
}

// With the words, one disk that cannot be read keeps the warning, however
// roomy the others read; without them it changes nothing.
func TestDiskShortKeptWhenAProbeFails(t *testing.T) {
	old := readDisk
	readDisk = func(p string) (diskReading, error) {
		if p == "slot" {
			return diskReading{}, errors.New("statfs")
		}
		return roomyDisk(), nil
	}
	t.Cleanup(func() { readDisk = old })
	broken, _ := fakeDockerCLI(t, "exit 1")
	garbled, _ := fakeDockerCLI(t, "echo nothing to read")
	df := []string{"exec", "kran-sync", "df"}
	for _, c := range []struct {
		name   string
		spec   superSpec
		unread string
	}{
		{"one of two paths", superSpec{DiskPaths: []string{"jobdir", "slot"}}, "the disk holding slot"},
		{"the Docker disk, the job dir roomy", superSpec{DiskPaths: []string{"jobdir"}, DiskExec: df, Docker: &dockerStep{CLI: broken}}, "the Docker disk"},
		{"the Docker disk's answer unreadable", superSpec{DiskPaths: []string{"jobdir"}, DiskExec: df, Docker: &dockerStep{CLI: garbled}}, "the Docker disk"},
		{"a Docker probe without a CLI", superSpec{DiskPaths: []string{"jobdir"}, DiskExec: df}, "the Docker disk"},
	} {
		c.spec.Node = "n"
		s := &supervisor{spec: c.spec}
		if r, short := s.diskShortReason(); short || r != "" {
			t.Errorf("%s, no words: %q %v", c.name, r, short)
		}
		s.enospc.Store(true)
		r, short := s.diskShortReason()
		if !short || !strings.HasPrefix(r, "disk short: ") || !strings.Contains(r, "could not be read for "+c.unread+" when it ended") || !strings.Contains(r, "rerun it") {
			t.Errorf("%s: %q %v", c.name, r, short)
		}
	}
	// A reading before the end that failed counts too.
	s := &supervisor{spec: superSpec{Node: "n", DiskPaths: []string{"slot"}}}
	s.lookAtMark()
	<-s.atMark.done
	s.enospc.Store(true)
	s.spec.DiskPaths = []string{"jobdir"}
	if r, short := s.diskShortReason(); !short || !strings.Contains(r, "the disk holding slot when its output first said so") {
		t.Errorf("failed reading at the words: %q %v", r, short)
	}
}

// The setup's readings say nothing about how the command failed: each step
// starts without them and takes its own.
func TestDiskShortSetupReadingIsForgotten(t *testing.T) {
	disk := useDisk(t, lowDisk())
	s := lookingSupervisor(t, superSpec{Node: "n", JobID: "disk-look-steps", DiskPaths: []string{"x"},
		Argv:  []string{"/bin/sh", "-c", "exit 1"},
		Setup: &setupStep{Argv: []string{"/bin/sh", "-c", "echo 'no space left on device (handled)'"}}})
	if res := s.runStep(true); res.code != 0 || s.atMark == nil {
		t.Fatalf("setup: %+v, reading %v", res, s.atMark)
	}
	<-s.atMark.done
	disk.set(roomyDisk())
	exit := s.mainExit(s.runStep(false))
	if exit.Code != 1 || exit.DiskShort {
		t.Errorf("%+v", exit)
	}
}

// disk_short is only ever set on a job the words alone, or less than 1 GiB
// free at the end, marked before the disk was measured: no mix of readings can
// add one (a caller reruns a marked job). Without the words it is that rule
// exactly; the earlier readings count only with them.
func TestDiskShortNeverMarksMoreThanTheWords(t *testing.T) {
	tiny := roomyDisk()
	tiny.free = 100 << 20
	disks := []*diskReading{nil, &tiny} // nil: cannot be read
	for _, r := range []diskReading{lowDisk(), roomyDisk()} {
		disks = append(disks, &r)
	}
	look := func(r *diskReading) *diskLook {
		l := &diskLook{when: "then", done: make(chan struct{})}
		close(l.done)
		if r == nil {
			l.unread = []string{"the disk"}
		} else {
			l.rs = []diskReading{*r}
		}
		return l
	}
	early := []*diskLook{nil} // no reading taken
	for _, r := range disks {
		early = append(early, look(r))
	}
	for _, marked := range []bool{false, true} {
		for _, end := range disks {
			var endRead diskReading
			var endErr error
			if end == nil {
				endErr = errors.New("statfs")
			} else {
				endRead = *end
			}
			fakeDisk(t, endRead, endErr)
			before := marked || (end != nil && end.free < diskShortFree)
			for i, atMark := range early {
				for j, atRemove := range early {
					s := &supervisor{spec: superSpec{Node: "n", DiskPaths: []string{"x"}}, atMark: atMark, atRemove: atRemove}
					s.enospc.Store(marked)
					got := s.mainExit(stepResult{code: 1}).DiskShort
					if got && !before || !marked && got != before {
						t.Errorf("marked %v, end %+v, early %d/%d: disk_short %v, the words rule %v", marked, end, i, j, got, before)
					}
					if ok := s.mainExit(stepResult{code: 0}); ok.DiskShort {
						t.Errorf("exit 0 marked: %+v", ok)
					}
				}
			}
		}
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
	if r, short := s.diskShortReason(); short || !strings.Contains(r, "mentions no space left on device") {
		t.Errorf("marked, roomy Docker disk: %q", r)
	}
}
