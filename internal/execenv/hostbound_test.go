package execenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// The trim for a host short under the VM's disk runs in its order (SPEC
// §6.2): the guest's idle workspaces, then the host's job dirs, then its
// blobs, each only while the host still lacks room, then fstrim; the host
// steps only where kran's state dir is on that volume.
func TestHostTrimOrder(t *testing.T) {
	target := proto.VMHostDiskFloor + hostTrimMargin
	for _, tc := range []struct {
		name       string
		sameVolume bool
		jobsFree   int64 // what the job dirs give back on the host
		want       string
	}{
		{"all steps", true, 1 * gib, "guest,jobs,blobs,fstrim"},
		{"job dirs enough", true, 10 * gib, "guest,jobs,fstrim"},
		{"state dir elsewhere", false, 10 * gib, "guest,fstrim"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var order []string
			free := 28 * gib
			var guestWant, jobsWant, blobsWant int64
			s := hostTrimSteps{
				hostFree:   func() int64 { return free },
				sameVolume: tc.sameVolume,
				guestSlots: func(_ context.Context, want int64) (int, int64) {
					order = append(order, "guest")
					guestWant = want
					return 2, 6 * gib // freed in the guest: the host sees it only after fstrim
				},
				jobDirs: func(want int64) (int, int64) {
					order = append(order, "jobs")
					jobsWant = want
					free += tc.jobsFree
					return 3, tc.jobsFree
				},
				blobs: func(want int64) (int, int64) {
					order = append(order, "blobs")
					blobsWant = want
					free += want
					return 4, want
				},
				fstrim: func(context.Context) string {
					order = append(order, "fstrim")
					return "fstrim ran in the VM: /var/lib/docker: 6 GiB trimmed"
				},
			}
			r := runHostTrim(context.Background(), s, free)
			if got := strings.Join(order, ","); got != tc.want {
				t.Fatalf("order %s, want %s", got, tc.want)
			}
			if guestWant != target-28*gib {
				t.Errorf("guest asked for %s, want %s", fmtGiB(guestWant), fmtGiB(target-28*gib))
			}
			if tc.want == "guest,jobs,blobs,fstrim" && (jobsWant != target-28*gib || blobsWant != target-29*gib) {
				t.Errorf("job dirs asked for %s, blobs for %s", fmtGiB(jobsWant), fmtGiB(blobsWant))
			}
			if r.HostFreeBefore != 28*gib || r.HostFreeAfter != free || r.Slots != 2 || r.Fstrim == "" {
				t.Errorf("record %+v", r)
			}
		})
	}
}

// writeJobDir makes a supervised job dir; ended zero: still running (no
// status). Its output spool holds size bytes.
func writeJobDir(t *testing.T, m *manager, id string, ended time.Time, size int) {
	t.Helper()
	dir := m.l.job(id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileSpec), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, fileOut), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if ended.IsZero() {
		return
	}
	st := filepath.Join(dir, fileStatus)
	if err := os.WriteFile(st, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(st, ended, ended); err != nil {
		t.Fatal(err)
	}
}

// Job dirs go oldest first, only finished ones that ended more than an
// hour ago, and only until what was asked for is freed: a running job's
// dir and one that just ended stay.
func TestHostTrimJobDirsOldestFinishedFirst(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	now := time.Now()
	writeJobDir(t, m, "old2", now.Add(-48*time.Hour), 1<<20)
	writeJobDir(t, m, "old1", now.Add(-72*time.Hour), 1<<20)
	writeJobDir(t, m, "recent", now.Add(-30*time.Minute), 1<<20)
	writeJobDir(t, m, "running", time.Time{}, 1<<20)
	exists := func(id string) bool { _, err := os.Stat(m.l.job(id)); return err == nil }
	n, freed := m.hostTrimJobDirs(1)
	if n != 1 || freed < 1<<20 || exists("old1") || !exists("old2") {
		t.Fatalf("first: %d removed, %d bytes; old1 %v old2 %v", n, freed, exists("old1"), exists("old2"))
	}
	n, _ = m.hostTrimJobDirs(100 << 30)
	if n != 1 || exists("old2") || !exists("recent") || !exists("running") {
		t.Fatalf("second: %d removed; old2 %v recent %v running %v", n, exists("old2"), exists("recent"), exists("running"))
	}
}

