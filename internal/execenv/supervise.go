package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/oomscore"
	"github.com/hafencity-dev/kran/internal/proto"
)

// Supervise is the entry point of `kran internal supervise <job dir>`
// (SPEC §6.2). The manager starts it detached (own session; on Linux in its
// own systemd scope) so it survives the daemon. It owns the job's process
// tree, writes the output spool and the final status, enforces the lease
// and the memory cap, and exits when the job is over.
func Supervise(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: kran internal supervise <job dir>")
		return 2
	}
	dir, err := filepath.Abs(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "kran supervise:", err)
		return 2
	}
	s, err := newSupervisor(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kran supervise:", err)
		return 1
	}
	return s.run()
}

type supervisor struct {
	dir  string
	spec superSpec
	// enospc: the job's output said a disk was full (diskshort.go).
	enospc atomic.Bool
	// The disks as read while the step's files may still have been there:
	// at its first ENOSPC message and before its container was removed.
	diskMu           sync.Mutex
	atMark, atRemove *diskLook
	// lostAfter: the lease in force when it expired (LeaseTTL, or
	// HandoverTTL after a hand-over mark), for the reason.
	lostAfter atomic.Int64
	logf      func(string, ...any)
	// nativeLn serves a native job's own Docker socket; nativeNote is the
	// line the job's stderr gets when it could not (nativeproxy.go).
	nativeLn   net.Listener
	nativeNote string
	lockF      *os.File
	spool      *spoolWriter
	evMu       sync.Mutex
	evF        *os.File
	ln         net.Listener
	cg         *jobCgroup

	mu         sync.Mutex
	cmd        *exec.Cmd     // running step, nil between steps
	exited     chan struct{} // closed when cmd has been waited for
	pgid       int
	ptmx       *os.File // job terminal (TTY jobs), created before the job starts
	ptySlave   *os.File
	stdinR     *os.File // job stdin pipe (Stdin jobs), created before the job starts
	stdinW     *os.File
	stdinEOF   bool
	container  string // container of the running step (docker)
	killReason string // "lost" | "canceled" | "oom"; first wins
	killing    bool
	sent       map[string]bool // signals passed on to the job on request (job.signal)

	statMu  sync.Mutex
	peakMem int64
	// needPeak is the most of it the kernel could not take back (page
	// cache left out where the runtime tells it apart): the job's need,
	// proto.Usage.PeakMem. peakMem, with page cache, judges a cap hit.
	needPeak int64
	// cacheSplit: a sample told page cache apart (a container whose engine
	// reports the file LRUs, a cgroup with file pages): only then is
	// needPeak the job's need; otherwise PeakMem stays the exact peak.
	cacheSplit bool
	// The job's own tmpfs as last read (tmpfs.go).
	tmpfs   tmpfsReading
	tmpfsWG sync.WaitGroup
	// ageStart is the job's first reading; memAge the most live memory per
	// age bucket since (proto.Usage.MemByAge). Setup included: the booking
	// covers the whole job, and its age is counted from its first reading.
	ageStart time.Time
	memAge   []int64
	// The kernel's OOM counters of the running container's cgroup on a
	// Linux host (oomevents.go), read with every sample: ctrCgName is the
	// container they belong to ("" before the first read), ctrCgDir its
	// cgroup ("" where it is not on this kernel), ctrEvents the last read.
	ctrCgName string
	ctrCgDir  string
	ctrEvents memEvents
	ctrStop   chan struct{} // ends the watch of ctrCgDir (oomwatch_linux.go)
	// ctrTriedName, ctrTries: how often its cgroup was looked for.
	ctrTriedName string
	ctrTries     int
	// largest: at the last sample a native job used the most memory of the
	// jobs in its slice (oomevents.go largestInSlice).
	largest  bool
	treeCPU  float64 // last sampled CPU seconds of the tree (pgid/docker)
	lastCPU  float64
	lastTime time.Time
	api      *dockerAPI // container jobs: stats probe
	// created reads the containers a container job created through kran's
	// proxy (created.go); the sampling goroutine's alone, nil until used.
	created *createdReader

	sampleStop chan struct{} // nil until the sampler runs
	sampleDone chan struct{}
	stopOnce   sync.Once
	closeOnce  sync.Once
}

const (
	killLost     = "lost"
	killCanceled = "canceled"
	killOOM      = "oom"
)

func newSupervisor(dir string) (*supervisor, error) {
	s := &supervisor{dir: dir}
	if err := readJSON(filepath.Join(dir, fileSpec), &s.spec); err != nil {
		return nil, fmt.Errorf("read job spec: %w", err)
	}
	if s.spec.LeaseTTL <= 0 {
		s.spec.LeaseTTL = LeaseTTL
	}
	if s.spec.HandoverTTL <= 0 {
		s.spec.HandoverTTL = HandoverTTL
	}
	if s.spec.KillGrace <= 0 {
		s.spec.KillGrace = 5 * time.Second
	}
	if s.spec.SampleEvery <= 0 {
		s.spec.SampleEvery = time.Second
	}
	lg := log.New(os.Stderr, "", log.LstdFlags|log.Lmicroseconds)
	s.logf = func(f string, a ...any) { lg.Printf("job %s: "+f, append([]any{s.spec.JobID}, a...)...) }
	return s, nil
}

