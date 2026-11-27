package metrics

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Which VM is kran's (SPEC §6.2): the one behind the container runtime the
// node talks to, found through the runtime's own files, never by a process
// name alone. lima forwards the engine's socket into the instance's own
// directory (<instance>/sock/docker.sock); colima into
// <colima home>/<profile>/docker.sock, for the lima instance
// <colima home>/_lima/colima (profile default) or colima-<profile>. An
// instance is a directory with lima.yaml and its host agent's ha.pid. Its
// VM's memory is held by qemu, which lima starts with <instance>/qemu.pid,
// or, under Apple's Virtualization framework, by an XPC service process
// that has the instance's disk and firmware files open, or, under krunkit
// (libkrun), by the krunkit process lima names in <instance>/krunkit.pid
// (its arguments must name the instance's directory), or, with no pid file,
// the one krunkit whose arguments name that directory (its disk, cidata and
// sockets: lima starts it with absolute paths). A process that is not tied to the instance is never read: the
// node then reports the VM's own figures only (vmHeld.why says why).

const (
	vzProcess = "com.apple.Virtualization.VirtualMachine"
	// krunkitProcess is the hypervisor of a lima instance under krunkit
	// (colima --vm-type krunkit). A wrapper that adds flags and execs it
	// keeps the name.
	krunkitProcess = "krunkit"
	// tieEvery is how long a tie is kept while its process lives: lsof is
	// the costly part, the process's life is checked every read.
	tieEvery = 5 * time.Minute
)

// vmTie remembers the process tied to an instance.
type vmTie struct {
	inst string
	pid  int
	comm string
	at   time.Time
	// returns: the process takes back what its guest frees (returnsFree).
	returns bool
}

// returnsFree reports whether a hypervisor started with these arguments
// takes back the memory its guest frees: krunkit (libkrun >= 1.19.8) with
// --free-page-reporting, qemu with a virtio-balloon device whose
// free-page-reporting is on. Virtualization.framework has no such device:
// its VMs keep every page they touched (SPEC §6.2).
func returnsFree(comm, args string) bool {
	switch {
	case comm == krunkitProcess:
		for _, f := range strings.Fields(args) {
			if f == "--free-page-reporting" || strings.HasPrefix(f, "--free-page-reporting=") {
				return true
			}
		}
	case strings.HasPrefix(comm, "qemu-system-"):
		for _, f := range strings.Fields(args) {
			if strings.Contains(f, "virtio-balloon") && strings.Contains(f, "free-page-reporting=on") {
				return true
			}
		}
	}
	return false
}

// limaInstance finds the lima instance whose VM serves the engine socket.
func limaInstance(sock string) (string, bool) {
	isInst := func(dir string) bool {
		return fileExists(filepath.Join(dir, "lima.yaml")) && fileExists(filepath.Join(dir, "ha.pid"))
	}
	// lima: the socket lies in (a directory of) the instance's own.
	for d, i := filepath.Dir(sock), 0; i < 3 && d != "/" && d != "."; d, i = filepath.Dir(d), i+1 {
		if isInst(d) {
			return d, true
		}
	}
	// colima: <home>/<profile>/docker.sock -> <home>/_lima/colima[-<profile>].
	profile := filepath.Base(filepath.Dir(sock))
	home := filepath.Dir(filepath.Dir(sock))
	name := "colima"
	if profile != "default" {
		name = "colima-" + profile
	}
	if d := filepath.Join(home, "_lima", name); isInst(d) {
		return d, true
	}
	return "", false
}

func readPid(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return n, err == nil && n > 0
}

// tieVM finds the process that holds the memory of kran's own VM, or a
// refusal that says why it cannot be told.
func (d *dockerProbe) tieVM(ctx context.Context, endpoint string, now time.Time) (int, vmHeld) {
	sock, ok := strings.CutPrefix(endpoint, "unix://")
	if !ok {
		return 0, refused("address", "its container runtime is not reached over a local socket, so kran cannot tell which VM serves it")
	}
	inst, ok := limaInstance(sock)
	if !ok {
		return 0, refused("address", "its container runtime is not served by a lima or colima instance, so kran cannot tell which VM is its own")
	}
	name := filepath.Base(inst)
	out, err := d.p.run(ctx, 3*time.Second, psPath(), "-A", "-o", "pid=,comm=")
	if err != nil {
		return 0, refused("ps", "ps failed: "+firstLine(err.Error()))
	}
	procs := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil {
			procs[pid] = filepath.Base(strings.Join(f[1:], " "))
		}
	}
	if agent, ok := readPid(filepath.Join(inst, "ha.pid")); !ok || procs[agent] != "limactl" {
		return 0, refused("agent", fmt.Sprintf("the host agent of lima instance %q does not run", name))
	}
	d.mu.Lock()
	t := d.tie
	d.mu.Unlock()
	if t.inst == inst && procs[t.pid] == t.comm && now.Sub(t.at) < tieEvery {
		return t.pid, vmHeld{returns: t.returns}
	}
	pid, h := d.findVMProcess(ctx, inst, procs)
	if h.why != "" {
		return 0, h
	}
	d.mu.Lock()
	d.tie = vmTie{inst: inst, pid: pid, comm: procs[pid], at: now, returns: h.returns}
	d.mu.Unlock()
	return pid, vmHeld{returns: h.returns}
}

