package estimate

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/store"
)

func TestFamily(t *testing.T) {
	cases := []struct {
		argv []string
		want string
	}{
		{[]string{"go", "test", "./..."}, "go-test"},
		{[]string{"/usr/local/go/bin/go", "test", "-race", "-count=1", "-run", "^TestScheduler(Fair|Starve)$", "./internal/scheduler/..."}, "go-test"},
		{[]string{"go", "-C", "sub", "test", "./..."}, "go-test"},
		{[]string{"gotestsum", "--format", "dots", "--", "-race", "./..."}, "go-test"},
		{[]string{"go", "vet", "./..."}, "go-build"},
		{[]string{"go", "build", "-o", "bin/kran", "./cmd/kran"}, "go-build"},
		{[]string{"go", "mod", "tidy"}, "other"},
		{[]string{"golangci-lint", "run"}, "go-build"},
		{[]string{"pnpm", "vitest", "run", "--reporter=dot"}, "vitest"},
		{[]string{"pnpm", "exec", "vitest", "run", "src/foo.test.ts"}, "vitest"},
		{[]string{"npx", "vitest", "--run"}, "vitest"},
		{[]string{"npx", "--yes", "jest", "--ci"}, "jest"},
		{[]string{"pnpm", "test"}, "js-test"},
		{[]string{"npm", "run", "test:unit"}, "js-test"},
		{[]string{"yarn", "build"}, "js-build"},
		{[]string{"pnpm", "--filter", "web", "build"}, "js-build"},
		{[]string{"pnpm", "install", "--frozen-lockfile"}, "other"},
		{[]string{"pnpm", "run", "typecheck"}, "tsc"},
		{[]string{"next", "build"}, "next-build"},
		{[]string{"pnpm", "next", "build"}, "next-build"},
		{[]string{"npx", "next", "build", "--no-lint"}, "next-build"},
		{[]string{"next", "dev"}, "other"},
		{[]string{"tsc", "--noEmit", "-p", "."}, "tsc"},
		{[]string{"npx", "tsc", "-b"}, "tsc"},
		{[]string{"docker", "build", "-t", "kran-dev/app:latest", "."}, "docker-build"},
		{[]string{"docker", "buildx", "build", "--platform", "linux/arm64", "."}, "docker-build"},
		{[]string{"docker", "compose", "build", "api"}, "docker-build"},
		{[]string{"docker", "compose", "up"}, "other"},
		{[]string{"docker", "run", "--rm", "alpine"}, "other"},
		{[]string{"pytest", "-x", "-k", "test_sched and not slow", "tests/"}, "pytest"},
		{[]string{"python3", "-m", "pytest", "-n", "auto"}, "pytest"},
		{[]string{"uv", "run", "pytest", "tests/unit"}, "pytest"},
		{[]string{"poetry", "run", "pytest"}, "pytest"},
		{[]string{"cargo", "test", "--workspace"}, "cargo"},
		{[]string{"cargo", "+nightly", "build", "--release"}, "cargo"},
		{[]string{"cargo", "nextest", "run"}, "cargo"},
		{[]string{"cargo", "fmt"}, "other"},
		{[]string{"make", "-j8", "test"}, "make"},
		{[]string{"env", "CGO_ENABLED=0", "GOOS=darwin", "go", "build", "./..."}, "go-build"},
		{[]string{"CI=1", "pnpm", "test"}, "js-test"},
		{[]string{"time", "nice", "-n", "10", "go", "test", "./..."}, "go-test"},
		{[]string{"timeout", "-s", "KILL", "10m", "go", "test", "./..."}, "go-test"},
		{[]string{"mise", "exec", "node@24", "--", "pnpm", "build"}, "js-build"},
		{[]string{"bash", "-c", "cd web && pnpm install && pnpm build"}, "js-build"},
		{[]string{"/bin/zsh", "-c", "go vet ./... && go test -race ./..."}, "go-test"},
		{[]string{"sh", "-c", "echo 'go test ./...'"}, "other"},
		{[]string{"vllm", "serve", "Qwen/Qwen3-8B", "--gpu-memory-utilization", "0.5"}, "vllm"},
		{[]string{"python", "train.py"}, "other"},
		{[]string{"ls"}, "other"},
		{nil, "other"},
	}
	for _, c := range cases {
		if got := family(c.argv); got != c.want {
			t.Errorf("family(%q) = %q, want %q", c.argv, got, c.want)
		}
	}
}