func (s *supervisor) run() int {
	f, err := os.OpenFile(filepath.Join(s.dir, fileLock), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		s.logf("lock: %v", err)
		return 1
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		s.logf("another supervisor owns this job: %v", err)
		return 1
	}
	s.lockF = f // held until the process exits
	// The env now lives in this process only; a reattach needs none of it.
	if err := writeJSONAtomic(filepath.Join(s.dir, fileSpec), s.spec.redacted()); err != nil {
		s.logf("redact spec: %v", err)
	}

	signal.Ignore(syscall.SIGHUP)
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for range sigs {
			s.terminate(killCanceled, s.spec.KillGrace)
		}
	}()

	if s.spec.Nice > 0 {
		unix.Setpriority(unix.PRIO_PROCESS, 0, s.spec.Nice)
	}
	if s.spec.Cgroup && s.spec.Docker == nil {
		if cg, err := setupJobCgroup(s.spec.Scope, s.spec.MemMax); err != nil {
			s.logf("cgroup setup failed, using process groups: %v", err)
		} else {
			s.cg = cg
			defer cg.close()
		}
	}
	exit := proto.Exit{JobID: s.spec.JobID, Node: s.spec.Node}
	if err := s.open(); err != nil {
		s.logf("%v", err)
		exit.State, exit.Code, exit.BeforeStart = proto.JobInfraErr, proto.ExitInfra, true
		exit.Reason = fmt.Sprintf("kran could not start the job on %s: %v", s.spec.Node, err)
		s.writeStatus(exit)
		return 1
	}
	defer s.closeAll()
	if err := s.prepareStdio(); err != nil {
		exit.State, exit.Code, exit.BeforeStart = proto.JobInfraErr, proto.ExitInfra, true
		exit.Reason = fmt.Sprintf("kran could not start the job on %s: %v", s.spec.Node, err)
		s.writeStatus(exit)
		return 1
	}

	s.nativeNote = s.startNativeDocker()
	if s.nativeLn != nil {
		defer s.nativeLn.Close()
	}
	ev := event{Ev: "ready", PID: os.Getpid()}
	if s.cg != nil {
		ev.Cgroup = filepath.Dir(s.cg.dir)
	}
	s.event(ev)
	go s.watchLease()
	s.sampleStop, s.sampleDone = make(chan struct{}), make(chan struct{})
	go s.sample()

	var usage proto.Usage
	if st := s.spec.Setup; st != nil {
		s.event(event{Ev: "phase", State: proto.JobSetup, Message: "running setup: " + st.Run})
		t0 := time.Now()
		res := s.runStep(true)
		usage.SetupSeconds = time.Since(t0).Seconds()
		if res.code != 0 || res.err != nil || s.reason() != "" {
			exit = s.setupExit(res)
			exit.Usage = usage
			s.endJobContainers() // the setup ended the job
			s.writeStatus(exit)
			return 0
		}
		if st.KeyFile != "" {
			if err := writeFileAtomic(st.KeyFile, []byte(st.Key+"\n"), 0o600); err != nil {
				s.logf("record setup key: %v", err)
			}
		}
		s.resetPeak()
		// The origin may have given up on the job while the setup ran (its
		// daemon or ours died, the link was cut) and may run it elsewhere
		// now. Start the command only after a heartbeat newer than the
		// setup; without one the lease expires and the job ends before
		// its command ran, so it never runs twice.
		if !s.awaitRenewal(time.Now()) {
			exit = s.setupExit(stepResult{code: proto.ExitSignalBase + int(syscall.SIGTERM)})
			exit.Usage = usage
			s.endJobContainers()
			s.writeStatus(exit)
			return 0
		}
	}
	t0 := time.Now()
	res := s.runStep(false)
	usage.WallSeconds = time.Since(t0).Seconds()
	exit = s.mainExit(res)
	usage.CPUSeconds, usage.PeakMem = res.cpu, res.peak
	if res.need > 0 {
		// What the job needs: its peak without page cache the kernel can
		// take back (SPEC §6.3, §6.6); the reading with it is kept beside.
		usage.PeakMem, usage.PeakMemCache = res.need, res.peak
	}
	usage.TmpfsPeak = s.tmpfsPeak()
	usage.MemByAge = s.memByAge()
	exit.Usage = usage
	// Once, at the job's end: a foreground container a passing setup left
	// for the main command lives until then (review F-3).
	s.endJobContainers()
	s.writeStatus(exit)
	return 0
}

func (s *supervisor) open() error {
	var err error
	if s.spool, err = openSpool(filepath.Join(s.dir, fileOut)); err != nil {
		return fmt.Errorf("output spool: %w", err)
	}
	if s.evF, err = os.OpenFile(filepath.Join(s.dir, fileEvents), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); err != nil {
		return fmt.Errorf("events: %w", err)
	}
	if s.spec.CtlPath != "" {
		if err := privateDir(filepath.Dir(s.spec.CtlPath)); err != nil {
			return fmt.Errorf("control socket dir: %w", err)
		}
		os.Remove(s.spec.CtlPath)
		if s.ln, err = net.Listen("unix", s.spec.CtlPath); err != nil {
			return fmt.Errorf("control socket: %w", err)
		}
		os.Chmod(s.spec.CtlPath, 0o600)
		go s.serveCtl()
	}
	return nil
}

// prepareStdio creates the job's terminal or stdin pipe before reporting
// ready, so input and resizes sent right after Start are never lost: they
// wait in the pipe or the terminal until the command reads them.
func (s *supervisor) prepareStdio() error {
	switch {
	case s.spec.TTY != nil:
		m, t, err := pty.Open()
		if err != nil {
			return fmt.Errorf("pty: %w", err)
		}
		pty.Setsize(m, &pty.Winsize{Rows: s.spec.TTY.Rows, Cols: s.spec.TTY.Cols})
		s.ptmx, s.ptySlave = m, t
	case s.spec.Stdin:
		r, w, err := os.Pipe()
		if err != nil {
			return fmt.Errorf("stdin pipe: %w", err)
		}
		s.stdinR, s.stdinW = r, w
	}
	return nil
}

// stopSampling ends the sampler and waits until it wrote its last file.
func (s *supervisor) stopSampling() {
	s.stopOnce.Do(func() {
		if s.sampleStop != nil {
			close(s.sampleStop)
			<-s.sampleDone
		}
	})
}

func (s *supervisor) closeAll() { s.closeOnce.Do(s.closeFiles) }

func (s *supervisor) closeFiles() {
	if s.ln != nil {
		s.ln.Close()
		os.Remove(s.spec.CtlPath)
	}
	if s.spool != nil {
		s.spool.Close()
	}
	if s.evF != nil {
		s.evF.Close()
	}
	os.RemoveAll(filepath.Join(s.dir, dirTmp))
}

func (s *supervisor) event(e event) {
	e.Time = time.Now().UTC()
	b, _ := json.Marshal(e)
	s.evMu.Lock()
	defer s.evMu.Unlock()
	if s.evF != nil {
		s.evF.Write(append(b, '\n'))
	}
}

// writeStatus is the supervisor's last write to the job dir: once the
// status exists, readers may treat the job dir as final (and tests may
// delete it), so sampling stops, files close and the per-job tmp goes
// first.
func (s *supervisor) writeStatus(exit proto.Exit) {
	s.stopSampling()
	s.event(event{Ev: "exit", State: exit.State, Message: exit.Reason})
	s.logf("ended: state=%s code=%d %s", exit.State, exit.Code, exit.Reason)
	s.closeAll()
	if err := writeJSONAtomic(filepath.Join(s.dir, fileStatus), exit); err != nil {
		s.logf("write status: %v", err)
	}
}

func (s *supervisor) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.killReason
}

// stepResult is how one step (setup or main command) ended.
type stepResult struct {
	code   int
	signal string
	err    error // the step could not be started
	oom    bool
	cpu    float64
	peak   int64
	// need is the most of peak the kernel could not take back (sampled,
	// page cache left out; 0 without a sample): proto.Usage.PeakMem.
	need int64
	// peakSeen: peak is the job's own measured use (cgroup memory.peak,
	// docker stats or the process-tree sampler), not only the rusage of
	// the process kran waited for (the docker CLI for a container job).
	peakSeen bool
	// oomWhy: what the job cgroup's OOM counters say about an OOM end
	// (oomevents.go); oomUnknown without a reading.
	oomWhy     oomWhy
	notStarted bool   // container never started (docker reports why)
	detail     string // runtime's own explanation
}

