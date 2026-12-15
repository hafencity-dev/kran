package execenv

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// TestCtrLimitArgsKillOrder: a job container's resource arguments, exactly,
// for the kinds of job (SPEC §6.3, §6.8 kill order). A job on lent memory
// (a borrower) gets oom_score_adj 1000, one without --mem (the node's
// default cap, or none) 900, one with --mem 500, one that may lend memory
// 100; on rootless Docker kran sets only a borrower's 1000 (a raise above
// the daemon's inherited score) and no nofile limit.
// Never --oom-kill-disable.
func TestCtrLimitArgsKillOrder(t *testing.T) {
	for _, c := range []struct {
		name     string
		spec     superSpec
		rootless bool
		want     []string
	}{
		{"default cap (no --mem)", superSpec{MemMax: 8 * gib, MemDefault: true, CPUs: 2, Nice: 10}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "8589934592", "--memory-swap", "8589934592",
				"--cpus", "2.00", "--cpu-shares", "256", "--oom-score-adj", "900"}},
		{"explicit --mem 8G", superSpec{MemMax: 16 * gib, CPUs: 4}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "17179869184", "--memory-swap", "17179869184",
				"--cpus", "4.00", "--oom-score-adj", "500"}},
		{"no cap at all", superSpec{CPUs: 1}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--cpus", "1.00", "--oom-score-adj", "900"}},
		{"borrower with --mem", superSpec{MemMax: 16 * gib, CPUs: 4, Borrower: true}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "17179869184", "--memory-swap", "17179869184",
				"--cpus", "4.00", "--oom-score-adj", "1000"}},
		{"lender without --mem", superSpec{MemMax: 8 * gib, MemDefault: true, CPUs: 2, LendsMem: true}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "8589934592", "--memory-swap", "8589934592",
				"--cpus", "2.00", "--oom-score-adj", "100"}},
		{"firm job where memory is lent", superSpec{MemMax: 16 * gib, CPUs: 4, Kept: true, NodeLendsMem: true}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "17179869184", "--memory-swap", "17179869184",
				"--cpus", "4.00", "--oom-score-adj", "50"}},
		{"firm job where memory is not lent", superSpec{MemMax: 16 * gib, CPUs: 4, Kept: true}, false,
			[]string{"--ulimit", "nofile=65536:524288", "--memory", "17179869184", "--memory-swap", "17179869184",
				"--cpus", "4.00", "--oom-score-adj", "500"}},
		{"rootless Docker", superSpec{MemMax: 8 * gib, MemDefault: true}, true,
			[]string{"--memory", "8589934592", "--memory-swap", "8589934592"}},
		{"borrower on rootless Docker", superSpec{MemMax: 8 * gib, MemDefault: true, Borrower: true}, true,
			[]string{"--memory", "8589934592", "--memory-swap", "8589934592", "--oom-score-adj", "1000"}},
		{"lender on rootless Docker", superSpec{MemMax: 8 * gib, MemDefault: true, LendsMem: true}, true,
			[]string{"--memory", "8589934592", "--memory-swap", "8589934592"}},
		{"firm job on rootless Docker", superSpec{MemMax: 8 * gib, Kept: true, NodeLendsMem: true}, true,
			[]string{"--memory", "8589934592", "--memory-swap", "8589934592"}},
	} {
		// The CPU arguments of accept.cpu_cap = "ask", kran's before the CPU
		// pool: the cap at the ask and the flat niced weight
		// (TestCtrCPUArgs has the pool's).
		c.spec.CPUAskCap = true
		got := ctrLimitArgs(&c.spec, c.rootless)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got  %q\n want %q", c.name, got, c.want)
		}
		for _, a := range got {
			if strings.Contains(a, "oom-kill-disable") {
				t.Errorf("%s: %q", c.name, a)
			}
		}
	}
	if ctrOOMScoreBorrower != 1000 || ctrOOMScoreDefault >= ctrOOMScoreBorrower || ctrOOMScoreDefault <= ctrOOMScoreExplicit ||
		ctrOOMScoreExplicit <= ctrOOMScoreLender || ctrOOMScoreLender <= ctrOOMScoreKept || ctrOOMScoreKept <= 0 {
		t.Errorf("kill order 1000 = %d (borrower) > %d (no --mem) > %d (--mem) > %d (lender) > %d (firm, hold class) > 0 (the owner's own) broken",
			ctrOOMScoreBorrower, ctrOOMScoreDefault, ctrOOMScoreExplicit, ctrOOMScoreLender, ctrOOMScoreKept)
	}
}

// TestSyncHelperArgsKeepDefaultOOMScore: the long-lived sync helper, which
// every container job depends on, gets no score (Docker's 0): after every
// job, never before one.
func TestSyncHelperArgsKeepDefaultOOMScore(t *testing.T) {
	m := newTestEnv(t).m
	got := m.syncHelperArgs("kran-test-sync")
	want := []string{"run", "--detach", "--name", "kran-test-sync", "--label", "kran.ns=kran-test", "--label", "kran.role=sync",
		"--restart", "unless-stopped", "--user", strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
		"--network", "none",
		"--mount", "type=volume,src=" + m.volume("slots") + ",dst=" + ctrSlots,
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sync helper:\n got  %q\n want %q", got, want)
	}
}

