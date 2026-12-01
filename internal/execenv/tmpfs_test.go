package execenv

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func ptr(n int64) *int64 { return &n }

// The first argument is what the job books, not its (larger) memory cap.
func TestCtrTmpfsSize(t *testing.T) {
	cases := []struct {
		name string
		mem  int64
		ask  *int64
		want int64
	}{
		{"16 GiB job: capped at 2 GiB", 16 * gib, nil, 2 * gib},
		{"4 GiB job: a quarter", 4 * gib, nil, gib},
		{"8 GiB job: exactly the cap", 8 * gib, nil, 2 * gib},
		{"booking not known: 2 GiB", 0, nil, 2 * gib},
		{"tiny cap: floor of 4 MiB", 8 << 20, nil, 4 << 20},
		{"override beats the rule", 4 * gib, ptr(3 * gib), 3 * gib},
		{"override may be small", 16 * gib, ptr(64 << 20), 64 << 20},
		{"0 = none", 16 * gib, ptr(0), 0},
		{"0 = none without a cap", 0, ptr(0), 0},
	}
	for _, c := range cases {
		if got := ctrTmpfsSize(c.mem, c.ask); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

func TestCtrTmpfsArg(t *testing.T) {
	got := ctrTmpfsArg(gib)
	for _, want := range []string{"/kran/tmp:", "exec", "mode=1777", "size=1073741824"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "noexec") {
		t.Errorf("%q is noexec", got)
	}
}

func TestParseTmpfsLine(t *testing.T) {
	used, size, err := parseTmpfsLine("1048576 8388608\n")
	if err != nil || used != 1<<20 || size != 8<<20 {
		t.Fatalf("%d %d %v", used, size, err)
	}
	for _, bad := range []string{"", "1", "a b", "1 0", "-1 5", "1 2 3"} {
		if _, _, err := parseTmpfsLine(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// The tmpfs is named when the output's ENOSPC line names it, or when it was
// at its cap shortly before the mark, whatever it held at the end (cleanup
// empties it); a line naming another path is the disk's, and without a
// mark or a tmpfs there is no tmpfs reason.
func TestTmpfsFullReason(t *testing.T) {
	now := time.Now()
	mk := func(enospc bool, tmpfs int64, r tmpfsReading) *supervisor {
		s := &supervisor{spec: superSpec{Node: "n", Tmpfs: tmpfs}, tmpfs: r}
		s.enospc.Store(enospc)
		return s
	}
	empty := tmpfsReading{seen: true, used: 0, size: 1 << 30, at: now}
	cases := []struct {
		name  string
		s     *supervisor
		full  bool
		descr string
	}{
		{"line names the tmpfs, emptied again", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) { r.sawTmpfs = true })), true, ""},
		{"line names the tmpfs, never read", mk(true, 1<<30, tmpfsReading{sawTmpfs: true}), true, ""},
		{"at the cap just before the mark, emptied by cleanup", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) {
			r.sawNoPath, r.enospcAt, r.highAt = true, now, now.Add(-2*time.Second)
		})), true, ""},
		{"at the cap long before the mark", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) {
			r.sawNoPath, r.enospcAt, r.highAt = true, now, now.Add(-time.Minute)
		})), false, ""},
		{"line names another path, tmpfs was high", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) {
			r.sawOther, r.enospcAt, r.highAt = true, now, now
		})), false, ""},
		{"another path and one without a path, tmpfs high", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) {
			r.sawOther, r.sawNoPath, r.enospcAt, r.highAt = true, true, now, now
		})), true, ""},
		{"never high", mk(true, 1<<30, withTmpfs(empty, func(r *tmpfsReading) { r.sawNoPath, r.enospcAt = true, now })), false, ""},
		{"no mark", mk(false, 1<<30, withTmpfs(empty, func(r *tmpfsReading) { r.sawTmpfs = true })), false, ""},
		{"no tmpfs", mk(true, 0, withTmpfs(empty, func(r *tmpfsReading) { r.sawTmpfs = true })), false, ""},
	}
	for _, c := range cases {
		r := c.s.tmpfsFullReason()
		if c.full != (r != "") {
			t.Errorf("%s: reason %q, want full=%v", c.name, r, c.full)
		}
		if c.full && (!strings.HasPrefix(r, "tmpfs full: KRAN_TMPFS hit its 1 GiB cap") || strings.Contains(r, "rerun it") || !strings.Contains(r, "--mem")) {
			t.Errorf("%s: %q", c.name, r)
		}
	}
	// The disk's own reason stays the old one (a rerun may pass).
	s := mk(true, 1<<30, empty)
	// (no disk to read here: the mark stands, and says so)
	if r, short := s.diskShortReason(); !short || !strings.HasPrefix(r, "disk short: ") || !strings.Contains(r, "rerun it") {
		t.Errorf("disk short with a roomy tmpfs: %q %v", r, short)
	}
}