// runStep runs the setup (setup=true) or the main command to completion.
func (s *supervisor) runStep(setup bool) stepResult {
	if s.reason() != "" {
		return stepResult{code: proto.ExitInfra, err: errors.New("job was stopped before it started")}
	}
	s.forgetDiskLooks()
	cmd, name, err := s.buildCmd(setup)
	if err != nil {
		return startFailure(err)
	}
	tty := !setup && s.ptySlave != nil
	// Output reaches the spool only after the running event is written,
	// so whoever reads the spool learns that the command started before
	// seeing its first byte (the origin decides fallback by that).
	gate := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	if setup {
		openGate()
	}
	defer openGate()
	var (
		readers  sync.WaitGroup
		closers  []*os.File
		cgBefore cgUsage
	)
	attr := &syscall.SysProcAttr{Setsid: true}
	if tty {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = s.ptySlave, s.ptySlave, s.ptySlave
		attr.Setctty = true
		attr.Ctty = 0
		closers = append(closers, s.ptySlave)
	} else {
		outR, outW, err := os.Pipe()
		if err != nil {
			return startFailure(err)
		}
		errR, errW, err := os.Pipe()
		if err != nil {
			return startFailure(err)
		}
		cmd.Stdout, cmd.Stderr = outW, errW
		closers = append(closers, outW, errW)
		readers.Add(2)
		go s.pump(&readers, outR, proto.FrameStdout, true, gate)
		go s.pump(&readers, errR, proto.FrameStderr, true, gate)
		if !setup && s.stdinR != nil {
			cmd.Stdin = s.stdinR
			closers = append(closers, s.stdinR)
		}
	}
	cmd.SysProcAttr = attr
	if s.cg != nil {
		cgBefore = s.cg.usage()
	}
	if !setup && name != "" {
		// Before the container runs: the watch retries until it does, so a
		// job that ends in a fraction of a second is read too.
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		s.watchTmpfs(name, stopWatch)
	}
	err = s.startCmd(cmd)
	if score, ok := oomscore.For(s.spec.Borrower, s.spec.LendsMem, s.spec.Kept, s.spec.NodeLendsMem); err == nil && ok && s.spec.Docker == nil {
		// A native job on lent memory goes first in the kernel's kill
		// order, one that may lend memory after every other kran job
		// (SPEC §6.3); what it starts inherits the score. Should it fail,
		// the job runs with the score it inherited.
		_ = oomscore.Raise(cmd.Process.Pid, score)
	}
	for _, c := range closers {
		c.Close()
	}
	if !setup {
		s.mu.Lock()
		s.ptySlave, s.stdinR = nil, nil
		s.mu.Unlock()
	}
	if err != nil {
		openGate()
		readers.Wait()
		return startFailure(err)
	}
	if tty {
		readers.Add(1)
		go s.pump(&readers, s.ptmx, proto.FrameStdout, false, gate)
	}
	exited := make(chan struct{})
	s.mu.Lock()
	s.cmd, s.exited, s.pgid, s.container = cmd, exited, cmd.Process.Pid, name
	killing := s.killReason != ""
	s.mu.Unlock()
	if killing {
		go s.killTree(0)
	}
	if !setup {
		s.event(event{Ev: "phase", State: proto.JobRunning, PID: cmd.Process.Pid, Container: name})
	}
	openGate()
	if !setup && s.nativeNote != "" {
		s.spool.write(proto.FrameStderr, []byte(s.nativeNote))
	}

	werr := cmd.Wait()
	close(exited)
	res := stepResult{}
	if ps := cmd.ProcessState; ps != nil {
		if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
			switch {
			case ws.Exited():
				res.code = ws.ExitStatus()
			case ws.Signaled():
				res.code = proto.ExitSignalBase + int(ws.Signal())
				res.signal = sigName(ws.Signal())
			}
		}
		if ru, ok := ps.SysUsage().(*syscall.Rusage); ok {
			res.cpu = tvSeconds(ru.Utime) + tvSeconds(ru.Stime)
			res.peak = maxRSS(ru)
		}
	} else if werr != nil {
		res.err = werr
		res.code = proto.ExitInfra
	}

	// The step is over: whatever it left running (background daemons,
	// setsid escapees) goes too, as a systemd scope stop would do.
	s.killLeftovers(cmd.Process.Pid)
	if name != "" {
		s.dockerFinish(name, &res)
	}
	if !waitTimeout(&readers, 3*time.Second) {
		s.logf("output still open after the job ended; closing")
	}
	s.mu.Lock()
	s.cmd, s.container = nil, ""
	var ptmx *os.File
	if !setup {
		if s.stdinW != nil {
			s.stdinW.Close()
			s.stdinW = nil
		}
		ptmx, s.ptmx = s.ptmx, nil
	}
	s.mu.Unlock()
	if ptmx != nil {
		ptmx.Close()
	}

	switch {
	case s.cg != nil:
		u := s.cg.usage()
		res.cpu = u.cpu - cgBefore.cpu
		res.peak = max(u.peak, s.sampledPeak())
		res.peakSeen = res.peak > 0
		if u.oomKills > cgBefore.oomKills {
			res.oom = true
		}
		res.oomWhy = oomWhyOf(cgBefore.events, u.events)
	case name != "":
		res.oomWhy = s.containerOOMWhy(name)
		res.peakSeen = s.sampledPeak() > 0
		res.peak = max(res.peak, s.sampledPeak())
		res.cpu = max(res.cpu, s.sampledCPU())
	default:
		res.peakSeen = s.sampledPeak() > 0
		res.peak = max(res.peak, s.sampledPeak())
		res.cpu = max(res.cpu, s.sampledCPU())
	}
	if s.reason() == killOOM {
		res.oom = true
	}
	res.need = s.sampledNeed()
	return res
}

func startFailure(err error) stepResult {
	code := proto.ExitInfra
	switch {
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOENT):
		code = proto.ExitNotFound
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.ENOEXEC):
		code = proto.ExitNotExec
	}
	return stepResult{code: code, err: err}
}

func (s *supervisor) buildCmd(setup bool) (*exec.Cmd, string, error) {
	if d := s.spec.Docker; d != nil {
		args, name := d.RunArgs, d.Name
		if setup {
			args, name = d.SetupArgs, d.SetupName
		}
		cmd := &exec.Cmd{Path: d.CLI, Args: append([]string{d.CLI}, args...), Env: d.Env, Dir: "/"}
		return cmd, name, nil
	}
	argv, dir := s.spec.Argv, s.spec.Dir
	if setup {
		argv, dir = s.spec.Setup.Argv, s.spec.Setup.Dir
	}
	if len(argv) == 0 {
		return nil, "", errors.New("empty command")
	}
	path, err := lookPathEnv(argv[0], envGet(s.spec.Env, "PATH"), dir)
	if err != nil {
		return nil, "", err
	}
	return &exec.Cmd{Path: path, Args: argv, Env: s.spec.Env, Dir: dir}, "", nil
}

// pump copies one output stream into the spool until EOF (EIO on a pty
// whose last slave closed). Pipes are closed here; the pty master is
// closed by runStep because stdin and resize use it too.
func (s *supervisor) pump(wg *sync.WaitGroup, r *os.File, t proto.FrameType, closeAtEOF bool, gate <-chan struct{}) {
	defer wg.Done()
	buf := make([]byte, spoolChunk)
	var sc enospcScan
	marked := false // this stream had its first mark
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if s.spec.Tmpfs > 0 || !marked {
				if lines, found := sc.lines(buf[:n]); found {
					marked = true
					// Before the flag: who sees it finds the reading.
					s.lookAtMark()
					s.enospc.Store(true)
					s.noteEnospc(lines)
				}
			}
			<-gate
			if werr := s.spool.write(t, buf[:n]); werr != nil {
				s.logf("spool write: %v", werr)
			}
		}
		if err != nil {
			if closeAtEOF {
				r.Close()
			}
			return
		}
	}
}