// scoreSetting matches a systemd OOMScoreAdjust= with a value (a unit's
// comment that only names the setting does not set it).
var scoreSetting = regexp.MustCompile(`OOMScoreAdjust=\s*[-+0-9]`)

// TestOOMScoreOnlyAtCreateGuard holds that kran gives a kill-order score
// only at create time: to job containers it creates, in their `docker run`
// arguments, to containers a job creates, in the proxy's rewrite of that
// create request, and to a native job on lent memory just after kran
// started it (oomscore.Raise, called by the supervisor's runStep and the
// CLI's startLocal alone): the
// literal --oom-score-adj lives in ctrLimitArgs alone, ctrLimitArgs is
// called only where containerSpec builds a job's `docker run`, and no code
// writes oom_score_adj, runs `docker update`, sets OOMScoreAdjust or
// --oom-kill-disable. Containers kran finds (reaper, re-index) or did not
// start (the machine's own) are never touched that way. The one `docker
// update` is the CPU share's (cpushare.go cpuUpdate), and its arguments
// are "update", "--cpus", a figure and the job's container name: no
// other flag.
func TestOOMScoreOnlyAtCreateGuard(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var flagAt, callers, apiAt, envAt, raiseAt, updateAt, apiUpdateAt []string
	raiser := filepath.Join("internal", "oomscore", "oomscore_linux.go") + ":Raise"
	// The CPU share's ceilings (cpushare.go / dockerapi.go) are the one
	// container update (CLI fallback `--cpus` and Engine API `NanoCpus` alone):
	// no kill-order setting.
	shareUpdater := filepath.Join("internal", "execenv", "cpushare.go") + ":cpuUpdate"
	shareAPIUpdater := filepath.Join("internal", "execenv", "dockerapi.go") + ":updateCPUs"
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case "third_party", "web", "node_modules", ".git":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			fn := ""
			if ok {
				fn = fd.Name.Name
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.BasicLit:
					if x.Kind != token.STRING {
						return true
					}
					v, _ := strconv.Unquote(x.Value)
					switch {
					case strings.Contains(v, "--oom-score-adj"):
						flagAt = append(flagAt, rel+":"+fn)
					case strings.Contains(v, "oom_score_adj") && rel+":"+fn == raiser:
					case strings.Contains(v, "oom_score_adj"), strings.Contains(v, "oom-kill-disable"),
						scoreSetting.MatchString(v):
						t.Errorf("%s: %s sets a kill-order score outside a job's docker run: %q", fset.Position(x.Pos()), fn, v)
					case strings.Contains(v, "OomScoreAdj"), strings.Contains(v, "OomKillDisable"):
						// Docker API fields: only the proxy's rewrite of a
						// create request a job sends may name them.
						apiAt = append(apiAt, rel+":"+fn)
					case v == "KRAN_INIT_OOM_SCORE":
						envAt = append(envAt, rel+":"+fn)
					case strings.Contains(v, "/update"):
						if rel+":"+fn == shareAPIUpdater && v == "/update" && onlyNanoCPUsAPI(fd) {
							apiUpdateAt = append(apiUpdateAt, rel+":"+fn)
							return true
						}
						t.Errorf("%s: %s calls Docker's update API: %q", fset.Position(x.Pos()), fn, v)
					}
				case *ast.Ident:
					if x.Name == "OomScoreAdj" || x.Name == "OomKillDisable" {
						t.Errorf("%s: %s names %s in Go (a struct field would reach Docker's API)", fset.Position(x.Pos()), fn, x.Name)
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "ctrLimitArgs" {
						callers = append(callers, rel+":"+fn)
					}
					if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Raise" {
						if pk, ok := sel.X.(*ast.Ident); ok && pk.Name == "oomscore" {
							raiseAt = append(raiseAt, rel+":"+fn)
						}
					}
					for _, a := range x.Args {
						if bl, ok := a.(*ast.BasicLit); ok && bl.Kind == token.STRING && bl.Value == `"update"` {
							if sel, ok := x.Fun.(*ast.SelectorExpr); ok && (sel.Sel.Name == "run" || sel.Sel.Name == "docker") {
								if onlyCPUs(x) && rel+":"+fn == shareUpdater {
									updateAt = append(updateAt, rel+":"+fn)
									continue
								}
								t.Errorf("%s: docker update of an existing container", fset.Position(x.Pos()))
							}
						}
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(updateAt) == 0 {
		t.Errorf("no docker update --cpus in %s: the guard no longer sees the CPU share", shareUpdater)
	}
	if len(apiUpdateAt) != 1 {
		t.Errorf("expected exactly 1 NanoCpus-only /update call in %s, got %q", shareAPIUpdater, apiUpdateAt)
	}
	if want := []string{filepath.Join("internal", "execenv", "container.go") + ":ctrLimitArgs"}; !reflect.DeepEqual(flagAt, want) {
		t.Errorf("--oom-score-adj appears at %q, want only %q", flagAt, want)
	}
	// The job's score reaches its proxy: set by containerSpec next to the
	// container's own score, read by the proxy, unset before the job runs.
	if want := []string{filepath.Join("internal", "execenv", "container.go") + ":containerSpec",
		filepath.Join("internal", "execenv", "dockerproxy.go") + ":DockerProxy"}; !reflect.DeepEqual(envAt, want) {
		t.Errorf("KRAN_INIT_OOM_SCORE is used at %q, want %q", envAt, want)
	}
	for _, v := range []string{"KRAN_INIT_OOM_SCORE", "KRAN_INIT_CPUSET", "KRAN_INIT_CGROUP_PARENT"} {
		if b, err := os.ReadFile("runner-init.sh"); err != nil || !regexp.MustCompile(`(?m)^unset .*\b`+v+`\b`).Match(b) {
			t.Errorf("runner-init.sh does not unset %s before the job starts (%v)", v, err)
		}
	}
	// applyOOMScore sets them (applyOOMFloor for a container that outlives
	// its job); checkCreateKeys only refuses other spellings of them.
	proxy := filepath.Join("internal", "execenv", "dockerproxy.go") + ":applyOOMScore"
	floor := filepath.Join("internal", "execenv", "dockerproxy.go") + ":applyOOMFloor"
	check := filepath.Join("internal", "execenv", "dockerproxy.go") + ":checkCreateKeys"
	only := len(apiAt) > 0
	for _, at := range apiAt {
		only = only && (at == proxy || at == floor || at == check)
	}
	if !only {
		t.Errorf("Docker's OomScoreAdj/OomKillDisable are named at %q, want only in the proxy's create rewrite (%s)", apiAt, proxy)
	}
	if want := []string{filepath.Join("internal", "cli", "localexec.go") + ":startLocal",
		filepath.Join("internal", "execenv", "supervise.go") + ":runStep"}; !reflect.DeepEqual(raiseAt, want) {
		t.Errorf("oomscore.Raise is called from %q, want only %q (a native job on lent memory, just after its start)", raiseAt, want)
	}
	if want := []string{filepath.Join("internal", "execenv", "container.go") + ":containerSpec"}; !reflect.DeepEqual(callers, want) {
		t.Errorf("ctrLimitArgs is called from %q, want only containerSpec's job docker run", callers)
	}
}

// TestVMOutOfMemoryReason: a container killed by the OOM killer far below
// its cap (sampled peak under half of it) was the kernel's pick in a full
// VM or host, not a job over its cap; exit 137 either way.
func TestVMOutOfMemoryReason(t *testing.T) {
	s := &supervisor{spec: superSpec{Node: "devmac", MemMax: 8 << 30, MemDefault: true, Docker: &dockerStep{CLI: "docker"}}}
	where := "devmac"
	if s.memWhere() != "devmac" {
		where = "devmac's Linux VM"
	}
	// Without the kernel's counters (a container in a Mac's VM): the
	// wording and exit as before, and no restart on the guess (review C1).
	ex := s.mainExit(stepResult{code: 137, oom: true, peak: 1 << 30, peakSeen: true})
	want := "the kernel's out-of-memory killer ended the job on devmac: " + where + " ran out of memory and took this job (its highest measured use was 1 GiB of its 8 GiB cap)"
	if ex.Code != 137 || ex.Signal != "KILL" || ex.Reason != want || ex.Evicted || ex.RuntimeOOM {
		t.Errorf("far below its cap, no counters: %+v\nwant %q, no restart", ex, want)
	}
	// At its cap: the cap message.
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 7 << 30, peakSeen: true}); ex.Code != 137 || !strings.HasPrefix(ex.Reason, "job hit its 8 GiB memory cap on devmac") {
		t.Errorf("at its cap: %+v", ex)
	}
	// No measurement of its own (only the docker CLI's rusage): no claim
	// that the VM ran out.
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 40 << 20}); !strings.HasPrefix(ex.Reason, "job hit its 8 GiB memory cap") {
		t.Errorf("unmeasured: %+v", ex)
	}
}

