package daemon

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// accept.cpu_cap comes from config.toml (absent: the CPU pool) and reaches
// a target's start with the CPU reserve in force, also one set by `kran
// reserve`, which the job's CPU pool keeps free (SPEC §6.8, §6.13).
func TestCPUCapAndReserveReachTheStart(t *testing.T) {
	for body, want := range map[string]string{"": "", "cpu_cap = \"pool\"\n": "pool", "cpu_cap = \"ask\"\n": "ask", "cpu_cap = \"share\"\n": "share"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"box\"\n[accept]\n"+body), 0o600)
		c, err := loadNodeConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if c.Accept.CPUCap != want {
			t.Errorf("%q: cpu_cap %q, want %q", body, c.Accept.CPUCap, want)
		}
	}

	_, a, b := twoNodes(t)
	b.stop()
	b.cfg.Accept.CPUCap = "ask"
	b.start()
	if _, err := setReserve(t, b, "b", reserveBody{CPUs: cpus(3)}); err != nil {
		t.Fatal(err)
	}
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo x"), cliOpts{})
	cancel()
	if err != nil || res.exit == nil || res.exit.Node != "b" {
		t.Fatalf("%v %+v", err, res)
	}
	b.exec.mu.Lock()
	gotCap, gotRes := b.exec.startCPUCap, b.exec.startReserveCPUs
	b.exec.mu.Unlock()
	if gotCap != "ask" || gotRes != 3 {
		t.Fatalf("the target's start says cpu_cap %q and a CPU reserve of %v, want ask and 3 (set by kran reserve)", gotCap, gotRes)
	}
}

// accept.cpu_pool bounds the CPUs kran may use: the reserve in force is at
// least the machine's CPUs less the pool, so the pool's cpuset, the share's
// ceilings and the bookings all stay within it; a larger reserve wins.
func TestCPUPoolRaisesTheReserve(t *testing.T) {
	for _, c := range []struct {
		reserve, pool float64
		cpus          int
		want          float64
	}{
		{4, 0, 28, 4},   // no pool: the reserve
		{4, 16, 28, 12}, // devmac: 16 of 28 for kran
		{1, 5, 12, 7},   // macbook-temp: 5 of 12
		{6, 12, 16, 6},  // a reserve that keeps more wins
		{0, 40, 16, 0},  // a pool above the machine: the reserve
		{2, 8, 0, 2},    // CPUs unknown: the reserve
	} {
		if got := poolReserve(c.reserve, c.pool, c.cpus); got != c.want {
			t.Errorf("reserve %v, pool %v, %d CPUs: %v, want %v", c.reserve, c.pool, c.cpus, got, c.want)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"box\"\n[accept]\ncpu_cap = \"share\"\ncpu_pool = 16\nreserve_cpus = 4\n"), 0o600)
	nc, err := loadNodeConfig(dir)
	if err != nil || nc.Accept.CPUPool != 16 {
		t.Fatalf("cpu_pool %v (%v), want 16", nc.Accept.CPUPool, err)
	}
	old := hostCPUs
	hostCPUs = func() int { return 28 }
	defer func() { hostCPUs = old }()
	d := &Daemon{cfg: nc}
	if got := d.reserve().CPUs; got != 12 {
		t.Fatalf("the reserve in force is %v CPUs, want 12 (28 less the pool of 16)", got)
	}
}

// accept.cpu_share_lend reaches the daemon's config (nil: on).
func TestCPUShareLendLoads(t *testing.T) {
	for body, want := range map[string]string{"": "nil", "cpu_share_lend = false\n": "false", "cpu_share_lend = true\n": "true"} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "config.toml"), []byte("name = \"box\"\n[accept]\ncpu_cap = \"share\"\n"+body), 0o600)
		c, err := loadNodeConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := "nil"
		if c.Accept.CPUShareLend != nil {
			got = map[bool]string{true: "true", false: "false"}[*c.Accept.CPUShareLend]
		}
		if got != want {
			t.Errorf("%q: %s, want %s", body, got, want)
		}
	}
}