func waitTimeout(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// terminate stops the job tree: SIGTERM, then SIGKILL after grace.
func (s *supervisor) terminate(reason string, grace time.Duration) {
	s.mu.Lock()
	if s.killReason == "" {
		s.killReason = reason
	}
	already := s.killing
	s.killing = true
	running := s.cmd != nil
	s.mu.Unlock()
	if running && (!already || grace == 0) {
		go s.killTree(grace)
	}
}

func (s *supervisor) killTree(grace time.Duration) {
	s.mu.Lock()
	cmd, exited, pgid, container := s.cmd, s.exited, s.pgid, s.container
	s.mu.Unlock()
	if cmd == nil {
		return
	}
	done := func() bool {
		select {
		case <-exited:
			return true
		default:
			return false
		}
	}
	switch {
	case container != "":
		if grace > 0 {
			s.docker("kill", "--signal", "TERM", container)
			waitUntil(done, grace)
		}
		s.docker("kill", container)
		waitUntil(done, 5*time.Second)
		syscall.Kill(-pgid, syscall.SIGKILL) // the docker CLI itself
	case s.cg != nil:
		if grace > 0 {
			s.cg.signal(syscall.SIGTERM)
			waitUntil(func() bool { return !s.cg.populated() }, grace)
		}
		s.cg.kill(5 * time.Second)
	default:
		if grace > 0 {
			syscall.Kill(-pgid, syscall.SIGTERM)
			ps := jobProcs(pgid, pgid, s.spec.JobID, true)
			signalProcs(ps, syscall.SIGTERM)
			waitUntil(func() bool { return !anyAlive(ps) }, grace)
		}
		s.sweepKill(pgid)
	}
}

// anyAlive reports whether any of ps still runs (cheap: one kill(0) each,
// unlike a fresh process-table sweep).
func anyAlive(ps []procInfo) bool {
	for _, p := range ps {
		if alive(p.pid) {
			return true
		}
	}
	return false
}

// sweepKill SIGKILLs the job tree repeatedly until nothing is left (a
// forking process can spawn children between our listing and the kill).
func (s *supervisor) sweepKill(pgid int) {
	for i := 0; i < 20; i++ {
		syscall.Kill(-pgid, syscall.SIGKILL)
		ps := jobProcs(pgid, pgid, s.spec.JobID, true)
		if len(ps) == 0 {
			return
		}
		signalProcs(ps, syscall.SIGKILL)
		time.Sleep(50 * time.Millisecond)
	}
}

// killLeftovers runs after a step's main process exited.
func (s *supervisor) killLeftovers(pgid int) {
	switch {
	case s.cg != nil:
		if s.cg.populated() {
			s.cg.signal(syscall.SIGTERM)
			waitUntil(func() bool { return !s.cg.populated() }, time.Second)
			s.cg.kill(5 * time.Second)
		}
	default:
		ps := jobProcs(pgid, pgid, s.spec.JobID, true)
		if len(ps) == 0 {
			return
		}
		syscall.Kill(-pgid, syscall.SIGTERM)
		signalProcs(ps, syscall.SIGTERM)
		waitUntil(func() bool { return !anyAlive(ps) }, time.Second)
		s.sweepKill(pgid)
	}
}

func waitUntil(cond func() bool, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// awaitRenewal waits until the lease is renewed after `after`; false when
// the job was stopped first (lease expired or canceled).
func (s *supervisor) awaitRenewal(after time.Time) bool {
	path := filepath.Join(s.dir, fileLease)
	for s.reason() == "" {
		if fi, err := os.Stat(path); err == nil && fi.ModTime().After(after) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// watchLease ends the job when the daemon stopped renewing the lease
// (origin gone, network cut, daemon dead and not restarted).
//
// A daemon that stops on purpose marks the job (fileHandover): a mark this
// supervisor sees after the last renewal extends the lease to HandoverTTL
// from when it saw the mark, so a restart that takes longer than LeaseTTL
// does not kill the job. A renewal after the mark returns the lease to
// LeaseTTL: the origin is back.
func (s *supervisor) watchLease() {
	every := min(time.Second, s.spec.LeaseTTL/5)
	path := filepath.Join(s.dir, fileLease)
	mark := filepath.Join(s.dir, fileHandover)
	// A renewal is a change of the mtime, timed with this process's
	// monotonic clock: the wall-clock age of the file means nothing once
	// the clock is stepped (forward: every job looks expired; back: an
	// abandoned job lives until the clock catches up). The same goes for
	// the mark.
	var seen, markSeen time.Time
	renewed := time.Now()
	var held time.Time // when this supervisor saw the mark in force; zero: none
	for {
		time.Sleep(every)
		fi, err := os.Stat(path)
		if err == nil && !fi.ModTime().Equal(seen) {
			seen, renewed = fi.ModTime(), time.Now()
		}
		// The mark is read after the lease: seen in the same pass as a
		// renewal, it is taken to be the later (never the shorter lease).
		if mi, merr := os.Stat(mark); !s.spec.NoHandover && merr == nil && !mi.ModTime().Equal(markSeen) {
			markSeen, held = mi.ModTime(), time.Now()
		}
		ttl, since := s.spec.LeaseTTL, renewed
		if !held.IsZero() && !held.Before(renewed) {
			ttl, since = s.spec.HandoverTTL, held
		}
		if err != nil || time.Since(since) > ttl {
			s.lostAfter.Store(int64(ttl))
			s.logf("lease expired (no heartbeat for %s); stopping the job", ttl)
			s.terminate(killLost, s.spec.KillGrace)
			return
		}
	}
}

// capSampleEvery is how often a native job without a cgroup is measured
// against its memory cap.
const capSampleEvery = 200 * time.Millisecond

// sample records live usage once per SampleEvery, tracks the peak and, for
// native jobs without a cgroup, enforces the memory cap.
func (s *supervisor) sample() {
	defer close(s.sampleDone)
	every := s.spec.SampleEvery
	if s.cg == nil && s.spec.Docker == nil && s.spec.MemMax > 0 && every > capSampleEvery {
		// Without a cgroup or a container the cap is enforced only here
		// (native jobs on macOS): sample often enough to stop a job before
		// it takes the machine's memory.
		every = capSampleEvery
	}
	for {
		select {
		case <-s.sampleStop:
			return
		case <-time.After(every):
		}
		s.mu.Lock()
		cmd, pgid, container := s.cmd, s.pgid, s.container
		s.mu.Unlock()
		if cmd == nil {
			continue
		}
		var mem int64
		var cpu float64
		cache := int64(0) // page cache in mem: peak, not live use
		split := false    // this sample told page cache apart
		// What the containers the job created use: in its live reading for
		// the books, not in its peak, need or memory by age (created.go).
		var createdMem int64
		var createdCPUs float64
		var ownAt time.Time
		switch {
		case container != "":
			s.readContainerEvents(container)
			st, ok := s.dockerStats(container)
			if !ok {
				continue
			}
			mem, cpu, cache = st.mem, st.cpu, st.mem-st.need
			split = st.split
			// The job's own rate is timed by its own read, not after the
			// reads of its containers.
			ownAt = time.Now()
			createdMem, createdCPUs = s.createdUse(ownAt)
		case s.cg != nil:
			u := s.cg.usage()
			mem, cpu, cache = u.mem, u.cpu, min(u.file, u.mem)
			split = u.file > 0
			largest := largestInSlice(filepath.Dir(s.cg.dir))
			s.statMu.Lock()
			s.largest = largest
			s.statMu.Unlock()
		default:
			mem, cpu = treeUsage(jobProcs(pgid, pgid, s.spec.JobID, false))
			if s.spec.MemMax > 0 && mem > s.spec.MemMax {
				s.logf("memory %d exceeds cap %d; killing the job", mem, s.spec.MemMax)
				s.terminate(killOOM, 0)
			}
		}
		now := time.Now()
		if !ownAt.IsZero() {
			now = ownAt
		}
		s.statMu.Lock()
		s.peakMem = max(s.peakMem, mem)
		s.needPeak = max(s.needPeak, mem-cache)
		s.cacheSplit = s.cacheSplit || split
		s.treeCPU = max(s.treeCPU, cpu)
		rate := 0.0
		if !s.lastTime.IsZero() && cpu >= s.lastCPU {
			rate = (cpu - s.lastCPU) / now.Sub(s.lastTime).Seconds()
		}
		s.lastCPU, s.lastTime = cpu, now
		s.statMu.Unlock()
		// Live use for the books (SPEC §6.3) leaves out page cache the
		// kernel can give back; the peak above keeps it, as memory.peak does.
		s.recordAge(now, mem-cache)
		writeJSONAtomic(filepath.Join(s.dir, fileLive), liveSample{Time: now.UTC(), CPUs: rate + createdCPUs, Mem: mem - cache + createdMem, Created: s.created != nil && s.created.measures(now)})
	}
}

// readContainerEvents reads the OOM counters of the running container's
// cgroup where it is on this kernel (a Linux host's Docker), once per
// sample: the cgroup goes with the container, so the last read before its
// end is what the end is judged by (oomevents.go).
func (s *supervisor) readContainerEvents(name string) {
	s.statMu.Lock()
	known := s.ctrCgName == name
	dir := s.ctrCgDir
	s.statMu.Unlock()
	if !known {
		if runtime.GOOS != "linux" {
			return
		}
		s.statMu.Lock()
		if s.ctrTriedName != name {
			s.ctrTriedName, s.ctrTries = name, 0
		}
		given := s.ctrTries >= 5
		s.statMu.Unlock()
		if given {
			return // it exists, but not on this kernel: its counters cannot be read
		}
		id := s.containerID(name)
		if id == "" {
			return // not created yet: the next sample looks again
		}
		dir = containerCgroupDir(cgroupRootDir, id)
		if dir == "" {
			s.statMu.Lock()
			s.ctrTries++
			s.statMu.Unlock()
			return
		}
		stop := make(chan struct{})
		s.statMu.Lock()
		if s.ctrStop != nil {
			close(s.ctrStop)
		}
		s.ctrCgName, s.ctrCgDir, s.ctrEvents, s.ctrStop = name, dir, memEvents{}, stop
		s.statMu.Unlock()
		// Read at once when the kernel changes the counters, not only at
		// the next sample.
		watchMemEvents(dir, func() { s.storeContainerEvents(name, dir) }, stop)
	}
	s.storeContainerEvents(name, dir)
}

// storeContainerEvents reads dir's counters for container name; a read
// after the cgroup went keeps the last.
func (s *supervisor) storeContainerEvents(name, dir string) {
	ev := readMemEvents(dir)
	if !ev.ok {
		return
	}
	s.statMu.Lock()
	if s.ctrCgName == name && (ev.oom >= s.ctrEvents.oom && ev.kill >= s.ctrEvents.kill) {
		s.ctrEvents = ev
	}
	s.statMu.Unlock()
}

// containerID is the container's full ID, from the Docker API where the
// supervisor has it (no process to fork on a loaded machine), else the CLI.
func (s *supervisor) containerID(name string) string {
	if d := s.spec.Docker; d != nil && d.API != "" {
		s.statMu.Lock()
		if s.api == nil {
			s.api = newDockerAPI(d.API)
		}
		api := s.api
		s.statMu.Unlock()
		var v struct{ Id string }
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if api.get(ctx, "/containers/"+url.PathEscape(name)+"/json", &v) == nil && v.Id != "" {
			return v.Id
		}
	}
	if out, err := s.docker("inspect", "--format", "{{.Id}}", name); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func (s *supervisor) wasLargest() bool {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return s.largest
}

// containerOOMWhy is what the counters of container name say: its cgroup
// starts at zero, so a read is compared with zero.
func (s *supervisor) containerOOMWhy(name string) oomWhy {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	if s.ctrCgName != name {
		return oomUnknown
	}
	return oomWhyOf(memEvents{ok: true}, s.ctrEvents)
}

// recordAge keeps a live reading in its age bucket (Usage.MemByAge).
func (s *supervisor) recordAge(now time.Time, live int64) {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	if s.ageStart.IsZero() {
		s.ageStart = now
	}
	s.memAge = addMemByAge(s.memAge, now.Sub(s.ageStart), live)
}

// addMemByAge records live at age in curve (one entry per bucket reached):
// a bucket the readings skipped (a stall) gets the figure of the one
// before it.
func addMemByAge(curve []int64, age time.Duration, live int64) []int64 {
	b := proto.MemAgeBucket(age)
	for len(curve) < b { // skipped buckets
		prev := int64(0)
		if n := len(curve); n > 0 {
			prev = curve[n-1]
		}
		curve = append(curve, prev)
	}
	if len(curve) == b {
		curve = append(curve, live)
	}
	curve[b] = max(curve[b], live)
	return curve
}

func (s *supervisor) memByAge() []int64 {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return append([]int64(nil), s.memAge...)
}

func (s *supervisor) sampledPeak() int64 {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return s.peakMem
}

// sampledNeed is the job's sampled need, 0 where no sample told page cache
// apart (then the exact peak stands as its need).
func (s *supervisor) sampledNeed() int64 {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	if !s.cacheSplit {
		return 0
	}
	return s.needPeak
}

func (s *supervisor) sampledCPU() float64 {
	s.statMu.Lock()
	defer s.statMu.Unlock()
	return s.treeCPU
}

// resetPeak forgets the setup's usage so the command's own peak is learned.
func (s *supervisor) resetPeak() {
	s.statMu.Lock()
	s.peakMem, s.needPeak, s.cacheSplit, s.treeCPU, s.lastCPU, s.lastTime = 0, 0, false, 0, 0, time.Time{}
	s.statMu.Unlock()
	if s.cg != nil {
		// Linux 6.12+ resets memory.peak on write; older kernels refuse.
		os.WriteFile(filepath.Join(s.cg.dir, "memory.peak"), []byte("reset"), 0)
	}
}

func (s *supervisor) setupExit(res stepResult) proto.Exit {
	exit := proto.Exit{JobID: s.spec.JobID, Node: s.spec.Node, BeforeStart: true, Code: proto.ExitInfra, State: proto.JobInfraErr}
	switch r := s.reason(); {
	case r == killLost:
		exit.State = proto.JobLost
		exit.Reason = s.lostReason()
	case r == killCanceled:
		exit.State = proto.JobCanceled
		exit.Code = res.code
		exit.Reason = "canceled during setup"
	case res.oom && s.spec.MemMax > 0 && s.spec.RuntimeMem > 0 && s.spec.MemMax >= s.spec.RuntimeMem:
		exit.Reason = fmt.Sprintf("the kernel's out-of-memory killer ended setup `%s` on %s: %s ran out of memory as a whole, not the job's own cap (its %s cap is more than the %s it has)",
			s.spec.Setup.Run, s.spec.Node, s.memWhere(), fmtGiB(s.spec.MemMax), fmtGiB(s.spec.RuntimeMem))
	case res.oom && s.spec.MemMax > 0:
		exit.Reason = fmt.Sprintf("setup `%s` hit the job's %s memory cap on %s (%s)", s.spec.Setup.Run, fmtGiB(s.spec.MemMax), s.spec.Node, s.capSource())
		exit.OwnCap = true
	case res.oom:
		exit.Reason = fmt.Sprintf("the kernel's out-of-memory killer ended setup `%s` on %s: %s ran out of memory (the job has no memory cap of its own)",
			s.spec.Setup.Run, s.spec.Node, s.memWhere())
	case res.err != nil:
		exit.Reason = fmt.Sprintf("setup `%s` could not start on %s: %v", s.spec.Setup.Run, s.spec.Node, res.err)
	default:
		exit.Reason = fmt.Sprintf("setup `%s` failed with exit code %d on %s", s.spec.Setup.Run, res.code, s.spec.Node)
		if res.detail != "" {
			exit.Reason += ": " + res.detail
		}
	}
	return exit
}

func (s *supervisor) mainExit(res stepResult) proto.Exit {
	exit := proto.Exit{JobID: s.spec.JobID, Node: s.spec.Node, Code: res.code, Signal: res.signal}
	switch r := s.reason(); {
	case r == killLost:
		exit.State, exit.Code = proto.JobLost, proto.ExitInfra
		exit.Reason = s.lostReason()
	case res.oom && s.spec.MemMax > 0:
		exit.State = proto.JobFailed
		if exit.Code == 0 || exit.Code == proto.ExitInfra {
			exit.Code = proto.ExitSignalBase + int(syscall.SIGKILL)
		}
		exit.Signal = "KILL"
		if r != killOOM && s.spec.Borrower && !(res.peakSeen && res.peak >= s.spec.MemMax*9/10) {
			exit.Reason, exit.Evicted = s.borrowedReason(), true
			break
		}
		if r != killOOM && s.spec.RuntimeMem > 0 && s.spec.MemMax >= s.spec.RuntimeMem {
			// A cap at or above all the memory of the kernel the job runs
			// on can never be reached first: the machine or its VM ran out.
			exit.Reason = s.runtimeOOMReason(res, fmt.Sprintf("its %s cap is more than the %s %s has", fmtGiB(s.spec.MemMax), fmtGiB(s.spec.RuntimeMem), s.memWhere()))
			exit.Evicted, exit.RuntimeOOM = true, true
			break
		}
		if r != killOOM && res.oomWhy == oomWider {
			// The kernel's own counters: an OOM kill in the job's cgroup
			// without a hit of its limit. The machine or its VM ran out.
			exit.Reason = s.runtimeOOMReason(res, "the kernel's counters show no hit of its "+fmtGiB(s.spec.MemMax)+" cap")
			exit.Evicted, exit.RuntimeOOM = true, true
			break
		}
		if r != killOOM && res.oomWhy == oomUnknown && res.peakSeen && res.peak < s.spec.MemMax/2 {
			// No counters to read (a container in a Mac's VM): killed far
			// below its cap, most likely by a full VM or host, though a
			// jump to the cap between two samples looks the same. The
			// wording and the exit stay as before; it is not started again
			// on that guess (review C1).
			exit.Reason = fmt.Sprintf("the kernel's out-of-memory killer ended the job on %s: %s ran out of memory and took this job (its highest measured use was %s of its %s cap)",
				s.spec.Node, s.memWhere(), fmtGiB(res.peak), fmtGiB(s.spec.MemMax))
			break
		}
		exit.Reason = fmt.Sprintf("job hit its %s memory cap on %s (%s) — rerun with --mem %s", fmtGiB(s.spec.MemMax), s.spec.Node, s.capSource(), suggestMem(s.spec.MemMax))
		exit.OwnCap = true
	case res.oom && r == "":
		// No cap of its own: the node (or its Linux VM) ran out of memory
		// and the kernel's OOM killer picked a process of this job. The
		// job's own exit (often a TERM from the rest of the tree being
		// stopped) would not say so.
		exit.State = proto.JobFailed
		exit.Reason = fmt.Sprintf("the kernel's out-of-memory killer ended a process of the job on %s: %s ran out of memory (the job has no memory cap of its own); kran starts it again where its caller allows",
			s.spec.Node, s.memWhere())
		exit.Evicted, exit.RuntimeOOM = true, true
		switch {
		case s.spec.Borrower:
			exit.Reason, exit.RuntimeOOM = s.borrowedReason(), false
		case s.cg != nil && s.wasLargest():
			// It used the most memory of the jobs in its slice when it was
			// last read: most likely it filled the slice or the machine
			// itself, and a restart would do it again to the others
			// (review G1).
			exit.Evicted, exit.RuntimeOOM = false, false
			exit.Reason = fmt.Sprintf("the kernel's out-of-memory killer ended a process of the job on %s: %s ran out of memory (the job has no memory cap of its own), and this job used the most memory of kran's jobs there, so kran does not start it again; give it a cap with --mem",
				s.spec.Node, s.memWhere())
		}
	case r == killCanceled:
		exit.State = proto.JobCanceled
		exit.Reason = "canceled"
	case res.err != nil:
		exit.State, exit.BeforeStart = proto.JobFailed, true
		switch res.code {
		case proto.ExitNotFound:
			exit.Reason = fmt.Sprintf("command not found on %s: %s", s.spec.Node, s.commandName())
		case proto.ExitNotExec:
			exit.Reason = fmt.Sprintf("cannot execute %s on %s: %v", s.commandName(), s.spec.Node, res.err)
		default:
			exit.State = proto.JobInfraErr
			exit.Reason = fmt.Sprintf("kran could not start the job on %s: %v", s.spec.Node, res.err)
		}
	case res.notStarted:
		exit.State, exit.BeforeStart = proto.JobFailed, true
		if res.code == 0 || res.code == proto.ExitInfra {
			exit.State = proto.JobInfraErr
			exit.Code = proto.ExitInfra
		}
		exit.Reason = fmt.Sprintf("container did not start on %s: %s", s.spec.Node, res.detail)
	case res.code == 0:
		exit.State = proto.JobSucceeded
	default:
		exit.State = proto.JobFailed
		if r := s.tmpfsFullReason(); r != "" {
			// Not DiskShort: a rerun fails the same way.
			exit.Reason = r
		} else if r, short := s.diskShortReason(); short {
			exit.DiskShort, exit.Reason = true, r
		} else if res.signal != "" && res.signal != "PIPE" && !s.passedOn(res.signal) {
			// Nobody asked for it through kran: someone or something on
			// the node killed the job (SPEC §6.8).
			exit.Reason = fmt.Sprintf("job ended by signal %s on %s", res.signal, s.spec.Node)
		} else if r != "" {
			// A text mark with every disk read with room: a note, no DiskShort.
			exit.Reason = r
		}
	}
	if res.oom && exit.Reason != "" {
		exit.Reason += s.tmpfsHeldNote()
	}
	return exit
}

// capSource says where the job's memory cap came from (SPEC §6.8).
func (s *supervisor) capSource() string {
	if s.spec.MemDefault {
		return "the node's default for a job without --mem: twice its estimate, at least 8 GiB, as nothing above it bounds its memory; give it more with --mem"
	}
	return "from --mem"
}

// passedOn reports whether the origin asked for sig (job.signal).
func (s *supervisor) passedOn(sig string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent[sig]
}

// borrowedReason is the end reason of a job on lent memory that the
// kernel ended (SPEC §6.3): it went first in the kill order, as it should.
// Such an exit says Evicted: its origin starts it again where its caller
// allows (SPEC §6.1 step 8).
// runtimeOOMReason says that the machine or its VM ran out of memory as a
// whole and its kernel ended the job, not the job's own cap (why: what
// shows it was not the cap).
func (s *supervisor) runtimeOOMReason(res stepResult, why string) string {
	return fmt.Sprintf("the kernel's out-of-memory killer ended the job on %s: %s ran out of memory as a whole and took this job, not the job's own cap (%s); kran starts it again where its caller allows",
		s.spec.Node, s.memWhere(), why)
}

func (s *supervisor) borrowedReason() string {
	return fmt.Sprintf("job ended because %s ran short of memory it had borrowed (jobs there grew back into what they had lent); rerun it, or run the jobs that must not be squeezed with --firm",
		s.memWhere())
}

// memWhere names what ran out of memory for a job without a cap of its
// own: the node, or the Linux VM its containers run in.
func (s *supervisor) memWhere() string {
	if s.spec.Docker != nil && runtime.GOOS != "linux" {
		return s.spec.Node + "'s Linux VM"
	}
	return s.spec.Node
}

func (s *supervisor) lostReason() string {
	after := time.Duration(s.lostAfter.Load())
	if after <= 0 {
		after = s.spec.LeaseTTL
	}
	return fmt.Sprintf("lost contact with the origin; %s stopped the job after %s without a heartbeat", s.spec.Node, after.Round(time.Second))
}

func (s *supervisor) commandName() string {
	if len(s.spec.Argv) == 0 {
		return ""
	}
	return s.spec.Argv[0]
}

// docker runs a docker CLI command for the job (kill, inspect, rm).
func (s *supervisor) docker(args ...string) ([]byte, error) {
	d := s.spec.Docker
	if d == nil {
		return nil, errors.New("not a container job")
	}
	cmd := exec.Command(d.CLI, args...)
	cmd.Env = d.Env
	return cmd.Output()
}

// dockerFinishCallMax bounds each docker call of a step's end (a var:
// tests shorten it): a hung engine must never hang a job's end (review
// F-9). A step's end is then at most 4 calls, the attach record's read
// (attachReadMax) and, at the job's end, the stop (jobCtrEndBudget, the
// other jobs' records within it): 4 x 20 s + 10 s + 45 s + 10 s = 145 s.
var dockerFinishCallMax = 20 * time.Second

// dockerBounded is docker within dockerFinishCallMax; the CLI is killed at
// the bound.
func (s *supervisor) dockerBounded(args ...string) ([]byte, error) {
	d := s.spec.Docker
	if d == nil {
		return nil, errors.New("not a container job")
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerFinishCallMax)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.CLI, args...)
	cmd.Env = d.Env
	cmd.WaitDelay = time.Second
	return cmd.Output()
}

// dockerFinish inspects the finished container (exit code, OOM, whether
// it started at all) and removes it and any containers the job started.
func (s *supervisor) dockerFinish(name string, res *stepResult) {
	out, err := s.dockerBounded("inspect", "--format", "{{json .State}}", name)
	if err == nil {
		var st struct {
			ExitCode  int    `json:"ExitCode"`
			OOMKilled bool   `json:"OOMKilled"`
			Error     string `json:"Error"`
			StartedAt string `json:"StartedAt"`
		}
		if json.Unmarshal(out, &st) == nil {
			res.code = st.ExitCode
			res.oom = res.oom || st.OOMKilled
			if strings.HasPrefix(st.StartedAt, "0001-") {
				res.notStarted = true
				res.detail = st.Error
			} else if st.Error != "" {
				res.detail = st.Error
			}
			if res.code > proto.ExitSignalBase && res.code < proto.ExitSignalBase+32 {
				res.signal = sigName(syscall.Signal(res.code - proto.ExitSignalBase))
			} else {
				res.signal = ""
			}
		}
	}
	if res.code != 0 && !res.notStarted && s.reason() == "" {
		// The container's /tmp goes with it (SPEC §6.8).
		s.lookBeforeRemove()
	}
	s.keepAttachRecord(name)
	s.dockerBounded("rm", "--force", "--volumes", name)
	if ids, err := s.dockerBounded("ps", "--all", "--quiet", "--filter", "label=kran.job="+s.spec.JobID); err == nil {
		if f := strings.Fields(string(ids)); len(f) > 0 {
			s.dockerBounded(append([]string{"rm", "--force", "--volumes"}, f...)...)
		}
	}
}

// keepAttachRecord copies the step container's attach record (written by
// kran's proxy in it) into the job dir before the container is removed.
func (s *supervisor) keepAttachRecord(name string) {
	d := s.spec.Docker
	if d == nil || d.API == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), attachReadMax)
	defer cancel()
	b, err := newDockerAPI(d.API).archiveFile(ctx, name, ctrAttachFile, attachRecordMax)
	if err != nil || len(b) == 0 {
		return
	}
	f, err := os.OpenFile(filepath.Join(s.dir, attachFile), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	f.Write(b)
	f.Close()
}

// otherAttaches reads the attach records of the node's other running jobs:
// a native job's in its job dir, a container job's in its running container.
func (s *supervisor) otherAttaches(api *dockerAPI) map[string]attaches {
	out := map[string]attaches{}
	ctx, cancel := context.WithTimeout(context.Background(), attachReadMax)
	defer cancel()
	jobs := filepath.Dir(s.dir)
	if ents, err := os.ReadDir(jobs); err == nil {
		for _, e := range ents {
			dir := filepath.Join(jobs, e.Name())
			if !e.IsDir() || e.Name() == s.spec.JobID || !supervisorAlive(dir) {
				continue
			}
			if b, err := readAttachRecord(filepath.Join(dir, attachFile)); err == nil {
				out[e.Name()] = parseAttaches(b)
			}
		}
	}
	cs, err := api.containersWhere(ctx, map[string][]string{"label": {"kran.job"}, "status": {"running"}})
	if err != nil {
		return out
	}
	for _, c := range cs {
		j := c.Labels["kran.job"]
		if j == "" || j == s.spec.JobID || c.State != "running" {
			continue
		}
		if b, err := api.archiveFile(ctx, c.ID, ctrAttachFile, attachRecordMax); err == nil {
			a := parseAttaches(b)
			if prev, ok := out[j]; ok {
				a.ever = append(prev.ever, a.ever...)
				for r, n := range prev.open {
					a.open[r] += n
				}
			}
			out[j] = a
		}
	}
	return out
}

// endJobContainers stops the job's foreground containers that still run,
// before the job's end is written: a rerun never meets them (jobctrend.go).
func (s *supervisor) endJobContainers() {
	var api *dockerAPI
	switch {
	case s.spec.Docker != nil && s.spec.Docker.API != "":
		api = newDockerAPI(s.spec.Docker.API)
	case s.spec.NativeDocker != nil && s.nativeLn != nil:
		api = newDockerAPI(s.spec.NativeDocker.Upstream)
	default:
		return
	}
	own, _ := readAttachRecord(filepath.Join(s.dir, attachFile))
	for _, r := range endJobContainers(context.Background(), api, s.spec.JobID, s.spec.KillGrace, parseAttaches(own), s.otherAttaches(api)) {
		switch {
		case r.Stopped:
			s.logf("stopped container %s (%s) the job ran in the foreground, which still ran after the job's end", r.Name, r.ID)
		case r.Name != "":
			s.logf("container %s (%s) the job ran in the foreground still runs after the job's end: %s", r.Name, r.ID, r.Why)
		default:
			s.logf("the job's foreground containers: %s", r.Why)
		}
	}
}

// ---------------------------------------------------------------------------
// Control socket: stdin, resize, signals from the manager.

func (s *supervisor) serveCtl() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleCtl(c)
	}
}

func (s *supervisor) handleCtl(c net.Conn) {
	defer c.Close()
	buf := make([]byte, 64<<10)
	for {
		t, p, err := proto.ReadFrame(c, buf)
		if err != nil {
			return
		}
		switch t {
		case proto.FrameStdin:
			s.writeStdin(p)
		case proto.FrameStdinEOF:
			s.closeStdin()
		case proto.FrameResize:
			var tty proto.TTY
			if json.Unmarshal(p, &tty) == nil {
				s.resize(tty)
			}
		case proto.FrameSignal:
			var sig proto.Signal
			if json.Unmarshal(p, &sig) == nil {
				s.signal(sig.Name)
			}
		}
	}
}

func (s *supervisor) writeStdin(p []byte) {
	s.mu.Lock()
	w, ptmx, eof := s.stdinW, s.ptmx, s.stdinEOF
	s.mu.Unlock()
	switch {
	case eof:
	case ptmx != nil:
		ptmx.Write(p)
	case w != nil:
		w.Write(p) // blocks while the job does not read: backpressure
	}
}

func (s *supervisor) closeStdin() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stdinEOF {
		return
	}
	s.stdinEOF = true
	switch {
	case s.ptmx != nil:
		s.ptmx.Write([]byte{4}) // ^D: EOF for a canonical-mode terminal
	case s.stdinW != nil:
		s.stdinW.Close()
		s.stdinW = nil
	}
}

