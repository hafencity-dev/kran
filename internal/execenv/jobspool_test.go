package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The job spool bound (SPEC §6.2): finished jobs' dirs stay within a byte
// budget; the output spools of the oldest go first, then whole dirs, and a
// running or just ended job is never touched.

func jobExists(m *manager, id string) bool { _, err := os.Stat(m.l.job(id)); return err == nil }
func outExists(m *manager, id string) bool {
	_, err := os.Stat(filepath.Join(m.l.job(id), fileOut))
	return err == nil
}

func TestJobSpoolOutSpoolsGoFirstOldestFirst(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	now := time.Now()
	const mb = 1 << 20
	writeJobDir(t, m, "j1", now.Add(-72*time.Hour), 4*mb)
	writeJobDir(t, m, "j2", now.Add(-48*time.Hour), 4*mb)
	writeJobDir(t, m, "j3", now.Add(-24*time.Hour), 4*mb)
	writeJobDir(t, m, "fresh", now.Add(-10*time.Minute), 4*mb)
	writeJobDir(t, m, "running", time.Time{}, 4*mb)
	// 12 MiB in the three old ones, 16 with the one that just ended
	// (the running job's dir is not counted): a 10 MiB budget needs two
	// spools gone.
	r := m.applyJobSpoolBudget(10*mb, false)
	if r.outs != 2 || r.dirs != 0 || r.outsFreed < 8*mb {
		t.Fatalf("outs %d dirs %d freed %d", r.outs, r.dirs, r.outsFreed)
	}
	for _, id := range []string{"j1", "j2", "j3", "fresh", "running"} {
		if !jobExists(m, id) {
			t.Fatalf("dir of %s gone: spec and status stay while the spool is enough", id)
		}
	}
	if outExists(m, "j1") || outExists(m, "j2") || !outExists(m, "j3") || !outExists(m, "fresh") || !outExists(m, "running") {
		t.Fatalf("out spools: j1 %v j2 %v j3 %v fresh %v running %v", outExists(m, "j1"), outExists(m, "j2"), outExists(m, "j3"), outExists(m, "fresh"), outExists(m, "running"))
	}
	for _, id := range []string{"j1", "j2"} {
		for _, f := range []string{fileSpec, fileStatus} {
			if _, err := os.Stat(filepath.Join(m.l.job(id), f)); err != nil {
				t.Fatalf("%s of %s: %v", f, id, err)
			}
		}
	}
}

func TestJobSpoolWholeDirsOnlyWhenSpoolsAreNotEnough(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	now := time.Now()
	writeJobDir(t, m, "old", now.Add(-72*time.Hour), 1<<20)
	writeJobDir(t, m, "newer", now.Add(-24*time.Hour), 1<<20)
	writeJobDir(t, m, "fresh", now.Add(-5*time.Minute), 1<<20)
	writeJobDir(t, m, "running", time.Time{}, 1<<20)
	// Under a tiny budget every old spool goes and then old dirs, oldest
	// first; the fresh job and the running one stay whole whatever the
	// budget says.
	r := m.applyJobSpoolBudget(1, false)
	if r.dirs != 2 || jobExists(m, "old") || jobExists(m, "newer") {
		t.Fatalf("dirs %d; old %v newer %v", r.dirs, jobExists(m, "old"), jobExists(m, "newer"))
	}
	if !jobExists(m, "fresh") || !outExists(m, "fresh") || !jobExists(m, "running") || !outExists(m, "running") {
		t.Fatal("a job that just ended or runs was touched")
	}
}

func TestJobSpoolDryRunRemovesNothingAndWithinBudgetNothingGoes(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	now := time.Now()
	writeJobDir(t, m, "a", now.Add(-48*time.Hour), 2<<20)
	writeJobDir(t, m, "b", now.Add(-47*time.Hour), 2<<20)
	if r := m.applyJobSpoolBudget(1<<30, false); r.outs+r.dirs != 0 || !outExists(m, "a") {
		t.Fatalf("within the budget: %+v", r)
	}
	r := m.applyJobSpoolBudget(1, true)
	if r.outs != 2 || r.dirs != 2 || !outExists(m, "a") || !jobExists(m, "b") {
		t.Fatalf("dry run: %+v; a out %v b %v", r, outExists(m, "a"), jobExists(m, "b"))
	}
}

// A job whose supervisor lives, or that has no status, keeps everything
// even when it is old and the budget is zero-ish.
func TestJobSpoolKeepsJobsWithoutStatus(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	writeJobDir(t, m, "nostatus", time.Time{}, 1<<20)
	old := time.Now().Add(-100 * time.Hour)
	os.Chtimes(m.l.job("nostatus"), old, old)
	if r := m.applyJobSpoolBudget(1, false); r.outs+r.dirs != 0 || !outExists(m, "nostatus") {
		t.Fatalf("%+v", r)
	}
}

// The reaper applies the bound (and only every few minutes), and a budget
// below zero turns it off.
func TestReaperBoundsTheJobSpool(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.JobSpoolBudget = 1 << 20 })
	m := te.m
	now := time.Now()
	writeJobDir(t, m, "old", now.Add(-48*time.Hour), 3<<20)
	m.tun.jobMaxAge = 30 * 24 * time.Hour
	m.Reap(context.Background())
	if outExists(m, "old") || !jobExists(m, "old") {
		t.Fatalf("after the reap: out %v dir %v", outExists(m, "old"), jobExists(m, "old"))
	}
	m.opts.JobSpoolBudget = -1
	if m.jobSpoolBudget() != 0 {
		t.Fatal("a negative budget is no bound")
	}
	m.opts.JobSpoolBudget = 0
	if m.jobSpoolBudget() != DefaultJobSpoolBudget {
		t.Fatalf("default %d", m.jobSpoolBudget())
	}
}

