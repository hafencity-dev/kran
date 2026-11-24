//go:build linux && (amd64 || arm64)

package execenv

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fsyncProbe is the job of the nofsync tests: it makes one call and prints
// its errno. The probes are chosen so that the kernel's answer tells the
// call's fate without any disk instrument: fsync on a /proc file is EINVAL
// when it reaches the kernel and 0 when the supervisor answered it, msync
// of an unaligned address is EINVAL when it reaches the kernel and 0 when
// answered, and on a pipe it is EINVAL for real either way.
func fsyncProbe(mode string, args []string) int {
	errno := func(e error) string {
		if e == nil {
			return "0"
		}
		if en, ok := e.(syscall.Errno); ok {
			return en.Error()
		}
		return e.Error()
	}
	switch mode {
	case "fsync", "fdatasync", "syncfs", "sync_file_range":
		f, err := os.Open(args[0])
		if err != nil {
			fmt.Println("open:", err)
			return 1
		}
		defer f.Close()
		switch mode {
		case "fsync":
			err = unix.Fsync(int(f.Fd()))
		case "fdatasync":
			err = unix.Fdatasync(int(f.Fd()))
		case "syncfs":
			_, _, e := unix.Syscall(unix.SYS_SYNCFS, f.Fd(), 0, 0)
			err = nil
			if e != 0 {
				err = e
			}
		default:
			err = unix.SyncFileRange(int(f.Fd()), 0, 0, 0)
		}
		fmt.Println(errno(err))
	case "pipe":
		r, w, _ := os.Pipe()
		defer r.Close()
		defer w.Close()
		fmt.Println(errno(unix.Fsync(int(w.Fd()))))
	case "msync":
		f, err := os.OpenFile(args[0], os.O_RDWR, 0)
		if err != nil {
			fmt.Println("open:", err)
			return 1
		}
		defer f.Close()
		b, err := unix.Mmap(int(f.Fd()), 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
		if err != nil {
			fmt.Println("mmap:", err)
			return 1
		}
		// addr+1 is not page aligned: the kernel says EINVAL
		_, _, e := unix.Syscall(unix.SYS_MSYNC, uintptr(unsafe_ptr(b))+1, 100, unix.MS_SYNC)
		var err2 error
		if e != 0 {
			err2 = e
		}
		fmt.Println(errno(err2))
	case "sync":
		unix.Sync()
		fmt.Println("0")
	case "threads":
		// every thread of the process is covered: lock many OS threads
		var wg sync.WaitGroup
		out := make([]string, 16)
		for i := range out {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread()
				f, _ := os.Open(args[0])
				defer f.Close()
				out[i] = errno(unix.Fsync(int(f.Fd())))
			}()
		}
		wg.Wait()
		fmt.Println(strings.Join(out, ","))
	case "storm":
		// 16 locked threads fsync in a loop while signals (handled, as Go
		// programs get SIGURG, SIGCHLD and SIGPROF all the time) hit those
		// threads; prints the calls completed in each second.
		sig := make(chan os.Signal, 1024)
		signal.Notify(sig, syscall.SIGUSR1)
		go func() {
			for range sig {
			}
		}()
		f, err := os.Open(args[0])
		if err != nil {
			fmt.Println("open:", err)
			return 1
		}
		secs, _ := strconv.Atoi(args[1])
		var calls atomic.Int64
		tids := make([]atomic.Int32, 16)
		for i := range tids {
			go func() {
				runtime.LockOSThread()
				tids[i].Store(int32(syscall.Gettid()))
				for {
					unix.Fsync(int(f.Fd()))
					calls.Add(1)
				}
			}()
		}
		go func() {
			for i := 0; ; i++ {
				if t := tids[i%16].Load(); t != 0 {
					syscall.Tgkill(os.Getpid(), int(t), syscall.SIGUSR1)
				}
				time.Sleep(20 * time.Microsecond)
			}
		}()
		var per []string
		last := int64(0)
		for s := 0; s < secs; s++ {
			time.Sleep(time.Second)
			c := calls.Load()
			per = append(per, strconv.FormatInt(c-last, 10))
			last = c
		}
		fmt.Println(strings.Join(per, ","))
	case "child":
		self, _ := os.Executable()
		o, err := exec.Command(self, "helper", "fsync", args[0]).CombinedOutput()
		if err != nil {
			fmt.Println(err)
			return 1
		}
		fmt.Print(string(o))
	}
	return 0
}

