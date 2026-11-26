//go:build linux && (amd64 || arm64)

package execenv

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The filter (SPEC §6.8, "fsync off"): fsync, fdatasync, sync_file_range,
// msync and syncfs of the job's process tree go to a supervisor outside the
// tree (seccomp user notification), which lets a call on durable files
// run (SECCOMP_USER_NOTIF_FLAG_CONTINUE) and answers every other with 0.
// sync() is answered with 0 outright: it flushes every file system, so it
// would also flush other jobs' data, and a job's own data dies with it.
const (
	seccompSetModeFilter       = 1
	seccompGetNotifSizes       = 3
	filterFlagNewListener      = 1 << 3
	filterFlagWaitKillableRecv = 1 << 5 // Linux 5.19: a signal never ends a receive
	retAllow                   = 0x7fff0000
	retUserNotif               = 0x7fc00000
	notifFlagContinue          = 1
	ioctlNotifRecv             = 0xc0502100
	ioctlNotifSend             = 0xc0182101
	ioctlNotifIDValid          = 0x40082102
	minKernelMajor             = 5
	minKernelMinor             = 5
	notifWorkers               = 16
)

type seccompNotifSizes struct{ Notif, Resp, Data uint16 }

// seccompNotif and seccompNotifResp are struct seccomp_notif and
// struct seccomp_notif_resp of the kernel's UAPI (80 and 24 bytes).
type seccompNotif struct {
	ID    uint64
	PID   uint32
	Flags uint32
	NR    int32
	Arch  uint32
	IP    uint64
	Args  [6]uint64
}

type seccompNotifResp struct {
	ID    uint64
	Val   int64
	Error int32
	Flags uint32
}

// filteredCalls are the system calls that go to the supervisor.
var filteredCalls = []uint32{
	unix.SYS_FSYNC, unix.SYS_FDATASYNC, unix.SYS_SYNC_FILE_RANGE,
	unix.SYS_MSYNC, unix.SYS_SYNCFS, unix.SYS_SYNC,
}

func callName(nr int32) string {
	switch uint32(nr) {
	case unix.SYS_FSYNC:
		return "fsync"
	case unix.SYS_FDATASYNC:
		return "fdatasync"
	case unix.SYS_SYNC_FILE_RANGE:
		return "sync_file_range"
	case unix.SYS_MSYNC:
		return "msync"
	case unix.SYS_SYNCFS:
		return "syncfs"
	case unix.SYS_SYNC:
		return "sync"
	}
	return strconv.Itoa(int(nr))
}

// filterProgram: allow everything but filteredCalls (and every other
// architecture's calls, which cannot name these numbers).
func filterProgram() []unix.SockFilter {
	arch := uint32(unix.AUDIT_ARCH_X86_64)
	if runtime.GOARCH == "arm64" {
		arch = unix.AUDIT_ARCH_AARCH64
	}
	const (
		ldAbs = 0x20 // BPF_LD|BPF_W|BPF_ABS
		jeq   = 0x15 // BPF_JMP|BPF_JEQ|BPF_K
		ret   = 0x06 // BPF_RET|BPF_K
	)
	n := len(filteredCalls)
	p := []unix.SockFilter{
		{Code: ldAbs, K: 4}, // seccomp_data.arch
		{Code: jeq, K: arch, Jt: 0, Jf: uint8(n + 1)},
		{Code: ldAbs, K: 0}, // seccomp_data.nr
	}
	for i, nr := range filteredCalls {
		// a match jumps over the remaining compares and the allow
		p = append(p, unix.SockFilter{Code: jeq, K: nr, Jt: uint8(n - i), Jf: 0})
	}
	return append(p, unix.SockFilter{Code: ret, K: retAllow}, unix.SockFilter{Code: ret, K: retUserNotif})
}

// kernelOK reports whether the running kernel can continue a notified call
// (Linux 5.5).
func kernelOK() (rel string, ok bool) {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return "", false
	}
	rel = unix.ByteSliceToString(u.Release[:])
	var maj, mnr int
	f := strings.FieldsFunc(rel, func(r rune) bool { return r < '0' || r > '9' })
	if len(f) < 2 {
		return rel, false
	}
	maj, _ = strconv.Atoi(f[0])
	mnr, _ = strconv.Atoi(f[1])
	return rel, maj > minKernelMajor || (maj == minKernelMajor && mnr >= minKernelMinor)
}

