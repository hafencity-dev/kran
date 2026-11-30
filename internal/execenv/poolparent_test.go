package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Only a Mac's VM with the cgroupfs driver on cgroup v2 has a pool parent,
// and its name carries the daemon's namespace.
func TestPoolParentWhere(t *testing.T) {
	m := &manager{ns: "kran", tun: tunables{forceVolume: true}, logf: func(string, ...any) {}}
	vm := &dockerEnv{info: dockerInfo{CgroupDriver: "cgroupfs", CgroupVersion: "2", CPUSet: true}}
	if got := m.poolParent(vm); got != "/kran-pool" {
		t.Fatalf("parent %q, want /kran-pool", got)
	}
	m.ns = "kran-scratch"
	if got := m.poolParent(vm); got != "/kran-scratch-pool" {
		t.Fatalf("a scratch daemon's parent %q", got)
	}
	for _, dk := range []*dockerEnv{nil,
		{info: dockerInfo{CgroupDriver: "systemd", CgroupVersion: "2", CPUSet: true}},
		{info: dockerInfo{CgroupDriver: "cgroupfs", CgroupVersion: "1", CPUSet: true}},
		{info: dockerInfo{CgroupDriver: "cgroupfs", CgroupVersion: "2"}}} {
		if got := m.poolParent(dk); got != "" {
			t.Fatalf("%+v: parent %q, want none", dk, got)
		}
	}
}

// Every container a job creates goes under the parent, kept ones too,
// whatever the create asks; other spellings are refused; nothing else in
// HostConfig changes because of it.
func TestProxyPutsCreatesUnderThePoolParent(t *testing.T) {
	parentOf := func(out []byte) string {
		var top map[string]json.RawMessage
		json.Unmarshal(out, &top)
		var hc map[string]json.RawMessage
		json.Unmarshal(top["HostConfig"], &hc)
		var p string
		json.Unmarshal(hc["CgroupParent"], &p)
		return p
	}
	for _, body := range []string{
		`{"Image":"x"}`,
		`{"Image":"x","HostConfig":{"CgroupParent":"/elsewhere"}}`,
		`{"Image":"postgres","HostConfig":{"RestartPolicy":{"Name":"unless-stopped"},"Memory":1073741824}}`,
	} {
		out, _, err := rewriteCreateSet(nil, 0, "0hqjob1", "", "/kran-pool", []byte(body))
		if err != nil || parentOf(out) != "/kran-pool" {
			t.Fatalf("%s: %s %v", body, out, err)
		}
		if strings.Contains(body, "Memory") && !strings.Contains(string(out), `"Memory":1073741824`) {
			t.Fatalf("the create's own memory cap was changed: %s", out)
		}
	}
	for _, body := range []string{
		`{"Image":"x","HostConfig":{"cgroupparent":"/escape"}}`,
		`{"Image":"x","HostConfig":{"CgroupParent":"/a","CgroupParent":"/b"}}`,
	} {
		if _, _, err := rewriteCreateSet(nil, 0, "0hqjob1", "", "/kran-pool", []byte(body)); err == nil {
			t.Fatalf("%s passed", body)
		}
	}
	if proxyParent("/kran-pool") != "/kran-pool" || proxyParent("/a/b") != "" || proxyParent("/") != "" || proxyParent("") != "" || proxyParent("/../x") != "" {
		t.Fatal("KRAN_INIT_CGROUP_PARENT is not read as one level below the root")
	}
}