func unsafe_ptr(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

func nofsyncTestKernel(t *testing.T) {
	t.Helper()
	if rel, ok := kernelOK(); !ok {
		t.Skipf("kernel %s cannot continue notified calls", rel)
	}
}

// runNofsync runs `helper <mode> <args>` under the supervisor with the
// given supervisor flags; it returns stdout, stderr and the exit code.
func runNofsync(t *testing.T, flags []string, mode string, args ...string) (string, string, int) {
	t.Helper()
	self := testBinary(t)
	argv := append([]string{"internal", "nofsync"}, flags...)
	argv = append(argv, "--", self, "helper", mode)
	argv = append(argv, args...)
	cmd := exec.Command(self, argv...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String()), errb.String(), code
}

const einval = "invalid argument"

// An fsync of a file that is not durable returns 0 and is not done; the same
// call without the filter reaches the kernel (the probe proves it: EINVAL).
func TestNoFsyncAnswersWithoutReachingTheKernel(t *testing.T) {
	nofsyncTestKernel(t)
	probe := "/proc/self/status"
	// baseline: the probe tells a real call from an answered one
	if out, _, _ := runPlain(t, "fsync", probe); out != einval {
		t.Fatalf("baseline fsync of %s = %q, want %q (the probe cannot tell the two apart)", probe, out, einval)
	}
	for _, mode := range []string{"fsync", "fdatasync", "syncfs", "sync_file_range"} {
		out, stderr, code := runNofsync(t, nil, mode, probe)
		if out != "0" || code != 0 {
			t.Errorf("%s under the filter = %q (exit %d, stderr %q), want 0", mode, out, code, stderr)
		}
	}
}

func runPlain(t *testing.T, mode string, args ...string) (string, string, int) {
	t.Helper()
	cmd := exec.Command(testBinary(t), append([]string{"helper", mode}, args...)...)
	out, err := cmd.Output()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return strings.TrimSpace(string(out)), "", code
}

// Files that outlive the job (a "+" rule: the shared caches, toolchains,
// home) still reach the kernel under the filter (devflow condition 3); the
// longest directory decides, and "-" wins a tie.
func TestNoFsyncDurableFilesStillSyncForReal(t *testing.T) {
	nofsyncTestKernel(t)
	probe := "/proc/sys/kernel/hostname"
	for _, c := range []struct {
		name, rules, want string
	}{
		{"durable root", "+/proc", einval},
		{"workspace inside a durable root", "+/proc\n-/proc/sys", "0"},
		{"durable inside a workspace", "-/proc\n+/proc/sys", einval},
		{"same directory is the job's", "+/proc\n-/proc", "0"},
		{"no rule: the job's own", "", "0"},
		{"other root", "+/kran/cache", "0"},
	} {
		out, _, _ := runNofsync(t, []string{"--rules", c.rules}, "fsync", probe)
		if out != c.want {
			t.Errorf("%s: fsync = %q, want %q", c.name, out, c.want)
		}
	}
	// the same for a mapping: msync of an unaligned address
	dir := t.TempDir()
	f := filepath.Join(dir, "m")
	if err := os.WriteFile(f, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, _, _ := runPlain(t, "msync", f); out != einval {
		t.Fatalf("baseline msync = %q, want %q", out, einval)
	}
	if out, _, _ := runNofsync(t, []string{"--rules", "-" + dir}, "msync", f); out != "0" {
		t.Errorf("msync of a mapping of the job's file = %q, want 0", out)
	}
	if out, _, _ := runNofsync(t, []string{"--rules", "+" + dir}, "msync", f); out != einval {
		t.Errorf("msync of a mapping of a durable file = %q, want the kernel's %q", out, einval)
	}
}

// The real error paths stay: fsync on a pipe is EINVAL as before.
func TestNoFsyncPipeKeepsItsError(t *testing.T) {
	nofsyncTestKernel(t)
	if out, _, _ := runNofsync(t, nil, "pipe"); out != einval {
		t.Errorf("fsync on a pipe under the filter = %q, want %q", out, einval)
	}
	if out, _, _ := runNofsync(t, nil, "fsync", "/nonexistent-nofsync"); !strings.HasPrefix(out, "open:") {
		t.Errorf("open of a missing file: %q", out)
	}
}

// Every thread and every child is covered (TSYNC is not needed: the filter
// is installed before the exec of the job).
func TestNoFsyncCoversThreadsAndChildren(t *testing.T) {
	nofsyncTestKernel(t)
	out, _, _ := runNofsync(t, nil, "threads", "/proc/self/status")
	if want := strings.TrimSuffix(strings.Repeat("0,", 16), ","); out != want {
		t.Errorf("threads = %q, want %q", out, want)
	}
	if out, _, _ := runNofsync(t, nil, "child", "/proc/self/status"); out != "0" {
		t.Errorf("a child's fsync = %q, want 0", out)
	}
	if out, _, _ := runNofsync(t, nil, "sync"); out != "0" {
		t.Errorf("sync = %q, want 0", out)
	}
}

// The job's log says once that fsync is off; --quiet (the setup step) does
// not repeat it; the trace records each decision.
func TestNoFsyncSaysSoOnceAndTraces(t *testing.T) {
	nofsyncTestKernel(t)
	trace := filepath.Join(t.TempDir(), "trace")
	_, stderr, _ := runNofsync(t, []string{"--rules", "+/proc/sys", "--trace", trace}, "fsync", "/proc/self/status")
	if n := strings.Count(stderr, "fsync is off on this node"); n != 1 {
		t.Errorf("the notice appears %d times, want once: %q", n, stderr)
	}
	_, stderr, _ = runNofsync(t, []string{"--quiet", "--rules", "+/proc/sys"}, "fsync", "/proc/self/status")
	if strings.Contains(stderr, "fsync is off") {
		t.Errorf("--quiet still prints the notice: %q", stderr)
	}
	runNofsync(t, []string{"--rules", "+/proc/sys", "--trace", trace}, "fsync", "/proc/sys/kernel/hostname")
	b, _ := os.ReadFile(trace)
	if !strings.Contains(string(b), "skip fsync /proc/") || !strings.Contains(string(b), "pass fsync /proc/sys/kernel/hostname") {
		t.Errorf("trace = %q", b)
	}
}

// Without the setting nothing changes: a malformed rule set, like a kernel
// that cannot do it, keeps fsync on with one line saying why.
func TestNoFsyncStaysOnWhenItCannot(t *testing.T) {
	nofsyncTestKernel(t)
	out, stderr, _ := runNofsync(t, []string{"--rules", "relative/path"}, "fsync", "/proc/self/status")
	if out != einval || !strings.Contains(stderr, "fsync stays on in this job") {
		t.Errorf("out %q stderr %q: want the real call and the reason", out, stderr)
	}
}

func TestNoFsyncExitCodeAndMissingCommand(t *testing.T) {
	nofsyncTestKernel(t)
	self := testBinary(t)
	for _, c := range []struct {
		argv []string
		want int
	}{
		{[]string{"/bin/sh", "-c", "exit 7"}, 7},
		{[]string{"/bin/sh", "-c", "kill -TERM $$"}, 128 + int(syscall.SIGTERM)},
		{[]string{"/nonexistent/prog"}, 127},
	} {
		cmd := exec.Command(self, append([]string{"internal", "nofsync", "--quiet", "--"}, c.argv...)...)
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		if code != c.want {
			t.Errorf("%v: exit %d, want %d", c.argv, code, c.want)
		}
	}
}

func TestFsyncRulesDecide(t *testing.T) {
	r, ok := parseFsyncRules("+/kran/cache\n+/kran/tools\n+/home/u\n-/home/u/proj\n-/work")
	if !ok {
		t.Fatal("rules refused")
	}
	for p, want := range map[string]bool{
		"/kran/cache/gomod/x": true, "/kran/cache": true, "/kran/cachefoo/x": false,
		"/kran/tools/mise/y": true, "/home/u/.cache/z": true, "/home/u/proj/a": false,
		"/work/p/q": false, "/tmp/x": false, "/": false,
	} {
		if got := r.isReal(p); got != want {
			t.Errorf("isReal(%q) = %v, want %v", p, got, want)
		}
	}
	for _, bad := range []string{"x", "+rel", "*/abs"} {
		if _, ok := parseFsyncRules(bad); ok {
			t.Errorf("rules %q accepted", bad)
		}
	}
}

// Signals must never take a worker of the supervisor away: ENOENT on a
// receive also means "interrupted by a signal" (seccomp_unotify(2)), and Go
// programs get SIGURG, SIGCHLD and SIGPROF all the time. 16 threads call
// fsync for 4 s under a stream of signals; every second must complete calls.
func TestNoFsyncSurvivesSignals(t *testing.T) {
	nofsyncTestKernel(t)
	f := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, code := runNofsync(t, nil, "storm", f, "4")
	per := strings.Split(out, ",")
	if code != 0 || len(per) != 4 {
		t.Fatalf("storm: exit %d, out %q", code, out)
	}
	for i, c := range per {
		if n, _ := strconv.Atoi(c); n == 0 {
			t.Fatalf("no call completed in second %d (calls per second: %s): the supervisor stopped answering", i+1, out)
		}
	}
}

// A SIGINT that reaches the supervisor reaches the job, also when a
// terminal's foreground group is the supervisor's own (as under tini for a
// remote `kran run -t` job: the node's `docker kill --signal INT` hits only
// the container's init, which passes it to the supervisor).
func TestNoFsyncForwardsSIGINTWithAPtyForeground(t *testing.T) {
	nofsyncTestKernel(t)
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	defer ptmx.Close()
	if err := unix.IoctlSetPointerInt(int(ptmx.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	pr, pw, _ := os.Pipe()
	defer pr.Close()
	cmd := exec.Command(testBinary(t), "internal", "nofsync", "--quiet", "--", "/bin/sh", "-c",
		`trap 'echo GOT-INT; exit 0' INT; echo ready; while :; do sleep 0.05; done`)
	cmd.Stdin, cmd.Stdout = slave, pw
	// the supervisor leads a session with the pty as its terminal: its group
	// is the terminal's foreground group, and the job shares it
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	defer cmd.Process.Kill()
	br := bufio.NewReader(pr)
	if l, _ := br.ReadString('\n'); l != "ready\n" {
		t.Fatalf("job said %q", l)
	}
	cmd.Process.Signal(syscall.SIGINT)
	got := make(chan string, 1)
	go func() { l, _ := br.ReadString('\n'); got <- l }()
	select {
	case l := <-got:
		if l != "GOT-INT\n" {
			t.Errorf("job said %q, want GOT-INT", l)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the job never got the SIGINT sent to its supervisor")
	}
}

// kran-init asks the image's kran whether it serves `internal nofsync`
// before relying on it (an image kept under the same version string).
func TestNoFsyncProbe(t *testing.T) {
	if err := exec.Command(testBinary(t), "internal", "nofsync", "--probe").Run(); err != nil {
		t.Fatalf("--probe: %v", err)
	}
}