// Blobs go least recently used first, those used within the hour never,
// and only until what was asked for is freed.
func TestBlobsTrimOlder(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	now := time.Now()
	put := func(body string, used time.Time) string {
		sum := sha256.Sum256([]byte(body))
		h := hex.EncodeToString(sum[:])
		if err := m.blobs.put(context.Background(), h, int64(len(body)), strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(m.l.blob(h), used, used); err != nil {
			t.Fatal(err)
		}
		return h
	}
	oldest := put(strings.Repeat("a", 100), now.Add(-5*time.Hour))
	older := put(strings.Repeat("b", 100), now.Add(-3*time.Hour))
	fresh := put(strings.Repeat("c", 100), now.Add(-10*time.Minute))
	n, freed := m.blobs.trimOlder(50, now.Add(-hostTrimMinAge))
	if n != 1 || freed != 100 || m.blobs.has(oldest) || !m.blobs.has(older) {
		t.Fatalf("first: %d, %d bytes", n, freed)
	}
	n, _ = m.blobs.trimOlder(1<<30, now.Add(-hostTrimMinAge))
	if n != 1 || m.blobs.has(older) || !m.blobs.has(fresh) {
		t.Fatalf("second: %d; fresh kept %v", n, m.blobs.has(fresh))
	}
}

// The guest's idle workspaces go least recently used first until the
// guest gained what was asked for; one used within the last 30 minutes and
// one in use stay, and without a reading of the disk nothing goes.
func TestHostTrimIdleSlots(t *testing.T) {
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
	for _, i := range []int{2, 0, 1} { // 2 oldest, then 0, then 1 (recent); 3 stays busy
		clock = clock.Add(time.Hour)
		m.ReleaseSlot(refs[i])
	}
	clock = clock.Add(10 * time.Minute)
	gone := func(i int) bool { _, err := os.Stat(refs[i].Path); return err != nil }
	if n, _ := m.trimIdleSlotsFor(ctx, locHost, func() (int64, error) { return 0, errors.New("no helper") }, 1); n != 0 || gone(2) {
		t.Fatalf("removed %d without a reading", n)
	}
	free := int64(0)
	space := func() (int64, error) { f := free; free += 40; return f, nil }
	n, gained := m.trimIdleSlotsFor(ctx, locHost, space, 30)
	if n != 1 || gained != 40 || !gone(2) || gone(0) {
		t.Fatalf("first: %d slots, %d bytes; 2 gone %v, 0 gone %v", n, gained, gone(2), gone(0))
	}
	n, _ = m.trimIdleSlotsFor(ctx, locHost, space, 1000)
	if n != 1 || !gone(0) || gone(1) || gone(3) {
		t.Fatalf("second: %d slots; 0 %v, recent 1 %v, busy 3 %v", n, gone(0), gone(1), gone(3))
	}
}

// vmDiskAt is a reading of the host under a VM disk file in dir.
func vmDiskAt(t *testing.T, now func() time.Time, dir string, free int64) func() *proto.VMHostDisk {
	t.Helper()
	inst := filepath.Join(dir, "_lima", "colima")
	if err := os.MkdirAll(inst, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(inst, "diffdisk")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() *proto.VMHostDisk {
		return &proto.VMHostDisk{Time: now(), Instance: inst, Files: []string{file},
			HostFree: free, HostTotal: 926 * gib, Apparent: 220 * gib, Allocated: 172 * gib}
	}
}

// Below the host floor a container slot is refused with ErrDiskFloor (a
// job already running is not touched); a native slot is not, and above the
// floor neither.
func TestHostShortRefusesContainerSlots(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), 28*gib)
	if _, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeContainer); !errors.Is(err, ErrDiskFloor) || !strings.Contains(err.Error(), "below the 30 GiB kran keeps there") {
		t.Fatalf("container slot: %v", err)
	}
	if _, err := m.AcquireSlot(context.Background(), testRepo, "wt", proto.RuntimeNative); err != nil {
		t.Fatalf("native slot: %v", err)
	}
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), 40*gib)
	if err := m.checkHostDiskFloor(); err != nil {
		t.Fatalf("above the floor: %v", err)
	}
}