func withTmpfs(r tmpfsReading, f func(*tmpfsReading)) tmpfsReading { f(&r); return r }

func TestEnospcLineKind(t *testing.T) {
	for line, want := range map[string]enospcKind{
		"open /kran/tmp/go-build123/x.o: no space left on device":     enospcTmpfs,
		"cp: error writing '/kran/tmp/a': No space left on device":    enospcTmpfs,
		"tar: /kran/tmp/x.tar: Cannot write: No space left on device": enospcTmpfs,
		"write /kran/tmp: no space left on device":                    enospcTmpfs,
		"open /home/u/.cache/go-build/x: no space left on device":     enospcOther,
		"cp: error writing '/tmp/x': No space left on device":         enospcOther,
		"npm ERR! code ENOSPC":                                        enospcNoPath,
		"write error: No space left on device":                        enospcNoPath,
		"error: 50/60 done: no space left on device":                  enospcNoPath,
		"rename /kran/tmpx/a /kran/b: no space left on device":        enospcOther,
	} {
		if got := enospcLineKind(line); got != want {
			t.Errorf("%q = %d, want %d", line, got, want)
		}
	}
}

// The scan returns the line of each mark, with the path before it, also
// when the line is split across chunks, and reports a mark once.
func TestEnospcScanLines(t *testing.T) {
	var e enospcScan
	if l, found := e.lines([]byte("ok\nwrite /kran/tmp/a: no space")); found || len(l) != 0 {
		t.Fatalf("half a mark: %v", l)
	}
	l, found := e.lines([]byte(" left on device\nnext\n"))
	if !found || len(l) != 1 || l[0] != "write /kran/tmp/a: no space left on device" {
		t.Fatalf("lines %q", l)
	}
	if l, found := e.lines([]byte("more output\n")); found {
		t.Fatalf("the same mark twice: %q", l)
	}
}

func TestTmpfsHeldNote(t *testing.T) {
	s := &supervisor{spec: superSpec{Tmpfs: 2 * gib}, tmpfs: tmpfsReading{seen: true, used: gib + gib/2, size: 2 * gib}}
	if n := s.tmpfsHeldNote(); !strings.Contains(n, "held 1.5 GiB of 2 GiB") {
		t.Errorf("note %q", n)
	}
	if n := (&supervisor{spec: superSpec{Tmpfs: gib}}).tmpfsHeldNote(); n != "" {
		t.Errorf("unread: %q", n)
	}
	if n := (&supervisor{tmpfs: tmpfsReading{seen: true, size: 1}}).tmpfsHeldNote(); n != "" {
		t.Errorf("no tmpfs: %q", n)
	}
}

// An OOM-killed job's reason says what its tmpfs held.
func TestMainExitOOMNamesTmpfs(t *testing.T) {
	s := &supervisor{spec: superSpec{Node: "n", MemMax: 4 * gib, Tmpfs: gib}, tmpfs: tmpfsReading{seen: true, used: 900 << 20, size: gib}}
	exit := s.mainExit(stepResult{code: 137, oom: true})
	if !strings.Contains(exit.Reason, "memory cap") || !strings.Contains(exit.Reason, "its tmpfs KRAN_TMPFS held 900 MiB of 1 GiB") {
		t.Errorf("reason %q", exit.Reason)
	}
}

// fakeDockerCLI writes a docker stand-in script that counts its calls in
// <dir>/calls and runs body.
func fakeDockerCLI(t *testing.T, body string) (cli, dir string) {
	t.Helper()
	dir = t.TempDir()
	cli = filepath.Join(dir, "docker")
	script := "#!/bin/sh\necho x >> " + filepath.Join(dir, "calls") + "\necho $$ > " + filepath.Join(dir, "pid") + "\n" + body + "\n"
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cli, dir
}

func callCount(dir string) int {
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return strings.Count(string(b), "x")
}

func watchedSupervisor(cli string) *supervisor {
	s := &supervisor{spec: superSpec{Node: "n", Tmpfs: 8 << 20, Docker: &dockerStep{CLI: cli}}}
	s.logf = func(string, ...any) {}
	return s
}