// The parent's CPUs are written before a job's container goes under it:
// once, again when the pool changes or after poolParentEvery; a write that
// fails keeps the job at Docker's own parent; "ask" widens once.
func TestEnsurePoolParent(t *testing.T) {
	var writes []string
	fail := false
	clock := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)
	m := &manager{ns: "kran", logf: func(string, ...any) {}, now: func() time.Time { return clock }}
	m.tun.poolParentWrite = func(_ context.Context, parent, cpus, mode string) (string, error) {
		if fail {
			return "", errors.New("helper failed")
		}
		writes = append(writes, parent+" "+cpus+" "+mode)
		if mode == "widen" {
			return "ok 0-23", nil
		}
		return "ok " + cpus, nil
	}
	dk := &dockerEnv{info: dockerInfo{CgroupDriver: "cgroupfs", CgroupVersion: "2", CPUSet: true}, cpuIDs: seqCPUs(24)}
	if !m.ensurePoolParent(context.Background(), dk, "/kran-pool", "8-23") || !m.ensurePoolParent(context.Background(), dk, "/kran-pool", "8-23") {
		t.Fatal("ensure failed")
	}
	if len(writes) != 1 {
		t.Fatalf("writes %v: one write for the same pool", writes)
	}
	m.ensurePoolParent(context.Background(), dk, "/kran-pool", "12-23")
	clock = clock.Add(poolParentEvery)
	m.ensurePoolParent(context.Background(), dk, "/kran-pool", "12-23")
	if len(writes) != 3 {
		t.Fatalf("writes %v: again on a pool change and after %v", writes, poolParentEvery)
	}
	fail = true
	clock = clock.Add(poolParentEvery)
	if m.ensurePoolParent(context.Background(), dk, "/kran-pool", "12-23") {
		t.Fatal("a failed write reported success: the job would sit under a parent without the pool's CPUs")
	}
	fail = false
	n := len(writes)
	if m.ensurePoolParent(context.Background(), dk, "/kran-pool", "12-23") || len(writes) != n {
		t.Fatal("tried again at once after a failed write")
	}
	clock = clock.Add(poolParentEvery)
	if !m.ensurePoolParent(context.Background(), dk, "/kran-pool", "12-23") {
		t.Fatal("not tried again after the back-off")
	}
	m.tun.forceVolume = true
	m.widenPoolParent(context.Background(), dk)
	m.widenPoolParent(context.Background(), dk)
	if writes[len(writes)-1] != "/kran-pool 0-23 widen" || len(writes) != 5 {
		t.Fatalf("writes %v: ask mode widens once", writes)
	}
}