// A Mac (a host of a VM) caps blobs at 8 GiB by default, others at 20; a
// cap in the config wins either way.
func TestBlobCapDefaultOnAHostOfAVM(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	m.tun.forceVolume = false
	if _, total, err := diskSpace(m.l.state); err != nil || total/10 < 20*gib {
		t.Skip("a test disk under 200 GiB: the tenth of it binds")
	}
	if got := m.blobCap(); got != 20*gib && !m.vmLayout() {
		t.Fatalf("not a VM host: %d", got)
	}
	m.tun.forceVolume = true
	if got := m.blobCap(); got != VMBlobCap {
		t.Fatalf("VM host: %d", got)
	}
	m.opts.BlobCap = 30 * gib
	if got := m.blobCap(); got != 30*gib {
		t.Fatalf("configured: %d", got)
	}
}

// Trim by hand: dry run counts and removes nothing; the real run removes
// the same, blobs down to 90% of the cap included, and leaves a running
// job's dir.
func TestTrimByHand(t *testing.T) {
	te := newTestEnv(t, func(o *Options, _ *tunables) { o.JobSpoolBudget = 1 << 20; o.BlobCap = 1000 })
	m := te.m
	now := time.Now()
	writeJobDir(t, m, "old", now.Add(-48*time.Hour), 3<<20)
	writeJobDir(t, m, "running", time.Time{}, 3<<20)
	for i := 0; i < 20; i++ {
		c := strings.Repeat(string(rune('a'+i)), 100)
		m.PutBlob(context.Background(), hashOf(c), int64(len(c)), strings.NewReader(c))
		if i < 18 { // the last two were used a moment ago: a trim by hand leaves them
			at := now.Add(-time.Hour + time.Duration(i)*time.Minute)
			os.Chtimes(m.l.blob(hashOf(c)), at, at)
		}
	}
	dry := m.Trim(context.Background(), true)
	if !dry.DryRun || dry.JobOuts != 1 || dry.Blobs == 0 || !outExists(m, "old") {
		t.Fatalf("dry: %+v; old out %v", dry, outExists(m, "old"))
	}
	if _, total := m.blobs.list(); total != 2000 {
		t.Fatalf("dry run removed blobs: %d bytes", total)
	}
	res := m.Trim(context.Background(), false)
	if res.JobOuts != 1 || res.Blobs != dry.Blobs || res.JobOutsFreed < 3<<20 || res.Freed() < res.BlobsFreed {
		t.Fatalf("real: %+v (dry %+v)", res, dry)
	}
	if _, total := m.blobs.list(); total > 900 || !m.blobs.has(hashOf(strings.Repeat("t", 100))) {
		t.Fatalf("blobs at %d, want at most 900, the recent ones kept", total)
	}
	if outExists(m, "old") || !outExists(m, "running") || !jobExists(m, "running") {
		t.Fatal("old out kept or the running job touched")
	}
	if res.BlobCap != 1000 || res.JobSpoolBound != 1<<20 {
		t.Fatalf("bounds in the result: %+v", res)
	}
}

// A trim by hand takes the idle workspaces (unused for half an hour, none
// in use) and counts them in a dry run without removing one.
func TestTrimByHandTakesIdleSlots(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	clock := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	m.pool.now = func() time.Time { return clock }
	var refs []proto.SlotRef
	for i := 0; i < 4; i++ {
		ref, err := m.AcquireSlot(ctx, testRepo, "wt"+string(rune('a'+i)), proto.RuntimeNative)
		if err != nil {
			t.Fatal(err)
		}
		te.commit(ref, testRepo, map[string]string{"f": "x"})
		refs = append(refs, ref)
	}
	for _, i := range []int{0, 1, 2} { // 3 stays busy
		clock = clock.Add(time.Hour)
		m.ReleaseSlot(refs[i])
	}
	clock = clock.Add(40 * time.Minute)
	m.ReleaseSlot(refs[3]) // just released: used within the half hour
	gone := func(i int) bool { _, err := os.Stat(refs[i].Path); return err != nil }
	if r := m.Trim(ctx, true); r.Slots != 3 || gone(0) || gone(1) || gone(2) {
		t.Fatalf("dry run: %+v", r)
	}
	if r := m.Trim(ctx, false); r.Slots != 3 || !gone(0) || !gone(1) || !gone(2) || gone(3) {
		t.Fatalf("real: %+v; gone %v %v %v, recent %v", r, gone(0), gone(1), gone(2), gone(3))
	}
}

// A job whose supervisor still holds its lock, and one the daemon tracks
// as not done, keep everything even with a status file on disk.
func TestJobSpoolKeepsALiveSupervisorAndATrackedJob(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	old := time.Now().Add(-72 * time.Hour)
	writeJobDir(t, m, "locked", old, 1<<20)
	writeJobDir(t, m, "tracked", old, 1<<20)
	writeJobDir(t, m, "gone", old, 1<<20)
	lock, err := os.OpenFile(filepath.Join(m.l.job("locked"), fileLock), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	m.jobsMu.Lock()
	m.jobs["tracked"] = &jobState{id: "tracked", dir: m.l.job("tracked")}
	m.jobsMu.Unlock()
	r := m.applyJobSpoolBudget(1, false)
	if !outExists(m, "locked") || !outExists(m, "tracked") || outExists(m, "gone") || jobExists(m, "gone") {
		t.Fatalf("%+v; locked out %v tracked out %v gone %v", r, outExists(m, "locked"), outExists(m, "tracked"), jobExists(m, "gone"))
	}
}