// The watch reads what the exec prints, keeps the peak and the time it was
// at the cap, and ends with the step: nothing of it runs afterwards.
func TestWatchTmpfsEndsWithTheStep(t *testing.T) {
	cli, dir := fakeDockerCLI(t, `exec sh -c 'echo "1048576 8388608"; echo "8388608 8388608"; echo "0 8388608"; while :; do sleep 0.05; done'`)
	s := watchedSupervisor(cli)
	stop := make(chan struct{})
	s.watchTmpfs("c1", stop)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.statMu.Lock()
		ok := s.tmpfs.seen && s.tmpfs.used == 0 && s.tmpfs.peak == 8<<20
		s.statMu.Unlock()
		if ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.statMu.Lock()
	r := s.tmpfs
	s.statMu.Unlock()
	if !r.seen || r.peak != 8<<20 || r.used != 0 || r.highAt.IsZero() || r.size != 8<<20 {
		t.Fatalf("reading %+v", r)
	}
	before := runtime.NumGoroutine()
	close(stop)
	if !waitTimeout(&s.tmpfsWG, 5*time.Second) {
		t.Fatal("the watch outlived its step")
	}
	pid, _ := os.ReadFile(filepath.Join(dir, "pid"))
	gone := false
	for i := 0; i < 100 && !gone; i++ {
		_, err := os.Stat("/proc/" + strings.TrimSpace(string(pid)))
		gone = err != nil
		time.Sleep(20 * time.Millisecond)
	}
	if !gone && runtime.GOOS == "linux" {
		t.Errorf("exec process %s still runs", pid)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("goroutines %d, was %d before the stop", n, before)
	}
}

// An exec that fails or is refused leaves the job alone: no reading, no
// tmpfs reason, and the retries back off instead of spinning.
func TestWatchTmpfsRefusedExec(t *testing.T) {
	cli, dir := fakeDockerCLI(t, `echo "authorization denied" >&2; exit 1`)
	s := watchedSupervisor(cli)
	stop := make(chan struct{})
	s.watchTmpfs("c1", stop)
	time.Sleep(700 * time.Millisecond)
	close(stop)
	if !waitTimeout(&s.tmpfsWG, 5*time.Second) {
		t.Fatal("the watch outlived its step")
	}
	// 20, 40, 80, ... ms: a handful of tries in 0.7 s, not dozens.
	if n := callCount(dir); n < 2 || n > 9 {
		t.Errorf("%d exec calls in 0.7 s", n)
	}
	s.enospc.Store(true)
	if r := s.tmpfsFullReason(); r != "" || s.tmpfsPeak() != 0 || s.tmpfsHeldNote() != "" {
		t.Errorf("reading from a refused exec: %q", r)
	}
}

// After tmpfsMaxFails failures that came late enough, the watch gives up
// and says so once.
func TestWatchTmpfsGivesUp(t *testing.T) {
	oldAfter, oldMax, oldMin, oldMaxD := tmpfsGiveUpAfter, tmpfsMaxFails, tmpfsRetryMin, tmpfsRetryMax
	tmpfsGiveUpAfter, tmpfsMaxFails, tmpfsRetryMin, tmpfsRetryMax = 0, 3, time.Millisecond, 2*time.Millisecond
	defer func() {
		tmpfsGiveUpAfter, tmpfsMaxFails, tmpfsRetryMin, tmpfsRetryMax = oldAfter, oldMax, oldMin, oldMaxD
	}()
	cli, dir := fakeDockerCLI(t, `exit 1`)
	s := watchedSupervisor(cli)
	var logs []string
	var mu sync.Mutex
	s.logf = func(f string, a ...any) { mu.Lock(); logs = append(logs, fmt.Sprintf(f, a...)); mu.Unlock() }
	s.watchTmpfs("c1", make(chan struct{}))
	if !waitTimeout(&s.tmpfsWG, 5*time.Second) {
		t.Fatal("the watch never gave up")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logs) != 1 || !strings.Contains(logs[0], "stops watching") || callCount(dir) != 3 {
		t.Errorf("logs %q, %d calls", logs, callCount(dir))
	}
}

// A stream that ends while the job runs (the watch itself was OOM-killed) is
// started again, not given up.
func TestWatchTmpfsRestartsAfterAStreamEnds(t *testing.T) {
	cli, dir := fakeDockerCLI(t, `echo "5 100"`)
	s := watchedSupervisor(cli)
	stop := make(chan struct{})
	s.watchTmpfs("c1", stop)
	deadline := time.Now().Add(10 * time.Second)
	for callCount(dir) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	waitTimeout(&s.tmpfsWG, 5*time.Second)
	if callCount(dir) < 3 {
		t.Errorf("%d calls: the watch stopped after a stream ended", callCount(dir))
	}
}

func TestTmpfsWatchPrintsReadings(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("statfs")
	}
	var out bytes.Buffer
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	done := make(chan int)
	go func() { done <- TmpfsWatch([]string{t.TempDir()}) }()
	buf := make([]byte, 256)
	n, _ := r.Read(buf)
	out.Write(buf[:n])
	os.Stdout = old
	r.Close() // the next print fails: the watch ends
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TmpfsWatch did not end when its output closed")
	}
	if _, size, err := parseTmpfsLine(strings.TrimSpace(out.String())); err != nil || size <= 0 {
		t.Errorf("output %q: %v", out.String(), err)
	}
	if code := TmpfsWatch(nil); code != 2 {
		t.Errorf("no path: %d", code)
	}
}