// The helper's two steps: the write has no capability and sees only the
// parent's own directory; the make step has DAC_OVERRIDE and the root, and
// writes nothing but the new directory. Run here against plain directories
// standing in for the VM's cgroup root.
func TestPoolParentHelperSteps(t *testing.T) {
	m := &manager{ns: "kran"}
	w := strings.Join(m.poolParentWriteArgs("/kran-pool", "8-23"), " ")
	if strings.Contains(w, "--cap-add") || !strings.Contains(w, "src=/sys/fs/cgroup/kran-pool,dst=/kran/host/pool") || strings.Contains(w, "src=/sys/fs/cgroup,") {
		t.Fatalf("the write step: %s", w)
	}
	mk := strings.Join(m.poolParentMakeArgs("/kran-pool"), " ")
	if !strings.Contains(mk, "--cap-add DAC_OVERRIDE") || strings.Count(mk, "--cap-add") != 1 || strings.Contains(poolParentMakeScript, "cpuset") {
		t.Fatalf("the make step: %s", mk)
	}
	root := t.TempDir()
	run := func(script string, args ...string) (string, error) {
		out, err := exec.Command("/bin/sh", append([]string{"-c", script, "sh"}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	mkScript := strings.ReplaceAll(poolParentMakeScript, "/kran/host/cgroup", root)
	for _, bad := range []string{"/a/b", "/..", "/", ""} {
		if out, err := run(mkScript, bad); err == nil {
			t.Fatalf("make %q passed: %s", bad, out)
		}
	}
	if out, err := run(mkScript, "/kran-pool"); err != nil || out != "made" {
		t.Fatalf("make: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(root, "kran-pool")); err != nil {
		t.Fatal("the parent was not made")
	}
	pool := filepath.Join(root, "kran-pool")
	os.WriteFile(filepath.Join(pool, "cpuset.cpus.effective"), []byte("8-23\n"), 0o644)
	wScript := strings.ReplaceAll(poolParentWriteScript, "/kran/host/pool", pool)
	for _, bad := range []string{"1;rm", "", "a"} {
		if out, err := run(wScript, bad); err == nil {
			t.Fatalf("write %q passed: %s", bad, out)
		}
	}
	if out, err := run(wScript, "8-23"); err != nil || out != "ok 8-23" {
		t.Fatalf("write: %q %v", out, err)
	}
	if b, _ := os.ReadFile(filepath.Join(pool, "cpuset.cpus")); strings.TrimSpace(string(b)) != "8-23" {
		t.Fatalf("cpuset.cpus = %q", b)
	}
	if !bindSourceMissing(errors.New("exit status 125"), `docker: Error response from daemon: invalid mount config for type "bind": bind source path does not exist: /sys/fs/cgroup/kran-pool`) {
		t.Fatal("Docker's missing bind source is not recognised")
	}
}

// Concurrent job starts never run two helpers at once (they share one
// container name): one write, every caller under the parent.
func TestEnsurePoolParentOneWriteAtATime(t *testing.T) {
	var mu sync.Mutex
	busy, overlap, writes := false, false, 0
	m := &manager{ns: "kran", logf: func(string, ...any) {}, now: time.Now}
	m.tun.poolParentWrite = func(context.Context, string, string, string) (string, error) {
		mu.Lock()
		if busy {
			overlap = true
		}
		busy = true
		writes++
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		busy = false
		mu.Unlock()
		return "ok 8-23", nil
	}
	dk := &dockerEnv{}
	var wg sync.WaitGroup
	ok := make([]bool, 8)
	for i := range ok {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ok[i] = m.ensurePoolParent(context.Background(), dk, "/kran-pool", "8-23")
		}(i)
	}
	wg.Wait()
	for i, o := range ok {
		if !o {
			t.Fatalf("start %d fell back to Docker's parent", i)
		}
	}
	if overlap || writes != 1 {
		t.Fatalf("overlap %v, writes %d: want one write, never two at once", overlap, writes)
	}
}

// writePoolParent's sequence against a fake docker CLI: a missing parent
// makes the write fail with Docker's own words, the make step runs, the
// write runs again; widen of a missing parent makes nothing; any other
// error makes nothing either.
func TestWritePoolParentSequence(t *testing.T) {
	dir := t.TempDir()
	cli := filepath.Join(dir, "docker")
	// The fake: "rm" answers nothing; a run with the parent mounted fails
	// with Docker's words until the make step has run; the make step
	// answers "made"; FAILWRITE forces another error.
	script := `#!/bin/sh
echo "$*" >> ` + filepath.Join(dir, "calls") + `
case "$1" in rm) exit 0;; esac
case "$*" in
  *dst=/kran/host/cgroup*) touch ` + filepath.Join(dir, "made") + `; echo made; exit 0;;
  *dst=/kran/host/pool*)
    [ -f ` + filepath.Join(dir, "failwrite") + ` ] && { echo "some other error" >&2; exit 125; }
    [ -f ` + filepath.Join(dir, "made") + ` ] || { echo 'docker: Error response from daemon: invalid mount config for type "bind": bind source path does not exist: /sys/fs/cgroup/kran-pool' >&2; exit 125; }
    echo "ok 8-23"; exit 0;;
esac
exit 1
`
	if err := os.WriteFile(cli, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	dk := &dockerEnv{cli: cli, cliEnv: []string{"PATH=/usr/bin:/bin"}}
	m := &manager{ns: "kran", logf: func(string, ...any) {}}
	calls := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "calls"))
		os.Remove(filepath.Join(dir, "calls"))
		return string(b)
	}
	// widen of a missing parent: absent, no make step
	if out, err := m.writePoolParent(context.Background(), dk, "/kran-pool", "0-23", "widen"); err != nil || out != "absent" {
		t.Fatalf("widen: %q %v", out, err)
	}
	if c := calls(); strings.Contains(c, "/kran/host/cgroup") {
		t.Fatalf("widen ran the make step: %s", c)
	}
	// write of a missing parent: make, then write again
	if out, err := m.writePoolParent(context.Background(), dk, "/kran-pool", "8-23", ""); err != nil || out != "ok 8-23" {
		t.Fatalf("write: %q %v", out, err)
	}
	c := calls()
	if strings.Count(c, "dst=/kran/host/pool") != 2 || strings.Count(c, "dst=/kran/host/cgroup") != 1 {
		t.Fatalf("calls:\n%s", c)
	}
	// another error: no make step, an error
	os.WriteFile(filepath.Join(dir, "failwrite"), nil, 0o644)
	os.Remove(filepath.Join(dir, "made"))
	if _, err := m.writePoolParent(context.Background(), dk, "/kran-pool", "8-23", ""); err == nil {
		t.Fatal("another error passed")
	}
	if c := calls(); strings.Contains(c, "/kran/host/cgroup") {
		t.Fatalf("another error ran the make step: %s", c)
	}
}