// The guest fstrim goes through the instance's own limactl (its host
// agent's binary), from /, with the instance's LIMA_HOME, sudo -n and the
// Docker root dir named, never --all; it is left out, saying why, without
// a host agent, with a root dir under /Users and when sudo wants a password.
func TestFstrimGuest(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	inst := filepath.Join(t.TempDir(), "_lima", "colima")
	if err := os.MkdirAll(inst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inst, "ha.pid"), []byte("4100\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := "/usr/local/lokalaise/tools/bin/limactl"
	m.tun.procPath = func(pid int) string {
		if pid == 4100 {
			return agent
		}
		return ""
	}
	root := "/var/lib/docker"
	m.tun.dockerRoot = func(context.Context) (string, error) { return root, nil }
	var got []string
	out, rerr := "/var/lib/docker: 6.1 GiB (6549843968 bytes) trimmed on /dev/vda1\n", error(nil)
	m.tun.fstrimRun = func(_ context.Context, limactl, limaHome, name, r string) (string, error) {
		got = []string{limactl, limaHome, name, r}
		return out, rerr
	}
	if s := m.fstrimGuest(context.Background(), inst); !strings.HasPrefix(s, "fstrim ran in the VM: /var/lib/docker: 6.1 GiB") {
		t.Fatalf("ran: %q", s)
	}
	if strings.Join(got, " ") != agent+" "+filepath.Dir(inst)+" colima /var/lib/docker" {
		t.Fatalf("called with %q", got)
	}
	out, rerr = "sudo: a password is required\n", errors.New("exit status 1")
	if s := m.fstrimGuest(context.Background(), inst); s != "fstrim left out: sudo in the VM asks for a password" {
		t.Fatalf("password: %q", s)
	}
	got = nil
	root = "/Users/x/docker"
	if s := m.fstrimGuest(context.Background(), inst); !strings.HasPrefix(s, "fstrim left out") || got != nil {
		t.Fatalf("root under /Users: %q, ran %q", s, got)
	}
	root = "/var/lib/docker"
	agent = "/usr/bin/qemu-system-aarch64"
	if s := m.fstrimGuest(context.Background(), inst); !strings.Contains(s, "host agent") || got != nil {
		t.Fatalf("no agent: %q, ran %q", s, got)
	}
	if s := m.fstrimGuest(context.Background(), ""); !strings.Contains(s, "not a lima instance") {
		t.Fatalf("no instance: %q", s)
	}
}

// A pass runs at most every hostTrimEvery while the host stays short,
// fstrim at most every hostFstrimEvery, nothing while the host has room,
// and the runtime's status says what the last pass did.
func TestTrimForHostPacedAndReported(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	clock := time.Now()
	m.now = func() time.Time { return clock }
	runs := 0
	m.tun.dockerRoot = func(context.Context) (string, error) { return "/var/lib/docker", nil }
	m.tun.procPath = func(int) string { return "/opt/lima/bin/limactl" }
	m.tun.fstrimRun = func(context.Context, string, string, string, string) (string, error) {
		runs++
		return "/var/lib/docker: 1 GiB (1073741824 bytes) trimmed", nil
	}
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), 40*gib)
	m.trimForHost(context.Background())
	if m.hostTrimStatus() != nil {
		t.Fatal("trimmed with room on the host")
	}
	m.opts.VMDisk = vmDiskAt(t, m.now, t.TempDir(), 28*gib)
	m.tun.hostFree = func(string) (int64, error) { return 28 * gib, nil }
	inst := filepath.Dir(m.opts.VMDisk().Files[0])
	os.WriteFile(filepath.Join(inst, "ha.pid"), []byte("4100\n"), 0o600)
	writeJobDir(t, m, "old", clock.Add(-48*time.Hour), 1<<20)
	m.trimForHost(context.Background())
	m.ht.fstrimWG.Wait()
	r := m.hostTrimStatus()
	if r == nil || r.JobDirs != 1 || runs != 1 || !strings.HasPrefix(r.Fstrim, "fstrim ran") || r.FstrimAt.IsZero() {
		t.Fatalf("first pass %+v, fstrim runs %d", r, runs)
	}
	writeJobDir(t, m, "old2", clock.Add(-48*time.Hour), 1<<20)
	clock = clock.Add(time.Minute)
	m.trimForHost(context.Background())
	if _, err := os.Stat(m.l.job("old2")); err != nil {
		t.Fatal("a second pass ran within hostTrimEvery")
	}
	clock = clock.Add(hostTrimEvery)
	m.trimForHost(context.Background())
	m.ht.fstrimWG.Wait()
	if _, err := os.Stat(m.l.job("old2")); err == nil || runs != 1 {
		t.Fatalf("pass after hostTrimEvery: old2 kept %v, fstrim runs %d (want 1: once an hour)", err == nil, runs)
	}
	if r := m.hostTrimStatus(); !strings.HasPrefix(r.Fstrim, "fstrim ran") {
		t.Fatalf("the last fstrim's word lost: %+v", r)
	}
	rts := m.Runtimes(context.Background())
	for _, rt := range rts {
		if rt.Kind == proto.RuntimeContainer && rt.HostTrim == nil {
			t.Fatal("container runtime's status lacks the trim")
		}
	}
}

// A sync's Diff marks the blobs its plan relies on as used now (review):
// the trim for the host deletes blobs unused for an hour, and one deleted
// between Diff and Commit failed the commit with a missing blob.
func TestDiffTouchesTheBlobsItNeeds(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	ctx := context.Background()
	ref, err := m.AcquireSlot(ctx, testRepo, "wt", proto.RuntimeNative)
	if err != nil {
		t.Fatal(err)
	}
	have, missing := "stored long ago", "not stored yet"
	if err := m.PutBlob(ctx, hashOf(have), int64(len(have)), strings.NewReader(have)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-5 * time.Hour)
	if err := os.Chtimes(m.l.blob(hashOf(have)), old, old); err != nil {
		t.Fatal(err)
	}
	mt := time.Date(2025, 1, 2, 3, 4, 5, 6, time.UTC).UnixNano()
	mf := &proto.Manifest{RepoID: testRepo, Root: "/origin/" + testRepo}
	for p, c := range map[string]string{"a": have, "b": missing} {
		mf.Entries = append(mf.Entries, proto.ManifestEntry{Path: p, Kind: proto.EntryFile, Mode: 0o644, Size: int64(len(c)), MTime: mt, Hash: hashOf(c)})
	}
	plan, err := m.Diff(ctx, ref, mf)
	if err != nil || plan.Committed || len(plan.Missing) != 1 {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	if n, _ := m.blobs.trimOlder(1<<30, time.Now().Add(-hostTrimMinAge)); n != 0 || !m.blobs.has(hashOf(have)) {
		t.Fatalf("the trim removed %d blobs, the one the plan needs among them", n)
	}
}