// installFilter installs the filter on the calling thread only and returns
// the notification fd. No TSYNC: the caller execs right after, which ends
// every other thread, so the filter covers the whole new process, and
// every child it starts inherits it.
func installFilter() (int, error) {
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return -1, fmt.Errorf("no_new_privs: %w", err)
	}
	prog := filterProgram()
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	fd, _, e := unix.Syscall(unix.SYS_SECCOMP, seccompSetModeFilter, filterFlagNewListener|filterFlagWaitKillableRecv, uintptr(unsafe.Pointer(&fprog)))
	if e == unix.EINVAL { // a kernel before 5.19: the receive loop retries instead
		fd, _, e = unix.Syscall(unix.SYS_SECCOMP, seccompSetModeFilter, filterFlagNewListener, uintptr(unsafe.Pointer(&fprog)))
	}
	if e == unix.EBUSY {
		return -1, errInheritedListener
	}
	if e != 0 {
		return -1, fmt.Errorf("seccomp: %w", e)
	}
	return int(fd), nil
}

// errInheritedListener is what seccomp(2) answers (EBUSY, the only way it
// does for SECCOMP_FILTER_FLAG_NEW_LISTENER) when a filter of the calling
// task's tree already has a notification listener: the kernel allows one
// per tree, and a listener cannot be given up or shared. It is not a fault
// of the job: the holder is a layer above kran, such as an enclosing kran
// job's own supervisor, or the host's init (measured on 2026-11-24 on a WSL2
// node: its init-systemd, the parent of systemd, holds one for every process
// of the distro, containers included). The job runs with fsync on.
var errInheritedListener = errors.New("a seccomp notification listener is already installed in this process tree by a layer above kran (the kernel allows one per tree: an enclosing kran job, or the host's init, as WSL2's does), so kran cannot install its own")

func notifSizes() (seccompNotifSizes, error) {
	var s seccompNotifSizes
	_, _, e := unix.Syscall(unix.SYS_SECCOMP, seccompGetNotifSizes, 0, uintptr(unsafe.Pointer(&s)))
	if e != 0 {
		return s, e
	}
	return s, nil
}

// NoFsync implements `kran internal nofsync [--rules R] [--quiet]
// [--trace FILE] -- argv…`: runs argv with the filter above. kran-init
// starts it as the job's user, after every root step (no_new_privs holds
// from Docker's no-new-privileges, and the filter is installed by the job's
// user, so it cannot be lifted). It stays as the job's supervisor and
// returns the job's exit code. Where the kernel cannot do it, the job runs
// with fsync on and one line on stderr says why.
func NoFsync(args []string) int {
	var rulesArg, trace string
	var quiet bool
	childFD := -1
	i := 0
loop:
	for ; i < len(args); i++ {
		switch a := args[i]; a {
		case "--rules", "--trace", "--child":
			if i+1 >= len(args) {
				return nofsyncUsage()
			}
			i++
			switch a {
			case "--rules":
				rulesArg = args[i]
			case "--trace":
				trace = args[i]
			default:
				n, err := strconv.Atoi(args[i])
				if err != nil {
					return nofsyncUsage()
				}
				childFD = n
			}
		case "--quiet":
			quiet = true
		case "--probe": // kran-init asks whether this binary serves the command
			return 0
		case "--":
			i++
			break loop
		default:
			return nofsyncUsage()
		}
	}
	argv := args[min(i, len(args)):]
	if len(argv) == 0 {
		return nofsyncUsage()
	}
	if childFD >= 0 {
		return nofsyncChild(childFD, argv)
	}
	rules, ok := parseFsyncRules(rulesArg)
	if !ok {
		return nofsyncPlain(argv, "its rules are malformed")
	}
	if rel, ok := kernelOK(); !ok {
		return nofsyncPlain(argv, fmt.Sprintf("the kernel (%s) is older than Linux %d.%d", rel, minKernelMajor, minKernelMinor))
	}
	// Checked before anything is installed: a filter whose notifications
	// nobody can read would hang every call.
	if sz, err := notifSizes(); err != nil || int(sz.Notif) != int(unsafe.Sizeof(seccompNotif{})) || int(sz.Resp) != int(unsafe.Sizeof(seccompNotifResp{})) {
		return nofsyncPlain(argv, "the kernel's notification structs differ from kran's")
	}
	return nofsyncSupervise(argv, rules, quiet, trace)
}

