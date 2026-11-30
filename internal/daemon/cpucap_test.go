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
	for body, want := range map[string]string{"": "", "cpu_cap = \"pool\"\n": "pool", "cpu_cap = \"ask\"\n": "ask"} {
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