// TestBorrowerOutOfMemoryReason (SPEC §6.3): a job on lent memory that
// the kernel ended says it ran on borrowed memory and how to avoid it,
// with or without a cap of its own; at its own cap it is the cap.
func TestBorrowerOutOfMemoryReason(t *testing.T) {
	const want = "job ended because box ran short of memory it had borrowed (jobs there grew back into what they had lent); rerun it, or run the jobs that must not be squeezed with --firm"
	s := &supervisor{spec: superSpec{Node: "box", MemMax: 8 << 30, Borrower: true}}
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 3 << 30, peakSeen: true}); ex.Reason != want || ex.Code != 137 || !ex.Evicted {
		t.Errorf("below its cap: %+v (an eviction: SPEC §6.1 step 8)", ex)
	}
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 3 << 30}); ex.Reason != want {
		t.Errorf("unmeasured: %+v", ex)
	}
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 8 << 30, peakSeen: true}); !strings.HasPrefix(ex.Reason, "job hit its 8 GiB memory cap on box") || ex.Evicted {
		t.Errorf("at its cap: %+v (its own cap: no eviction)", ex)
	}
	s.spec.MemMax = 0
	if ex := s.mainExit(stepResult{code: 143, oom: true}); ex.Reason != want || !ex.Evicted {
		t.Errorf("no cap of its own: %+v", ex)
	}
	// Not a borrower, no cap: the machine ran out as a whole; restartable
	// like a lending end (SPEC §6.8), and said so.
	s.spec.Borrower = false
	if ex := s.mainExit(stepResult{code: 143, oom: true}); strings.Contains(ex.Reason, "borrowed") || !ex.Evicted || !ex.RuntimeOOM ||
		!strings.Contains(ex.Reason, "ran out of memory") {
		t.Errorf("not a borrower: %+v", ex)
	}
}