func TestFingerprintNormalization(t *testing.T) {
	base := proto.JobSpec{
		Argv:      []string{"go", "test", "-count=1", "-run", "^TestA$", "./..."},
		Cwd:       "/home/u/src/kran",
		Workspace: proto.Workspace{Root: "/home/u/src/kran", RepoID: "repo1"},
	}
	fp := fingerprint(&base)
	if len(fp) != 32 {
		t.Fatalf("fingerprint length %d", len(fp))
	}
	same := func(mut func(*proto.JobSpec)) string {
		s := base
		s.Argv = append([]string(nil), base.Argv...)
		mut(&s)
		return fingerprint(&s)
	}
	equal := map[string]func(*proto.JobSpec){
		"abs go path": func(s *proto.JobSpec) { s.Argv[0] = "/usr/local/go/bin/go" },
		"other worktree same repo": func(s *proto.JobSpec) {
			s.Workspace.Root = "/home/u/src/kran-wt/a"
			s.Cwd = "/home/u/src/kran-wt/a"
		},
	}
	for name, mut := range equal {
		if got := same(mut); got != fp {
			t.Errorf("%s: fingerprint changed", name)
		}
	}
	differ := map[string]func(*proto.JobSpec){
		"-run regex":   func(s *proto.JobSpec) { s.Argv[4] = "^TestB$" },
		"-count":       func(s *proto.JobSpec) { s.Argv[2] = "-count=5" },
		"package":      func(s *proto.JobSpec) { s.Argv[5] = "./internal/..." },
		"other repo":   func(s *proto.JobSpec) { s.Workspace.RepoID = "repo2" },
		"subdirectory": func(s *proto.JobSpec) { s.Workspace.Rel = "internal" },
	}
	for name, mut := range differ {
		if got := same(mut); got == fp {
			t.Errorf("%s: fingerprint should change", name)
		}
	}

	// Values that vary per run are normalized away.
	pairs := [][2][]string{
		{{"go", "test", "-coverprofile=/tmp/cover123/c.out", "./..."}, {"go", "test", "-coverprofile=/tmp/go-build998/c.out", "./..."}},
		{{"pytest", "--basetemp", "/var/folders/xy/abc/T/pytest-77"}, {"pytest", "--basetemp", "/var/folders/qq/zzz/T/pytest-78"}},
		{{"node", "bench.js", "--seed", "1729587345123"}, {"node", "bench.js", "--seed", "1729587399999"}},
		{{"docker", "build", "-t", "app:3f2a9c1e5b7d4a60", "."}, {"docker", "build", "-t", "app:9be0c41d22aa7f13", "."}},
		{{"run.sh", "--id", "6f1c2b8e-4a5d-4e3f-9b1a-2c3d4e5f6a7b"}, {"run.sh", "--id", "00000000-1111-4222-8333-444455556666"}},
		{{"go", "test", "./...", "-args", "-dir=/home/u/src/kran/testdata"}, {"go", "test", "./...", "-args", "-dir=/home/u/src/kran/testdata"}},
	}
	for _, p := range pairs {
		a := base
		a.Argv = p[0]
		b := base
		b.Argv = p[1]
		if fingerprint(&a) != fingerprint(&b) {
			t.Errorf("%q vs %q: should share a fingerprint", p[0], p[1])
		}
	}
	// Short numbers are meaningful (-p 4, -count=3).
	a, b := base, base
	a.Argv = []string{"go", "test", "-p", "4"}
	b.Argv = []string{"go", "test", "-p", "8"}
	if fingerprint(&a) == fingerprint(&b) {
		t.Error("-p 4 vs -p 8 must differ")
	}
	// --sh strings ignore the user's login shell and whitespace.
	a, b = base, base
	a.Shell, a.Argv = "go vet ./...  &&  go test ./...", []string{"/bin/zsh", "-c", "go vet ./...  &&  go test ./..."}
	b.Shell, b.Argv = "go vet ./... && go test ./...", []string{"/bin/bash", "-c", "go vet ./... && go test ./..."}
	if fingerprint(&a) != fingerprint(&b) {
		t.Error("shell strings should share a fingerprint")
	}
}