func (s *supervisor) resize(t proto.TTY) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ptmx != nil && t.Rows > 0 && t.Cols > 0 {
		pty.Setsize(s.ptmx, &pty.Winsize{Rows: t.Rows, Cols: t.Cols})
	}
}

func (s *supervisor) signal(name string) {
	switch strings.ToUpper(strings.TrimPrefix(strings.ToUpper(name), "SIG")) {
	case "KILL":
		s.terminate(killCanceled, 0)
		return
	case "TERM":
		s.terminate(killCanceled, s.spec.KillGrace)
		return
	}
	sig, ok := signalByName(name)
	if !ok {
		return
	}
	s.mu.Lock()
	cmd, pgid, ptmx, container := s.cmd, s.pgid, s.ptmx, s.container
	if s.sent == nil {
		s.sent = map[string]bool{}
	}
	s.sent[sigName(sig)] = true
	s.mu.Unlock()
	if cmd == nil {
		return
	}
	switch {
	case container != "":
		go s.docker("kill", "--signal", strings.TrimPrefix(sigName(sig), "SIG"), container)
	case ptmx != nil:
		// The terminal's foreground process group is what Ctrl-C reaches
		// locally (a shell may have put a job in its own group).
		if fg, err := unix.IoctlGetInt(int(ptmx.Fd()), unix.TIOCGPGRP); err == nil && fg > 0 {
			syscall.Kill(-fg, sig)
			return
		}
		syscall.Kill(-pgid, sig)
	default:
		syscall.Kill(-pgid, sig)
	}
}