// TestCapAboveTheRuntimeIsNoCapBreach (2026-11-20): a job
// with an 8 GiB cap in a 7.7 GiB VM was recorded as "hit its 8 GiB memory
// cap"; a cap at or above all the memory of the kernel the job runs on can
// never be reached first. Its end says the VM ran out and is restartable;
// a cap below it, reached, stays the cap.
func TestCapAboveTheRuntimeIsNoCapBreach(t *testing.T) {
	s := &supervisor{spec: superSpec{Node: "box", MemMax: 8 << 30, RuntimeMem: 7921 << 20, Docker: &dockerStep{CLI: "docker"}}}
	ex := s.mainExit(stepResult{code: 137, oom: true, peak: 5 << 30, peakSeen: true})
	if strings.Contains(ex.Reason, "hit its") || !strings.Contains(ex.Reason, "ran out of memory as a whole") ||
		!strings.Contains(ex.Reason, "its 8 GiB cap is more than the 7.7 GiB") || !ex.Evicted || !ex.RuntimeOOM || ex.Code != 137 {
		t.Errorf("cap above the VM: %+v", ex)
	}
	s.spec.MemMax = 6 << 30
	if ex := s.mainExit(stepResult{code: 137, oom: true, peak: 6 << 30, peakSeen: true}); !strings.HasPrefix(ex.Reason, "job hit its 6 GiB memory cap on box") || ex.Evicted || ex.RuntimeOOM {
		t.Errorf("at a cap below the VM: %+v", ex)
	}
}

// TestCtrOOMScoreInRealContainer (KRAN_TEST_DOCKER=1): Docker applies the
// score to the container's processes, as the kernel reads it.
func TestCtrOOMScoreInRealContainer(t *testing.T) {
	dockerTests(t)
	const image = "alpine:3.24.3"
	cli := dockerCLIForTests()
	if exec.Command(cli, "image", "inspect", image).Run() != nil {
		t.Skipf("image %s not present (no pull in tests)", image)
	}
	for _, c := range []struct {
		spec superSpec
		want string
	}{{superSpec{MemMax: 256 << 20, MemDefault: true, CPUs: 1}, "900"}, {superSpec{MemMax: 256 << 20, CPUs: 1}, "500"}} {
		args := append([]string{"run", "--rm", "--pull", "never", "--label", "kran.ns=kran-test"}, ctrLimitArgs(&c.spec, false)...)
		args = append(args, image, "cat", "/proc/self/oom_score_adj")
		out, err := exec.CommandContext(context.Background(), cli, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %q: %v: %s", args, err, out)
		}
		if got := strings.TrimSpace(string(out)); got != c.want {
			t.Errorf("oom_score_adj in the container %q, want %s", got, c.want)
		}
	}
}