func TestFamilyDefaultsScaledToNode(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	cases := []struct {
		argv     []string
		nodeCPUs int
		cpus     float64
		mem      int64
		source   string
	}{
		{[]string{"go", "test", "./..."}, 20, 8, 4 * gib, "family:go-test"},
		{[]string{"go", "test", "./..."}, 4, 4, 4 * gib, "family:go-test"},
		{[]string{"go", "test", "-race", "./..."}, 20, 8, 6 * gib, "family:go-test"},
		{[]string{"go", "vet", "./..."}, 20, 4, 2 * gib, "family:go-build"},
		{[]string{"next", "build"}, 28, 4, 6 * gib, "family:next-build"},
		{[]string{"pnpm", "vitest", "run"}, 28, 4, 4 * gib, "family:vitest"},
		{[]string{"tsc", "--noEmit"}, 28, 2, 3 * gib, "family:tsc"},
		{[]string{"pytest"}, 28, 2, 2 * gib, "family:pytest"},
		{[]string{"docker", "build", "."}, 28, 4, 4 * gib, "family:docker-build"},
		{[]string{"cargo", "build"}, 6, 6, 4 * gib, "family:cargo"},
		{[]string{"make", "-j", "12"}, 28, 12, 2 * gib, "family:make"},
		{[]string{"make", "-j64"}, 20, 20, 2 * gib, "family:make"},
		{[]string{"./script.sh"}, 28, 1, 1 * gib, "family:other"},
	}
	for _, c := range cases {
		spec := &proto.JobSpec{Argv: c.argv, Workspace: proto.Workspace{RepoID: "r"}}
		est := e.Estimate(spec, "", c.nodeCPUs)
		if est.CPUs != c.cpus || est.Mem != c.mem || est.Source != c.source || est.Samples != 0 {
			t.Errorf("%q on %d cpus: got %+v, want cpus=%v mem=%d %s", c.argv, c.nodeCPUs, est, c.cpus, c.mem, c.source)
		}
	}
	gpu := &proto.JobSpec{Argv: []string{"python", "infer.py"}, Req: proto.Requirements{GPU: true}}
	if est := e.Estimate(gpu, "", 20); est.Mem != 8*gib || est.CPUs != 2 {
		t.Errorf("gpu other: %+v", est)
	}
	// Unknown is not short (SPEC §6.6): a command kran has never seen,
	// often a wrapper script that runs for many minutes, is estimated at 10
	// minutes and says its duration is a family default.
	unknown := e.Estimate(&proto.JobSpec{Argv: []string{"bash", "scripts/whole.sh"}}, "", 20)
	if unknown.Duration != 600 || unknown.DurationSource != "family:other" {
		t.Errorf("an unknown command: %v s from %q, want 600 s from family:other", unknown.Duration, unknown.DurationSource)
	}
}

func newTestStore(t *testing.T) store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "kran.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

var t0 = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)

func finished(spec proto.JobSpec, fp, node string, state proto.JobState, wall, cpuSec float64, peak int64, at time.Time) *proto.Job {
	return &proto.Job{
		Spec: spec, State: state, Node: node, Origin: "gx10", Local: node == "gx10",
		Fingerprint: fp, EndedAt: at,
		Usage: proto.Usage{WallSeconds: wall, CPUSeconds: cpuSec, PeakMem: peak},
	}
}