var signalNames = map[string]syscall.Signal{
	"INT": syscall.SIGINT, "TERM": syscall.SIGTERM, "KILL": syscall.SIGKILL, "HUP": syscall.SIGHUP,
	"QUIT": syscall.SIGQUIT, "USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2, "WINCH": syscall.SIGWINCH,
	"CONT": syscall.SIGCONT, "STOP": syscall.SIGSTOP, "TSTP": syscall.SIGTSTP,
}

func signalByName(name string) (syscall.Signal, bool) {
	s, ok := signalNames[strings.TrimPrefix(strings.ToUpper(name), "SIG")]
	return s, ok
}

func sigName(sig syscall.Signal) string {
	for n, s := range signalNames {
		if s == sig {
			return n
		}
	}
	if n := unix.SignalName(sig); n != "" {
		return strings.TrimPrefix(n, "SIG") // SEGV, ABRT, …
	}
	return fmt.Sprintf("%d", int(sig))
}

func tvSeconds(tv syscall.Timeval) float64 { return float64(tv.Sec) + float64(tv.Usec)/1e6 }

// lookPathEnv resolves a command like a shell would with the job's PATH.
func lookPathEnv(file, path, dir string) (string, error) {
	if strings.Contains(file, "/") {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return p, checkExecutable(p)
	}
	var lastErr error = exec.ErrNotFound
	for _, d := range filepath.SplitList(path) {
		if d == "" {
			d = "."
		}
		p := filepath.Join(d, file)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		err := checkExecutable(p)
		if err == nil {
			return p, nil
		}
		if errors.Is(err, os.ErrPermission) {
			lastErr = err
		}
	}
	return "", fmt.Errorf("%s: %w", file, lastErr)
}

func checkExecutable(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if fi.IsDir() || fi.Mode()&0o111 == 0 {
		return fmt.Errorf("%s: %w", p, os.ErrPermission)
	}
	return nil
}

func envGet(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

var _ io.Writer = streamWriter{}

// privateDir makes dir (and its parents) and insists that dir itself is a
// real directory of ours that nobody else can enter: the control socket may
// fall back to a shared /tmp, where another account could pre-create it.
func privateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.IsDir() || !ok || int(sys.Uid) != os.Getuid() {
		return fmt.Errorf("%s is not a directory owned by this user; remove it", dir)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}