func (d *dockerProbe) findVMProcess(ctx context.Context, inst string, procs map[int]string) (int, vmHeld) {
	name := filepath.Base(inst)
	if qp, ok := readPid(filepath.Join(inst, "qemu.pid")); ok {
		if !strings.HasPrefix(procs[qp], "qemu-system-") {
			return 0, refused("tie", fmt.Sprintf("the qemu of lima instance %q does not run", name))
		}
		args, err := d.p.run(ctx, 3*time.Second, psPath(), "-ww", "-o", "args=", "-p", strconv.Itoa(qp))
		if err != nil || !strings.Contains(string(args), inst+"/") {
			return 0, refused("tie", fmt.Sprintf("the qemu named by lima instance %q does not run that instance", name))
		}
		return qp, vmHeld{returns: returnsFree(procs[qp], string(args))}
	}
	// krunkit: lima writes <instance>/krunkit.pid and removes it when krunkit
	// exits. The pid file names the process; its arguments must still name
	// the instance's directory (a recycled pid is never read).
	anchor := "=" + inst + "/"
	if kp, ok := readPid(filepath.Join(inst, "krunkit.pid")); ok {
		if _, alive := procs[kp]; !alive {
			return 0, refused("tie", fmt.Sprintf("the krunkit of lima instance %q does not run", name))
		}
		args, err := d.p.run(ctx, 3*time.Second, psPath(), "-ww", "-o", "args=", "-p", strconv.Itoa(kp))
		if err != nil || !strings.Contains(string(args), anchor) {
			return 0, refused("tie", fmt.Sprintf("the krunkit named by lima instance %q does not run that instance", name))
		}
		return kp, vmHeld{returns: returnsFree(krunkitProcess, string(args))}
	}
	// No pid file: the krunkit process whose arguments name the directory.
	// If any candidate's arguments cannot be read, the count of processes
	// that claim the instance is unknown, so nothing is tied on this read.
	var kr []string
	for pid, comm := range procs {
		if comm == krunkitProcess {
			kr = append(kr, strconv.Itoa(pid))
		}
	}
	if len(kr) > 0 {
		sort.Strings(kr)
		var held []int
		returns := false
		for _, p := range kr {
			args, err := d.p.run(ctx, 3*time.Second, psPath(), "-ww", "-o", "args=", "-p", p)
			if err != nil {
				return 0, refused("tie", fmt.Sprintf("ps could not read the arguments of krunkit process %s: %s", p, firstLine(err.Error())))
			}
			if strings.Contains(string(args), anchor) {
				pid, _ := strconv.Atoi(p)
				held = append(held, pid)
				returns = returnsFree(krunkitProcess, string(args))
			}
		}
		switch len(held) {
		case 1:
			return held[0], vmHeld{returns: returns}
		case 0:
			// Another instance's krunkit; the VZ rules below may still tie ours.
		default:
			return 0, refused("tie", fmt.Sprintf("%d krunkit processes run lima instance %q", len(held), name))
		}
	}
	var cands []string
	for pid, comm := range procs {
		if comm == vzProcess {
			cands = append(cands, strconv.Itoa(pid))
		}
	}
	if len(cands) == 0 {
		return 0, refused("tie", fmt.Sprintf("no hypervisor process runs for lima instance %q", name))
	}
	out, err := d.p.run(ctx, 10*time.Second, "/usr/sbin/lsof", "-n", "-P", "-F", "pn", "-p", strings.Join(cands, ","))
	if err != nil && len(out) == 0 {
		return 0, refused("lsof", "lsof failed: "+firstLine(err.Error()))
	}
	holders := map[int]bool{}
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
		case strings.HasPrefix(line, "n") && strings.HasPrefix(line[1:], inst+"/") && pid > 0:
			holders[pid] = true
		}
	}
	switch len(holders) {
	case 0:
		return 0, refused("tie", fmt.Sprintf("no hypervisor process has the files of lima instance %q open", name))
	case 1:
		for p := range holders {
			return p, vmHeld{}
		}
	}
	return 0, refused("tie", fmt.Sprintf("%d hypervisor processes have the files of lima instance %q open", len(holders), name))
}