func TestLearnedEstimate(t *testing.T) {
	st := newTestStore(t)
	e := NewWithOptions(st, Options{Self: "gx10"})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./..."}, Workspace: proto.Workspace{RepoID: "kran"}}
	fp := e.Fingerprint(&spec)

	// 10 runs: ~40 s wall, 6 cores busy, peaks 1..10 GiB.
	for i := 1; i <= 10; i++ {
		e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 40, 240, int64(i)*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	est := e.Estimate(&spec, fp, 20)
	if est.Source != "learned" || est.Samples != 10 {
		t.Fatalf("source %+v", est)
	}
	if math.Abs(est.Duration-40) > 0.01 || math.Abs(est.CPUs-6) > 0.01 {
		t.Errorf("duration/cpu: %+v", est)
	}
	if want := 9 * gib * 5 / 4; est.Mem != want { // p90 of 1..10 (nearest rank) with headroom
		t.Errorf("mem = %.2f GiB, want 11.25", float64(est.Mem)/float64(gib))
	}

	// A fresh estimator over the same store sees the same history.
	e2 := NewWithOptions(st, Options{Self: "gx10"})
	if est2 := e2.Estimate(&spec, fp, 20); !reflect.DeepEqual(est2, est) {
		t.Errorf("reload: %+v vs %+v", est2, est)
	}

	// A flag caps what was measured (SPEC §6.6): --mem 12G over a learned
	// 11.25 GiB books 11.25 GiB; --mem 8G books 8 GiB. A rule label
	// changes the source's words.
	spec.Req.Mem = 12 * gib
	if est := e.Estimate(&spec, fp, 20); est.Mem != 9*gib*5/4 || est.Source != "learned, capped by flag" || est.CPUs != 6 {
		t.Errorf("flag above the measured need: %+v", est)
	}
	spec.Req.Mem = 8 * gib
	if est := e.Estimate(&spec, fp, 20); est.Mem != 8*gib || est.Source != "learned, capped by flag" {
		t.Errorf("flag below the measured need: %+v", est)
	}
	spec.Labels = map[string]string{LabelReqSource: "rule"}
	spec.Req.CPUs = 3
	if est := e.Estimate(&spec, fp, 20); est.CPUs != 3 || est.Source != "learned, capped by rule" {
		t.Errorf("rule: %+v", est)
	}
	// Nothing measured: the flag is the booking, as before.
	fresh := proto.JobSpec{Argv: []string{"./never-ran.sh"}, Workspace: proto.Workspace{RepoID: "elsewhere"}, Req: proto.Requirements{CPUs: 4, Mem: 6 * gib}}
	if est := e.Estimate(&fresh, e.Fingerprint(&fresh), 20); est.CPUs != 4 || est.Mem != 6*gib || est.Source != "flag" {
		t.Errorf("unmeasured: %+v", est)
	}
}

// The memory estimate from a command's own runs has the repo family's
// headroom (SPEC §6.6): twenty runs peaking at 12.9 GiB book more than
// that, and a single run of 0.1 GiB of a command kran knows nothing else
// about books toward the family default, not 0.1 GiB.
func TestLearnedMemHasHeadroom(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "here"})
	spec := proto.JobSpec{Argv: []string{"./scripts/check.sh"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	peak := int64(129) * gib / 10
	for i := 0; i < 20; i++ {
		e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 120, 200, peak-int64(i)*(gib/20), t0.Add(time.Duration(i)*time.Minute)))
	}
	if est := e.Estimate(&spec, fp, 20); est.Mem < peak*6/5 { // p90 12.85 GiB with headroom
		t.Errorf("20 runs peaking at 12.9 GiB book %.1f GiB", float64(est.Mem)/float64(gib))
	}
	spec2 := proto.JobSpec{Argv: []string{"./scripts/other.sh"}, Workspace: proto.Workspace{RepoID: "r2"}}
	fp2 := e.Fingerprint(&spec2)
	def := e.Estimate(&spec2, fp2, 20).Mem
	e.Observe(finished(spec2, fp2, "here", proto.JobCanceled, 1, 0, gib/10, t0))
	got := e.Estimate(&spec2, fp2, 20).Mem
	if got < def/2 || got > def {
		t.Errorf("one 0.1 GiB run moved the estimate from %.2f to %.2f GiB; want between half the default and the default", float64(def)/float64(gib), float64(got)/float64(gib))
	}
}

func TestEWMAFollowsTrend(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	spec := proto.JobSpec{Argv: []string{"next", "build"}, Workspace: proto.Workspace{RepoID: "web"}}
	fp := e.Fingerprint(&spec)
	for i := 0; i < 10; i++ {
		e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 100, 400, 5*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	for i := 10; i < 15; i++ {
		e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 50, 200, 5*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	d := e.Estimate(&spec, fp, 20).Duration
	if d < 50 || d > 70 {
		t.Errorf("EWMA after a speedup should be near 50 s, got %.1f", d)
	}
}

func TestOOMRaisesMemory(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	spec := proto.JobSpec{Argv: []string{"pnpm", "vitest", "run"}, Workspace: proto.Workspace{RepoID: "web"}}
	fp := e.Fingerprint(&spec)
	before := e.Estimate(&spec, fp, 20)
	// OOM-killed at its 8 GiB cap after 5 s: memory must be learned even
	// though the duration is not representative.
	e.Observe(finished(spec, fp, "devmac", proto.JobFailed, 5, 10, 8*gib, t0))
	after := e.Estimate(&spec, fp, 20)
	if after.Mem != 10*gib { // 8 GiB with headroom
		t.Errorf("mem after OOM = %d, want 10 GiB", after.Mem)
	}
	if after.Duration != before.Duration {
		t.Errorf("early failure must not teach duration: %v -> %v", before.Duration, after.Duration)
	}
	// Canceled jobs: memory only. Jobs without usage: ignored.
	e.Observe(finished(spec, fp, "gx10", proto.JobCanceled, 1, 1, 9*gib, t0.Add(time.Minute)))
	e.Observe(&proto.Job{Spec: spec, Fingerprint: fp, State: proto.JobLost, Origin: "gx10"})
	if est := e.Estimate(&spec, fp, 20); est.Mem != 9*gib*5/4 || est.Samples != 2 {
		t.Errorf("after cancel: %+v", est)
	}
	// Non-terminal jobs are ignored.
	e.Observe(finished(spec, fp, "gx10", proto.JobRunning, 100, 100, 50*gib, t0))
	if est := e.Estimate(&spec, fp, 20); est.Mem != 9*gib*5/4 {
		t.Errorf("running job observed: %+v", est)
	}
}

func TestFailedFullRunTeachesDuration(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./..."}, Workspace: proto.Workspace{RepoID: "kran"}}
	fp := e.Fingerprint(&spec)
	e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 60, 300, 2*gib, t0))
	// One failing test in a full run: still representative.
	e.Observe(finished(spec, fp, "gx10", proto.JobFailed, 62, 310, 2*gib, t0.Add(time.Minute)))
	est := e.Estimate(&spec, fp, 20)
	if est.Duration < 60 || est.Duration > 62 {
		t.Errorf("duration %v", est.Duration)
	}
}