// TestProxyOOMScoreRewriteInvariant: what a job creates through kran's
// Docker proxy (a test database, a compose service) gets at least the
// job's own score, exactly: (a) none asked → the job's, (b) lower → the
// job's, (c) higher → kept, (d) negative → the job's, (e) OomKillDisable →
// dropped. Score 0 (rootless Docker, or no score) changes nothing.
func TestProxyOOMScoreRewriteInvariant(t *testing.T) {
	type tc struct {
		name, hc string
		want     map[string]any
	}
	for _, score := range []int{ctrOOMScoreBorrower, ctrOOMScoreDefault, ctrOOMScoreExplicit} {
		s := float64(score)
		higher := float64(score)
		if score < 1000 {
			higher = float64(score + 50)
		}
		for _, c := range []tc{
			{"(a) none asked", `{"Memory":1073741824}`, map[string]any{"Memory": float64(1 << 30), "OomScoreAdj": s}},
			{"(a) no HostConfig", ``, map[string]any{"OomScoreAdj": s}},
			{"(b) lower asked", `{"OomScoreAdj":100}`, map[string]any{"OomScoreAdj": s}},
			// At 1000 nothing higher exists (Docker refuses more): equal is kept.
			{"(c) higher (or equal at 1000) asked", `{"OomScoreAdj":` + strconv.Itoa(int(higher)) + `}`, map[string]any{"OomScoreAdj": higher}},
			{"(d) negative asked", `{"OomScoreAdj":-1000}`, map[string]any{"OomScoreAdj": s}},
			{"(e) OomKillDisable", `{"OomKillDisable":true,"OomScoreAdj":-500}`, map[string]any{"OomKillDisable": false, "OomScoreAdj": s}},
		} {
			body := `{"Image":"postgres:17"}`
			if c.hc != "" {
				body = `{"Image":"postgres:17","HostConfig":` + c.hc + `}`
			}
			out, _, err := rewriteCreateContainer(nil, score, []byte(body))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Image      string
				HostConfig map[string]any
			}
			if err := json.Unmarshal(out, &got); err != nil {
				t.Fatal(err)
			}
			if got.Image != "postgres:17" || !reflect.DeepEqual(got.HostConfig, c.want) {
				t.Errorf("score %d %s: HostConfig %v, want %v", score, c.name, got.HostConfig, c.want)
			}
		}
	}
	for _, body := range []string{`{"Image":"postgres:17"}`, `{"Image":"x","HostConfig":{"OomScoreAdj":-1000,"OomKillDisable":true}}`} {
		if out, changed, _ := rewriteCreateContainer(nil, 0, []byte(body)); changed || string(out) != body {
			t.Errorf("no score: %s became %s", body, out)
		}
	}
	for v, want := range map[string]int{"1000": 1000, "500": 500, "": 0, "0": 0, "-500": 0, "1001": 0, "x": 0} {
		if got := proxyOOMScore(v); got != want {
			t.Errorf("KRAN_INIT_OOM_SCORE=%q: %d, want %d", v, got, want)
		}
	}
}

// TestProxyOutlivingContainerGetsDockersZero (SPEC §6.8): a container a job
// creates with a restart policy that outlives the job ("always",
// "unless-stopped": a test database server, a compose service meant to
// stay) gets Docker's 0, never the job's score: it serves every later job,
// and on 2026-11-20 five such servers created by a --mem job at 500 were
// what a full VM ended first, every time. A higher score asked for is
// kept, a negative one raised to 0, OomKillDisable dropped. Any other
// policy ("no", "on-failure", none) keeps the job's score.
func TestProxyOutlivingContainerGetsDockersZero(t *testing.T) {
	type tc struct {
		name, hc string
		want     map[string]any
	}
	for _, score := range []int{ctrOOMScoreBorrower, ctrOOMScoreDefault, ctrOOMScoreExplicit, ctrOOMScoreLender} {
		for _, policy := range []string{"always", "unless-stopped"} {
			rp := `"RestartPolicy":{"Name":"` + policy + `"}`
			rpv := map[string]any{"Name": policy}
			for _, c := range []tc{
				{"none asked", `{` + rp + `}`, map[string]any{"RestartPolicy": rpv}},
				{"negative asked", `{` + rp + `,"OomScoreAdj":-900}`, map[string]any{"RestartPolicy": rpv, "OomScoreAdj": float64(0)}},
				{"higher asked", `{` + rp + `,"OomScoreAdj":800}`, map[string]any{"RestartPolicy": rpv, "OomScoreAdj": float64(800)}},
				{"OomKillDisable", `{` + rp + `,"OomKillDisable":true}`, map[string]any{"RestartPolicy": rpv, "OomKillDisable": false}},
			} {
				out, _, err := rewriteCreateContainer(nil, score, []byte(`{"Image":"postgres:17","HostConfig":`+c.hc+`}`))
				if err != nil {
					t.Fatal(err)
				}
				var got struct{ HostConfig map[string]any }
				if err := json.Unmarshal(out, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.HostConfig, c.want) {
					t.Errorf("score %d, %s, %s: HostConfig %v, want %v", score, policy, c.name, got.HostConfig, c.want)
				}
			}
		}
		for _, hc := range []string{`{"RestartPolicy":{"Name":"no"}}`, `{"RestartPolicy":{"Name":"on-failure","MaximumRetryCount":3}}`, `{"RestartPolicy":{}}`, `{}`} {
			out, _, err := rewriteCreateContainer(nil, score, []byte(`{"Image":"x","HostConfig":`+hc+`}`))
			if err != nil || !strings.Contains(string(out), `"OomScoreAdj":`+strconv.Itoa(score)) {
				t.Errorf("score %d, %s: %s %v, want the job's score", score, hc, out, err)
			}
		}
		// Another spelling of RestartPolicy could read differently to
		// Docker (it folds case): refused, as for the score's own keys.
		for _, hc := range []string{`{"restartpolicy":{"Name":"always"}}`, `{"RestartPolicy":{"Name":"no"},"RestartPolicy":{"Name":"always"}}`} {
			if out, _, err := rewriteCreateContainer(nil, score, []byte(`{"Image":"x","HostConfig":`+hc+`}`)); err == nil {
				t.Errorf("score %d, %s: passed as %s", score, hc, out)
			}
		}
	}
}