func nofsyncUsage() int {
	fmt.Fprintln(os.Stderr, "usage: kran internal nofsync [--rules R] [--quiet] [--trace FILE] -- argv...")
	return 2
}

// nofsyncPlain runs argv as it is, saying why fsync stays on.
func nofsyncPlain(argv []string, why string) int {
	fmt.Fprintf(os.Stderr, "kran: fsync stays on in this job: %s\n", why)
	return execArgv(argv)
}

// execArgv replaces this process with argv (the way setpriv does).
func execArgv(argv []string) int {
	p, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "kran: %s: %v\n", argv[0], err)
		if errors.Is(err, os.ErrPermission) {
			return 126
		}
		return 127
	}
	err = syscall.Exec(p, argv, os.Environ())
	fmt.Fprintf(os.Stderr, "kran: %s: %v\n", argv[0], err)
	return 126
}

// nofsyncChild runs in the process that becomes the job: installs the
// filter on its own thread, hands the notification fd to the supervisor
// over fd sock, waits for its go-ahead and execs the job.
func nofsyncChild(sock int, argv []string) int {
	runtime.LockOSThread()
	msg := []byte("ok")
	var oob []byte
	if fd, err := installFilter(); err != nil {
		msg = []byte(err.Error())
	} else {
		oob = unix.UnixRights(fd)
	}
	if err := unix.Sendmsg(sock, msg, oob, nil, 0); err != nil {
		return 125
	}
	var b [1]byte
	if n, _ := unix.Read(sock, b[:]); n != 1 { // the supervisor is gone
		return 125
	}
	unix.Close(sock)
	return execArgv(argv)
}