func TestSpeedPriorsAndLearning(t *testing.T) {
	scores := map[string]float64{"gx10": 1000, "devmac": 1250}
	e := NewWithOptions(nil, Options{Self: "gx10", Score: func(n string) float64 { return scores[n] }})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./..."}, Workspace: proto.Workspace{RepoID: "kran"}}
	fp := e.Fingerprint(&spec)

	if s := e.Speed(fp, "gx10"); s != 1 {
		t.Errorf("self speed %v", s)
	}
	if s := e.Speed(fp, "devmac"); math.Abs(s-0.8) > 1e-9 {
		t.Errorf("prior from single-core score: %v, want 0.8", s)
	}
	if s := e.Speed(fp, "unknown"); s != 1 {
		t.Errorf("unknown node: %v", s)
	}

	// Measured: devmac ran this job in 30 s before any gx10 run existed
	// (no ratio yet → prior), then gx10 in 60 s → ratio 0.5 blended with the
	// 0.8 prior (one run is worth 1/(1+2)), converging with more runs.
	e.Observe(finished(spec, fp, "devmac", proto.JobSucceeded, 30, 300, 2*gib, t0))
	if s := e.Speed(fp, "devmac"); math.Abs(s-0.8) > 1e-9 {
		t.Errorf("no self run yet: %v", s)
	}
	e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 60, 300, 2*gib, t0.Add(time.Minute)))
	s1 := e.Speed(fp, "devmac")
	want := math.Exp(math.Log(0.5)/3 + 2*math.Log(0.8)/3)
	if math.Abs(s1-want) > 1e-9 {
		t.Errorf("after one run: %v, want %v", s1, want)
	}
	for i := 2; i < 12; i++ {
		e.Observe(finished(spec, fp, "devmac", proto.JobSucceeded, 30, 300, 2*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	s2 := e.Speed(fp, "devmac")
	if !(s2 < s1 && s2 >= 0.5 && s2 < 0.6) {
		t.Errorf("converging: %v (after 1 run %v)", s2, s1)
	}
	// Duration estimates are origin-equivalent: devmac's 30 s runs count as 60 s here.
	if d := e.Estimate(&spec, fp, 20).Duration; d < 50 || d > 65 {
		t.Errorf("origin-equivalent duration %v", d)
	}

	// A new fingerprint of the same family inherits the family-wide ratio.
	spec2 := proto.JobSpec{Argv: []string{"go", "test", "./internal/..."}, Workspace: proto.Workspace{RepoID: "kran"}}
	fp2 := e.Fingerprint(&spec2)
	e.Estimate(&spec2, fp2, 20) // remembers the family of fp2
	if s := e.Speed(fp2, "devmac"); !(s > 0.45 && s < 0.6) {
		t.Errorf("family prior for new fingerprint: %v", s)
	}
}

func TestFamilySpeedPersists(t *testing.T) {
	st := newTestStore(t)
	e := NewWithOptions(st, Options{Self: "gx10"})
	spec := proto.JobSpec{Argv: []string{"cargo", "build"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 100, 800, gib, t0))
	e.Observe(finished(spec, fp, "devmac", proto.JobSucceeded, 70, 800, gib, t0.Add(time.Minute)))

	e2 := NewWithOptions(st, Options{Self: "gx10"})
	other := proto.JobSpec{Argv: []string{"cargo", "test"}, Workspace: proto.Workspace{RepoID: "r"}}
	ofp := e2.Fingerprint(&other)
	e2.Estimate(&other, ofp, 20)
	if s := e2.Speed(ofp, "devmac"); math.Abs(s-0.7) > 1e-9 {
		t.Errorf("persisted family speed: %v", s)
	}
}

func TestSelfInferredFromOrigin(t *testing.T) {
	e := NewWithOptions(nil, Options{})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./..."}}
	fp := e.Fingerprint(&spec)
	e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 60, 60, gib, t0))
	e.Observe(finished(spec, fp, "devmac", proto.JobSucceeded, 120, 60, gib, t0.Add(time.Minute)))
	if s := e.Speed(fp, "gx10"); s != 1 {
		t.Errorf("self: %v", s)
	}
	if s := e.Speed(fp, "devmac"); !(s > 1.3 && s <= 2) {
		t.Errorf("devmac slower: %v", s)
	}
}