// TestProxyOOMScoreOnlyOnCreate: through the running proxy, a create gets
// the score; an update, an exec and a list of containers pass unchanged.
func TestProxyOOMScoreOnlyOnCreate(t *testing.T) {
	dir, err := os.MkdirTemp("", "kdo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	upSock, proxySock := filepath.Join(dir, "up.sock"), filepath.Join(dir, "p.sock")
	seen := fakeDockerUpstream(t, upSock)
	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	go serveDockerProxy(ln, upSock, testMaps, ctrOOMScoreExplicit)
	t.Cleanup(func() { ln.Close() })
	cl := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", proxySock)
	}}}
	post := func(p, body string) string {
		resp, err := cl.Post("http://docker"+p, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
		return <-seen
	}
	if got := post("/v1.47/containers/create?name=pg", `{"Image":"postgres:17","HostConfig":{"OomScoreAdj":-900}}`); !strings.Contains(got, `"OomScoreAdj":500`) || strings.Contains(got, "-900") {
		t.Errorf("create: upstream saw %s", got)
	}
	for _, c := range []struct{ path, body string }{
		{"/v1.47/containers/pg/update", `{"OomKillDisable":true}`},
		{"/v1.47/containers/pg/exec", `{"Cmd":["true"]}`},
	} {
		if got := post(c.path, c.body); got != "POST "+c.path+" "+c.body {
			t.Errorf("%s changed: upstream saw %s", c.path, got)
		}
	}
	resp, err := cl.Get("http://docker/v1.47/containers/json")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := <-seen; got != "GET /v1.47/containers/json " {
		t.Errorf("list changed: upstream saw %q", got)
	}
}

// TestProxyOOMScoreRealSibling (KRAN_TEST_DOCKER=1): kran's proxy in front
// of this machine's real Docker, as a job's /var/run/docker.sock; a sibling
// the "job" creates asking a negative score reads the job's score inside.
func TestProxyOOMScoreRealSibling(t *testing.T) {
	dockerTests(t)
	const image = "alpine:3.24.3"
	cli := dockerCLIForTests()
	if exec.Command(cli, "image", "inspect", image).Run() != nil {
		t.Skipf("image %s not present (no pull in tests)", image)
	}
	up := "/var/run/docker.sock"
	if _, err := os.Stat(up); err != nil {
		t.Skip("no Docker socket at /var/run/docker.sock")
	}
	dir, err := os.MkdirTemp("", "kdr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	go serveDockerProxy(ln, up, nil, ctrOOMScoreDefault)
	t.Cleanup(func() { ln.Close() })
	cmd := exec.Command(cli, "--host", "unix://"+sock, "run", "--rm", "--pull", "never", "--label", "kran.ns=kran-test",
		"--oom-score-adj", "-500", image, "cat", "/proc/self/oom_score_adj")
	cmd.Env = append(os.Environ(), "DOCKER_CONTEXT=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sibling through the proxy: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "1000" {
		t.Errorf("sibling's oom_score_adj %q, want the job's 1000", got)
	}
	// A server the job leaves running for later jobs (--restart
	// unless-stopped) is the machine's: Docker's 0.
	name := fmt.Sprintf("kran-test-outlives-%d", os.Getpid())
	t.Cleanup(func() { exec.Command(cli, "rm", "--force", name).Run() })
	run := exec.Command(cli, "--host", "unix://"+sock, "run", "--detach", "--pull", "never", "--name", name, "--label", "kran.ns=kran-test",
		"--restart", "unless-stopped", "--oom-score-adj", "-500", image, "sleep", "60")
	run.Env = cmd.Env
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("server through the proxy: %v: %s", err, out)
	}
	got, err := exec.Command(cli, "exec", name, "cat", "/proc/1/oom_score_adj").CombinedOutput()
	if err != nil || strings.TrimSpace(string(got)) != "0" {
		t.Errorf("server's oom_score_adj %q (%v), want Docker's 0", got, err)
	}
}