func nofsyncSupervise(argv []string, rules fsyncRules, quiet bool, trace string) int {
	self, err := os.Executable()
	if err != nil {
		return nofsyncPlain(argv, err.Error())
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nofsyncPlain(argv, err.Error())
	}
	parentSock := os.NewFile(uintptr(pair[0]), "nofsync-parent")
	childSock := os.NewFile(uintptr(pair[1]), "nofsync-child")
	defer parentSock.Close()
	// Pdeathsig fires when the thread that started the child ends: keep
	// this one.
	runtime.LockOSThread()
	cmd := exec.Command(self, append([]string{"internal", "nofsync", "--child", "3", "--"}, argv...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = []*os.File{childSock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		childSock.Close()
		return nofsyncPlain(argv, err.Error())
	}
	childSock.Close()

	buf := make([]byte, 512)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := unix.Recvmsg(pair[0], buf, oob, 0)
	listener := -1
	why := ""
	if err != nil || n == 0 {
		why = "the job's process did not start"
	} else if string(buf[:n]) != "ok" {
		why = string(buf[:n])
	} else if msgs, e := unix.ParseSocketControlMessage(oob[:oobn]); e != nil || len(msgs) != 1 {
		why = "no notification fd"
	} else if fds, e := unix.ParseUnixRights(&msgs[0]); e != nil || len(fds) != 1 {
		why = "no notification fd"
	} else {
		listener = fds[0]
	}
	if listener >= 0 {
		sup := &fsyncSupervisor{fd: listener, rules: rules}
		if trace != "" {
			sup.trace, _ = os.OpenFile(trace, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
		}
		for w := 0; w < notifWorkers; w++ {
			go sup.serve()
		}
	}
	if listener < 0 && strings.Contains(why, errInheritedListener.Error()) {
		// not "fsync stays on": an enclosing kran supervisor still answers
		// the job's syncs; only on a host whose own layer holds the listener
		// (WSL2's init) do they reach the disk
		fmt.Fprintf(os.Stderr, "kran: kran adds no fsync filter of its own in this job: %s; whatever that layer does with fsync still applies\n", why)
	} else if listener < 0 {
		fmt.Fprintf(os.Stderr, "kran: fsync stays on in this job: %s\n", why)
	} else if !quiet {
		fmt.Fprintln(os.Stderr, "kran: fsync is off on this node (runtime.container.fsync): fsync, fdatasync, sync_file_range, msync, syncfs and sync return 0 for the job's own files without reaching the disk, so a test that depends on durability can fail here and nowhere else; the shared caches, toolchains and home still sync")
	}
	// registered before the job may run: an earlier signal must not kill us
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	parentSock.Write([]byte{1})

	go func() {
		for s := range sigs {
			// Always: for a remote `kran run -t` job the node's `docker
			// kill --signal INT` reaches only the container's init, which
			// hands it to this process, the terminal's foreground group;
			// skipping it would drop the job's only SIGINT. A local -t job
			// may get one twice (SPEC §6.8, known limit).
			cmd.Process.Signal(s)
		}
	}()
	err = cmd.Wait()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return ee.ExitCode()
	}
	return 125
}

type fsyncSupervisor struct {
	fd    int
	rules fsyncRules
	mu    sync.Mutex
	trace *os.File
}

func (s *fsyncSupervisor) serve() {
	for {
		var n seccompNotif
		if _, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(s.fd), ioctlNotifRecv, uintptr(unsafe.Pointer(&n))); e != 0 {
			// ENOENT also means a signal ended the call of the process
			// that was waiting (seccomp_unotify(2)): never a reason to
			// stop. A worker lives as long as the job; the supervisor
			// exits when the job does. Only a closed or invalid fd ends it.
			if e == unix.EBADF || e == unix.EINVAL || e == unix.ENOTTY {
				return
			}
			time.Sleep(100 * time.Microsecond) // nothing left to receive: do not spin
			continue
		}
		resp := seccompNotifResp{ID: n.ID}
		real, what := s.decide(&n)
		if real {
			resp.Flags = notifFlagContinue
		}
		unix.Syscall(unix.SYS_IOCTL, uintptr(s.fd), ioctlNotifSend, uintptr(unsafe.Pointer(&resp)))
		s.note(&n, real, what)
	}
}

// decide says whether the call runs for real (and, for the trace, on
// what). Anything it cannot read is left to the kernel: its own error
// paths (EBADF, EINVAL on a pipe) stay as they are.
func (s *fsyncSupervisor) decide(n *seccompNotif) (real bool, what string) {
	switch uint32(n.NR) {
	case unix.SYS_SYNC:
		return false, ""
	case unix.SYS_MSYNC:
		p := mappedFile(int(n.PID), n.Args[0])
		if p == "" {
			return true, ""
		}
		return s.rules.isReal(p), p
	}
	// fsync, fdatasync, syncfs, sync_file_range: arg 0 is the fd.
	link := "/proc/" + strconv.Itoa(int(n.PID)) + "/fd/" + strconv.FormatUint(uint64(uint32(n.Args[0])), 10)
	var st unix.Stat_t
	if unix.Stat(link, &st) != nil {
		return true, ""
	}
	if f := st.Mode & unix.S_IFMT; f != unix.S_IFREG && f != unix.S_IFDIR {
		return true, "" // pipes, sockets, devices: the real call, the real errors
	}
	p, err := os.Readlink(link)
	if err != nil || !strings.HasPrefix(p, "/") {
		return true, ""
	}
	p = strings.TrimSuffix(p, " (deleted)")
	return s.rules.isReal(p), p
}

// mappedFile is the file behind the mapping of pid that holds addr, "" for
// anything else (anonymous, special, not found).
func mappedFile(pid int, addr uint64) string {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/maps")
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		fields := strings.SplitN(line, " ", 6)
		if len(fields) < 6 {
			continue
		}
		lo, hi, ok := strings.Cut(fields[0], "-")
		if !ok {
			continue
		}
		a, e1 := strconv.ParseUint(lo, 16, 64)
		b, e2 := strconv.ParseUint(hi, 16, 64)
		if e1 != nil || e2 != nil || addr < a || addr >= b {
			continue
		}
		p := strings.TrimSpace(fields[5])
		p = strings.TrimSuffix(p, " (deleted)")
		if !path.IsAbs(p) || under(p, "/dev") || under(p, "/proc") || under(p, "/sys") {
			return ""
		}
		return p
	}
	return ""
}

func (s *fsyncSupervisor) note(n *seccompNotif, real bool, what string) {
	if s.trace == nil {
		return
	}
	verdict := "skip"
	if real {
		verdict = "pass"
	}
	s.mu.Lock()
	fmt.Fprintf(s.trace, "%s %s %s\n", verdict, callName(n.NR), what)
	s.mu.Unlock()
}