func TestCacheEviction(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10"}).(*estimator)
	for i := 0; i < cacheSize+50; i++ {
		e.Speed(fmt.Sprintf("fp%d", i), "devmac")
	}
	if len(e.cache) > cacheSize {
		t.Errorf("cache grew to %d", len(e.cache))
	}
}

func TestP90(t *testing.T) {
	if p90(nil) != 0 || p90([]int64{5}) != 5 {
		t.Error("small inputs")
	}
	v := make([]int64, 20)
	for i := range v {
		v[i] = int64(20 - i)
	}
	if got := p90(v); got != 18 {
		t.Errorf("p90 of 1..20 = %d, want 18", got)
	}
}

// The learned need (SPEC §6.3): from 3 runs of the command itself, else
// from 10 runs of its family in its repository, by the same rule (the
// largest peak, p90 from ten runs, × 1.25, at least 0.6 × the largest);
// none before.
func TestLearnedNeed(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "here"})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./a/..."}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	for i := 0; i < 2; i++ {
		e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 60, 60, 2*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	if est := e.Estimate(&spec, fp, 20); est.LearnedMem != 0 {
		t.Fatalf("two runs: learned %d", est.LearnedMem)
	}
	e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 60, 60, 4*gib, t0.Add(3*time.Minute)))
	if est := e.Estimate(&spec, fp, 20); est.LearnedMem != 5*gib || est.LearnedRuns != 3 {
		t.Fatalf("three runs (largest 4 GiB): learned %.2f GiB from %d", float64(est.LearnedMem)/float64(gib), est.LearnedRuns)
	}
	// Another command of the family in the repo: its family's runs (10).
	other := proto.JobSpec{Argv: []string{"go", "test", "./b/..."}, Workspace: proto.Workspace{RepoID: "r"}}
	ofp := e.Fingerprint(&other)
	if est := e.Estimate(&other, ofp, 20); est.LearnedMem != 0 {
		t.Fatalf("3 family runs: learned %d", est.LearnedMem)
	}
	for i := 0; i < 7; i++ {
		s := proto.JobSpec{Argv: []string{"go", "test", fmt.Sprintf("./c%d/...", i)}, Workspace: proto.Workspace{RepoID: "r"}}
		e.Observe(finished(s, e.Fingerprint(&s), "here", proto.JobSucceeded, 60, 60, 3*gib, t0.Add(time.Duration(10+i)*time.Minute)))
	}
	// The ten runs peaked at 2, 2, 4 and seven times 3 GiB: p90 is 3 GiB,
	// so 3.75 GiB, not the family's high mark (4 GiB × 1.25).
	if est := e.Estimate(&other, ofp, 20); est.LearnedMem != 3*gib*5/4 || est.LearnedRuns != 10 {
		t.Fatalf("10 family runs (p90 3 GiB): learned %.2f GiB from %d", float64(est.LearnedMem)/float64(gib), est.LearnedRuns)
	}
}

// A wrapper without runs of its own gets no learned need from the
// repository's other wrappers as a whole (SPEC §6.6: they are no word about
// this command). The reading of 2026-11-20 showed such a job with "learned
// 10.3 GiB from 24 runs": the largest peak of any wrapper there, which
// would have been its lending floor above its 4 GiB flag.
func TestWrapperGetsNoLearnedNeedFromOtherWrappers(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "here"})
	mk := func(sh string) proto.JobSpec {
		return proto.JobSpec{Shell: sh, Argv: []string{"sh", "-c", sh}, Workspace: proto.Workspace{RepoID: "r"}}
	}
	for i := 0; i < 24; i++ {
		s := mk(fmt.Sprintf("bash scripts/w%d.sh", i))
		e.Observe(finished(s, e.Fingerprint(&s), "here", proto.JobSucceeded, 120, 240, int64(1+i%9)*gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	job := mk("sh ./.job.sh")
	job.Req = proto.Requirements{Mem: 4 * gib}
	est := e.Estimate(&job, e.Fingerprint(&job), 20)
	if est.Source != "flag" || est.Mem != 4*gib || est.LearnedMem != 0 || est.LearnedRuns != 0 {
		t.Fatalf("a new wrapper with --mem 4G among 24 runs of other wrappers: %+v", est)
	}
	// Its own runs teach it: from three on it has a need of its own.
	for i := 0; i < 3; i++ {
		e.Observe(finished(job, e.Fingerprint(&job), "here", proto.JobSucceeded, 120, 240, 3*gib, t0.Add(time.Duration(30+i)*time.Minute)))
	}
	est = e.Estimate(&job, e.Fingerprint(&job), 20)
	if est.LearnedMem != 3*gib*5/4 || est.LearnedRuns != 3 || est.Mem != 3*gib*5/4 {
		t.Fatalf("the wrapper after three runs of 3 GiB: %+v", est)
	}
}

// A lightweight command (256 MiB peak) in a heavy static-default family
// (go test: 4 GiB default) must fade out the static prior completely by run 6
// instead of staying permanently pulled up toward 4 GiB.
func TestLightweightCommandFadesOutStaticPrior(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "here"})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./pkg/tiny"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	peak := int64(256 << 20)
	for i := 0; i < 6; i++ {
		e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 30, 30, peak, t0.Add(time.Duration(i)*time.Minute)))
	}
	est := e.Estimate(&spec, fp, 20)
	if est.Mem > 512<<20 {
		t.Fatalf("after 6 runs at 256 MiB, estimate Mem = %d MiB (want <= 512 MiB, static prior faded)", est.Mem>>20)
	}
}

