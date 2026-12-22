package estimate

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/store"
)

// Commands that never ran on the origin (95 % of the jobs a real mesh sent
// elsewhere) still teach how its peers compare: placement between two peers
// must not go by their benchmarks for ever.
func TestPeersAreComparedWithoutTheOrigin(t *testing.T) {
	// By the benchmark both are as fast as the origin.
	e := NewWithOptions(nil, Options{Self: "gx10", Score: func(string) float64 { return 1000 }})
	at := t0
	for i := 0; i < 30; i++ {
		spec := proto.JobSpec{Argv: []string{"go", "test", fmt.Sprintf("./pkg%d", i)}, Workspace: proto.Workspace{RepoID: "r"}}
		fp := e.Fingerprint(&spec)
		base := 20 + 5*float64(i)
		e.Observe(finished(spec, fp, "fast", proto.JobSucceeded, base, base, gib, at))
		e.Observe(finished(spec, fp, "slow", proto.JobSucceeded, 3*base, base, gib, at.Add(time.Minute)))
		at = at.Add(time.Hour)
	}
	fresh := proto.JobSpec{Argv: []string{"go", "test", "./new"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&fresh)
	e.Estimate(&fresh, fp, 20)
	if r := e.Speed(fp, "slow") / e.Speed(fp, "fast"); r < 2.6 || r > 3.4 {
		t.Errorf("slow takes %.2f times as long as fast, want about 3", r)
	}

	// A command known from one machine only is expected right on the other.
	spec := proto.JobSpec{Argv: []string{"go", "test", "./only"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp = e.Fingerprint(&spec)
	e.Observe(finished(spec, fp, "slow", proto.JobSucceeded, 300, 100, gib, at))
	if d := e.Estimate(&spec, fp, 20).Duration * e.Speed(fp, "fast"); d < 85 || d > 120 {
		t.Errorf("300 s on slow: expected %.0f s on fast, want about 100", d)
	}
	if d := e.Estimate(&spec, fp, 20).Duration * e.Speed(fp, "slow"); math.Abs(d-300) > 1 {
		t.Errorf("300 s on slow: expected %.0f s there", d)
	}
}

// One hung run does not make its machine slow.
func TestOneHungRunTeachesLittle(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10", Score: func(string) float64 { return 1000 }})
	spec := proto.JobSpec{Argv: []string{"go", "test", "./a"}, Workspace: proto.Workspace{RepoID: "r"}}
	fp := e.Fingerprint(&spec)
	for i := 0; i < 20; i++ {
		n := []string{"a", "b"}[i%2]
		e.Observe(finished(spec, fp, n, proto.JobSucceeded, 60, 60, gib, t0.Add(time.Duration(i)*time.Minute)))
	}
	e.Observe(finished(spec, fp, "b", proto.JobSucceeded, 3600, 60, gib, t0.Add(time.Hour)))
	other := proto.JobSpec{Argv: []string{"go", "test", "./b"}, Workspace: proto.Workspace{RepoID: "r"}}
	if r := e.Speed(e.Fingerprint(&other), "b") / e.Speed(e.Fingerprint(&other), "a"); r > 1.25 {
		t.Errorf("after one hung run b counts as %.2f times slower", r)
	}
}

// The first start of a kran that compares the machines learns from the runs
// on record instead of placing by the benchmark, and keeps what it learned.
func TestOffsetsComeFromTheRecordAndPersist(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/kran.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	old := NewWithOptions(st, Options{Self: "gx10"})
	for i := 0; i < 20; i++ {
		spec := proto.JobSpec{Argv: []string{"cargo", "test", fmt.Sprintf("p%d", i)}, Workspace: proto.Workspace{RepoID: "r"}}
		fp := old.Fingerprint(&spec)
		old.Observe(finished(spec, fp, "mini", proto.JobSucceeded, 50, 50, gib, t0.Add(time.Duration(2*i)*time.Minute)))
		old.Observe(finished(spec, fp, "pc", proto.JobSucceeded, 100, 50, gib, t0.Add(time.Duration(2*i+1)*time.Minute)))
	}
	ratio := func(e Estimator) float64 {
		spec := proto.JobSpec{Argv: []string{"cargo", "build"}, Workspace: proto.Workspace{RepoID: "r"}}
		fp := e.Fingerprint(&spec)
		return e.Speed(fp, "pc") / e.Speed(fp, "mini")
	}
	if r := ratio(NewWithOptions(st, Options{Self: "gx10"})); r < 1.8 || r > 2.2 {
		t.Errorf("reloaded: pc/mini %.2f, want about 2", r)
	}
	if _, err := st.DB().Exec("DELETE FROM kv WHERE key = ?", nodeSpeedKey); err != nil {
		t.Fatal(err)
	}
	if r := ratio(NewWithOptions(st, Options{Self: "gx10"})); r < 1.8 || r > 2.2 {
		t.Errorf("from the record: pc/mini %.2f, want about 2", r)
	}
}

// A machine that joins later starts from its benchmark against the origin
// as it was learned, not against an origin of offset 0.
func TestANewMachineStartsBesideTheLearnedOrigin(t *testing.T) {
	e := NewWithOptions(nil, Options{Self: "gx10", Score: func(string) float64 { return 1000 }})
	for i := 0; i < 40; i++ {
		spec := proto.JobSpec{Argv: []string{"go", "test", fmt.Sprintf("./p%d", i)}, Workspace: proto.Workspace{RepoID: "r"}}
		fp := e.Fingerprint(&spec)
		at := t0.Add(time.Duration(i) * time.Hour)
		e.Observe(finished(spec, fp, "mac", proto.JobSucceeded, 100, 50, gib, at))
		e.Observe(finished(spec, fp, "gx10", proto.JobSucceeded, 40, 50, gib, at.Add(time.Minute)))
	}
	spec := proto.JobSpec{Argv: []string{"go", "test", "./x"}, Workspace: proto.Workspace{RepoID: "r"}}
	if s := e.Speed(e.Fingerprint(&spec), "joined"); math.Abs(s-1) > 1e-9 {
		t.Errorf("a machine with the origin's benchmark counts as %.2f times the origin", s)
	}
}