// TestNativeKillOrder (SPEC §6.3): a native job started by the supervisor
// gets the same order as a local one: a borrower 1000, an ordinary job on
// a machine that lends memory 500, a lender 100 (the last of kran's jobs);
// on a machine that does not lend memory an ordinary job keeps the score
// it inherits. Only ever raised: where the test inherits more, the job
// keeps that.
func TestNativeKillOrder(t *testing.T) {
	inherited := 0
	if b, err := os.ReadFile("/proc/self/oom_score_adj"); err == nil {
		inherited, _ = strconv.Atoi(strings.TrimSpace(string(b)))
	}
	te := newTestEnv(t)
	ref := te.slot(testRepo, map[string]string{"f": "x"}, proto.RuntimeNative)
	for _, tc := range []struct {
		name                              string
		borrower, lender, kept, lendingMe bool
		want                              int // -1: the inherited score
	}{
		{"borrower", true, false, false, true, 1000},
		{"ordinary job where memory is lent", false, false, false, true, 500},
		{"lender", false, true, false, true, 100},
		{"firm or hold-class job where memory is lent", false, false, true, true, 50},
		{"ordinary job, no memory lent", false, false, false, false, -1},
	} {
		p := te.start(ref, []string{"cat", "/proc/self/oom_score_adj"}, func(r *StartRequest) {
			r.Borrower, r.LendsMem, r.Kept, r.NodeLendsMem = tc.borrower, tc.lender, tc.kept, tc.lendingMe
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		p.Wait(ctx)
		cancel()
		r := p.Output(0)
		out, _, _ := collect(t, r)
		r.Close()
		want := strconv.Itoa(inherited)
		if tc.want >= 0 {
			want = strconv.Itoa(max(inherited, tc.want))
		}
		if got := strings.TrimSpace(out); got != want {
			t.Errorf("%s: oom_score_adj %q, want %s", tc.name, got, want)
		}
	}
	if !(ctrOOMScoreDefault > ctrOOMScoreLender && ctrOOMScoreExplicit > ctrOOMScoreLender && ctrOOMScoreLender > 0) {
		t.Errorf("containers: kran's ordinary jobs (%d, %d) must rank above a lender (%d), the lender above the owner's own (0)",
			ctrOOMScoreDefault, ctrOOMScoreExplicit, ctrOOMScoreLender)
	}
}

// TestOOMEndByTheKernelsCounters (review C1): where the job cgroup's
// memory.events can be read, the end follows it, not the sampled peak. A
// job that jumps from under half its cap to the cap between two samples
// hit its own cap ("oom" counted): the cap message, no restart. A kill
// without a hit of its limit ("oom_kill" only) is the machine running out:
// restartable, whatever the peak.
func TestOOMEndByTheKernelsCounters(t *testing.T) {
	s := &supervisor{spec: superSpec{Node: "box", MemMax: 8 << 30, Docker: &dockerStep{CLI: "docker"}}}
	jump := s.mainExit(stepResult{code: 137, oom: true, peak: 1 << 30, peakSeen: true, oomWhy: oomOwnLimit})
	if !strings.HasPrefix(jump.Reason, "job hit its 8 GiB memory cap on box") || jump.Evicted || jump.RuntimeOOM || !jump.OwnCap {
		t.Errorf("a jump to its own cap between samples: %+v", jump)
	}
	wide := s.mainExit(stepResult{code: 137, oom: true, peak: 7 << 30, peakSeen: true, oomWhy: oomWider})
	if !strings.Contains(wide.Reason, "ran out of memory as a whole") || !strings.Contains(wide.Reason, "the kernel's counters show no hit of its 8 GiB cap") ||
		!wide.Evicted || !wide.RuntimeOOM || wide.OwnCap {
		t.Errorf("a wider OOM near its cap: %+v", wide)
	}
	for in, want := range map[string]oomWhy{
		"oom 0\noom_kill 0\n":                       oomUnknown,
		"low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\n": oomOwnLimit,
		"oom 0\noom_kill 1\noom_group_kill 0\n":     oomWider,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "memory.events"), []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := oomWhyOf(memEvents{ok: true}, readMemEvents(dir)); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
	}
	if oomWhyOf(memEvents{ok: true}, readMemEvents(t.TempDir())) != oomUnknown {
		t.Error("no memory.events: not unknown")
	}
}

// TestCaplessNativeJobThatFilledTheSliceIsNotRestarted (review G1): a
// native job without a cap that the machine's OOM killer ended starts again
// (once, at its origin), unless it used the most memory of the jobs in its
// slice at its last sample: then it most likely filled the slice itself.
func TestCaplessNativeJobThatFilledTheSliceIsNotRestarted(t *testing.T) {
	slice := t.TempDir()
	scope := filepath.Join(slice, "kran-job-a.scope")
	other := filepath.Join(slice, "kran-local-b.scope")
	for _, d := range []string{filepath.Join(scope, "job"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put := func(dir string, n int64) {
		if err := os.WriteFile(filepath.Join(dir, "memory.current"), []byte(strconv.FormatInt(n, 10)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put(scope, 6<<30)
	put(other, 1<<30)
	if !largestInSlice(scope) {
		t.Fatal("6 GiB beside 1 GiB is not the largest")
	}
	put(other, 7<<30)
	if largestInSlice(scope) {
		t.Fatal("6 GiB beside 7 GiB is the largest")
	}
	s := &supervisor{spec: superSpec{Node: "box"}, cg: &jobCgroup{dir: filepath.Join(scope, "job")}}
	s.largest = true
	if ex := s.mainExit(stepResult{code: 137, oom: true}); ex.Evicted || ex.RuntimeOOM || !strings.Contains(ex.Reason, "used the most memory of kran's jobs there") {
		t.Errorf("the slice's largest user: %+v", ex)
	}
	s.largest = false
	if ex := s.mainExit(stepResult{code: 137, oom: true}); !ex.Evicted || !ex.RuntimeOOM {
		t.Errorf("another job's victim: %+v", ex)
	}
}

// TestProxyLabelsWhatAJobCreates (review, visibility): every container a
// job creates through kran's Docker proxy carries kran.created_by=<job>,
// with or without a score, its own labels kept; the node lists it by that
// with the containers it counts that are not kran's. Without a job (an
// older kran-init) nothing is added.
func TestProxyLabelsWhatAJobCreates(t *testing.T) {
	for _, score := range []int{0, ctrOOMScoreLender} {
		out, changed, err := rewriteCreate(nil, score, "0hqjob1", []byte(`{"Image":"postgres:17","Labels":{"app":"db"},"HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}}}`))
		var got struct{ Labels map[string]string }
		if err != nil || !changed || json.Unmarshal(out, &got) != nil || got.Labels["kran.created_by"] != "0hqjob1" || got.Labels["app"] != "db" {
			t.Errorf("score %d: %s %v %v", score, out, changed, err)
		}
		out, _, err = rewriteCreate(nil, score, "0hqjob1", []byte(`{"Image":"x"}`))
		if err != nil || !strings.Contains(string(out), `"Labels":{"kran.created_by":"0hqjob1"}`) {
			t.Errorf("score %d, no labels of its own: %s %v", score, out, err)
		}
	}
	body := `{"Image":"x"}`
	if out, changed, _ := rewriteCreate(nil, 0, "", []byte(body)); changed || string(out) != body {
		t.Errorf("no job: %s", out)
	}
	// Labels in another spelling, or twice, could read to Docker as a body
	// without kran's label (it takes the later key): refused, with or
	// without a score (review, OOM round 2, F4).
	for _, b := range []string{`{"Image":"x","labels":{"a":"b"}}`, `{"Image":"x","Labels":{"a":"b"},"Labels":{"c":"d"}}`} {
		for _, score := range []int{0, ctrOOMScoreLender} {
			if out, _, err := rewriteCreate(nil, score, "0hqjob1", []byte(b)); err == nil {
				t.Errorf("score %d, %s: passed as %s", score, b, out)
			}
		}
		// Without a job and a score the proxy reads nothing (as before).
		if out, changed, _ := rewriteCreate(nil, 0, "", []byte(b)); changed || string(out) != b {
			t.Errorf("no job, no score, %s: changed to %s", b, out)
		}
	}

	dir, err := os.MkdirTemp("", "kdl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	upSock, proxySock := filepath.Join(dir, "up.sock"), filepath.Join(dir, "p.sock")
	seen := fakeDockerUpstream(t, upSock)
	ln, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	go serveDockerProxyFor(ln, upSock, nil, 0, "0hqjob2")
	t.Cleanup(func() { ln.Close() })
	cl := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", proxySock)
	}}}
	resp, err := cl.Post("http://docker/v1.47/containers/create?name=pg", "application/json", strings.NewReader(`{"Image":"postgres:17"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := <-seen; !strings.Contains(got, `"kran.created_by":"0hqjob2"`) {
		t.Errorf("through the proxy: upstream saw %s", got)
	}
}

// onlyCPUs reports whether a docker CLI call's string literals are
// "update" and "--cpus" alone (the figure and the name are not literals).
func onlyCPUs(call *ast.CallExpr) bool {
	// dk.run(ctx, nil, "update", "--cpus", figure, name): exactly that,
	// and no spread of further arguments.
	if call.Ellipsis.IsValid() || len(call.Args) != 6 {
		return false
	}
	for _, a := range call.Args {
		bl, ok := a.(*ast.BasicLit)
		if !ok || bl.Kind != token.STRING {
			continue
		}
		if bl.Value != `"update"` && bl.Value != `"--cpus"` {
			return false
		}
	}
	return true
}

// onlyNanoCPUsAPI reports whether fd posts to Docker's /update API with a
// struct literal containing only a single NanoCpus field (no kill-order or
// memory fields).
func onlyNanoCPUsAPI(fd *ast.FuncDecl) bool {
	if fd == nil {
		return false
	}
	var posts int
	ok := true
	ast.Inspect(fd, func(n ast.Node) bool {
		call, isCall := n.(*ast.CallExpr)
		if !isCall {
			return true
		}
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel || sel.Sel.Name != "postJSON" {
			return true
		}
		posts++
		if len(call.Args) != 3 {
			ok = false
			return false
		}
		cl, isLit := call.Args[2].(*ast.CompositeLit)
		if !isLit {
			ok = false
			return false
		}
		st, isStruct := cl.Type.(*ast.StructType)
		if !isStruct || st.Fields == nil || len(st.Fields.List) != 1 {
			ok = false
			return false
		}
		f := st.Fields.List[0]
		if len(f.Names) != 1 || f.Names[0].Name != "NanoCpus" {
			ok = false
			return false
		}
		if f.Tag == nil || f.Tag.Value != "`json:\"NanoCpus\"`" {
			ok = false
			return false
		}
		return true
	})
	return posts == 1 && ok
}