type countingBatchStore struct {
	store.Store
	sets     int
	setManys int
}

func (c *countingBatchStore) Set(ctx context.Context, k, v string) error {
	c.sets++
	return c.Store.Set(ctx, k, v)
}

func (c *countingBatchStore) SetMany(ctx context.Context, pairs map[string]string) error {
	c.setManys++
	type batcher interface {
		SetMany(context.Context, map[string]string) error
	}
	if b, ok := c.Store.(batcher); ok {
		return b.SetMany(ctx, pairs)
	}
	for k, v := range pairs {
		if err := c.Store.Set(ctx, k, v); err != nil {
			return err
		}
	}
	return nil
}

// Coalesced + batched estimator persistence must collapse a burst of job
// completions into a single SetMany transaction on Flush (cutting SQLite write
// lock contention by >90%) while persisting all learned state faithfully.
func TestEstimatorBatchesAndCoalescesKVWrites(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/kran.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cs := &countingBatchStore{Store: st}
	e := NewWithOptions(cs, Options{Self: "here", FlushInterval: time.Hour})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./pkg/a"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 6; i++ {
		node := "here"
		wall := 30.0
		if i%2 == 1 {
			node = "remote"
			wall = 60.0 // 2x slower than origin so reloaded speed ratio != default 1.0
		}
		j := finished(spec, fp, node, proto.JobSucceeded, wall, wall, 512<<20, t0.Add(time.Duration(i)*time.Minute))
		j.Usage.MemByAge = []int64{400 << 20, 512 << 20}
		e.Observe(j)
	}
	if cs.sets != 0 || cs.setManys != 0 {
		t.Fatalf("with FlushInterval=1h, expected 0 KV writes before Flush, got sets=%d setManys=%d", cs.sets, cs.setManys)
	}
	type flusher interface{ Flush() }
	f, ok := e.(flusher)
	if !ok {
		t.Fatal("estimator does not implement Flush()")
	}
	f.Flush()
	if cs.sets != 0 || cs.setManys != 1 {
		t.Fatalf("after Flush, got sets=%d setManys=%d, want 0 and 1 batched transaction", cs.sets, cs.setManys)
	}
	// Reload in a fresh estimator and confirm ALL THREE KV snapshots persisted:
	// family speeds, repo-family groups, and memory curves!
	ctx := context.Background()
	for _, k := range []string{familySpeedKey, groupKV, curveKV} {
		v, ok, err := st.Get(ctx, k)
		if err != nil || !ok || v == "" {
			t.Fatalf("expected KV key %q persisted after Flush, got ok=%v len=%d err=%v", k, ok, len(v), err)
		}
	}
	e2 := NewWithOptions(st, Options{Self: "here"})
	freshSpec := proto.JobSpec{Argv: []string{"go", "test", "./pkg/brand-new"}, Workspace: proto.Workspace{RepoID: "r"}}
	freshFP := e2.Fingerprint(&freshSpec)
	// Fresh fingerprint has no samples of its own: must inherit persisted repo-family prior!
	est := e2.Estimate(&freshSpec, freshFP, 20)
	if est.Source != "repo:go-test" {
		t.Fatalf("fresh fingerprint estimate = %+v, want repo:go-test from persisted groupKV", est)
	}
	// Remote ran at 2x slower (60s vs 30s): reloaded familySpeedKey must yield > 1.2 (not default 1.0).
	if sp := e2.Speed(freshFP, "remote"); sp <= 1.2 {
		t.Fatalf("reloaded family speed = %v, want > 1.2 (proving familySpeedKey persisted)", sp)
	}
}

type flakyBlockStore struct {
	store.Store
	mu          sync.Mutex
	failNext    int
	blockCh     chan struct{}
	entered     chan struct{}
	closed      atomic.Bool
	postCloseOp atomic.Int64
	setManys    atomic.Int64
}

func (f *flakyBlockStore) AddSample(ctx context.Context, sm store.Sample) error {
	if f.closed.Load() {
		f.postCloseOp.Add(1)
		return errors.New("store closed")
	}
	f.mu.Lock()
	ch, ent := f.blockCh, f.entered
	f.mu.Unlock()
	if ch != nil {
		select {
		case ent <- struct{}{}:
		default:
		}
		<-ch
	}
	return f.Store.AddSample(ctx, sm)
}

func (f *flakyBlockStore) SetMany(ctx context.Context, pairs map[string]string) error {
	if f.closed.Load() {
		f.postCloseOp.Add(1)
		return errors.New("store closed")
	}
	f.setManys.Add(1)
	f.mu.Lock()
	if f.failNext > 0 {
		f.failNext--
		f.mu.Unlock()
		return errors.New("transient sqlite busy")
	}
	f.mu.Unlock()
	type batcher interface {
		SetMany(context.Context, map[string]string) error
	}
	return f.Store.(batcher).SetMany(ctx, pairs)
}

// Review BLOCK 1 & BUG 4:
//  1. A failed coalesced KV flush must autonomously rearm its timer and succeed
//     on retry without waiting for another observation.
//  2. Close() must act as a shutdown barrier that drains in-flight blocked
//     observations and timers without WaitGroup panics or post-Close store ops.
func TestEstimatorAutonomousRetryAndCloseShutdownBarrier(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/kran.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	fs := &flakyBlockStore{Store: st, failNext: 1}
	e := NewWithOptions(fs, Options{Self: "here", FlushInterval: 25 * time.Millisecond})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./pkg/retry"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	t0 := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 30, 30, 512<<20, t0))

	// First flush fails transiently; autonomous retry must persist groupKV without another Observe!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok, _ := st.Get(context.Background(), groupKV); ok && fs.setManys.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok, _ := st.Get(context.Background(), groupKV); !ok || fs.setManys.Load() < 2 {
		t.Fatalf("autonomous retry did not persist groupKV (setManys=%d)", fs.setManys.Load())
	}

	// Now block AddSample, fire concurrent Observe() calls, and Close() simultaneously.
	blockCh := make(chan struct{})
	entered := make(chan struct{}, 1)
	fs.mu.Lock()
	fs.blockCh, fs.entered = blockCh, entered
	fs.mu.Unlock()

	var obsWG sync.WaitGroup
	obsWG.Add(1)
	go func() {
		defer obsWG.Done()
		e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 35, 35, 512<<20, t0.Add(time.Minute)))
	}()
	<-entered // guaranteed inside blocked AddSample

	// Concurrent Observe and explicit Flush racing with Close().
	stopSpam := make(chan struct{})
	var spamWG sync.WaitGroup
	spamWG.Add(2)
	go func() {
		defer spamWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopSpam:
				return
			default:
				e.Observe(finished(spec, fp, "here", proto.JobSucceeded, 31, 31, 512<<20, t0.Add(time.Duration(i+2)*time.Minute)))
			}
		}
	}()
	go func() {
		defer spamWG.Done()
		f := e.(interface{ Flush() })
		for {
			select {
			case <-stopSpam:
				return
			default:
				f.Flush()
				time.Sleep(time.Millisecond)
			}
		}
	}()

	closeDone := make(chan struct{})
	closeDone2 := make(chan struct{})
	go func() {
		e.(interface{ Close() }).Close()
		close(closeDone)
	}()
	// Concurrent second Close() caller must also wait until the first caller's
	// drain and final flush finish.
	go func() {
		time.Sleep(15 * time.Millisecond)
		e.(interface{ Close() }).Close()
		close(closeDone2)
	}()

	// Both Close() callers must stay blocked until the in-flight AddSample unblocks.
	select {
	case <-closeDone:
		t.Fatal("Close() returned while an observation was still blocked inside the store")
	case <-closeDone2:
		t.Fatal("concurrent Close() returned before the first Close() finished draining")
	case <-time.After(60 * time.Millisecond):
	}

	close(blockCh)
	for name, ch := range map[string]chan struct{}{"first": closeDone, "second": closeDone2} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s Close() did not return after blocked store unblocked", name)
		}
	}
	fs.closed.Store(true)
	close(stopSpam)
	obsWG.Wait()
	spamWG.Wait()
	time.Sleep(60 * time.Millisecond)
	if n := fs.postCloseOp.Load(); n != 0 {
		t.Fatalf("%d store operations ran after Close() returned", n)
	}
}
