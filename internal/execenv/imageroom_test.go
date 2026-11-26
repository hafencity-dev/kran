package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDockerAPI serves the two reads the image reaper makes over a unix
// socket: an image's id, and the containers of an ancestor image.
func fakeDockerAPI(t *testing.T, ids map[string]string, users map[string][]containerSummary) *dockerAPI {
	t.Helper()
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/images/", func(w http.ResponseWriter, r *http.Request) {
		ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/images/"), "/json")
		id, ok := ids[ref]
		if !ok {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"Id": id})
	})
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		var f map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		out := []containerSummary{}
		for _, a := range f["ancestor"] {
			out = append(out, users[a]...)
		}
		json.NewEncoder(w).Encode(out)
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return newDockerAPI(sock)
}

// The reaper keeps the running runner image and one before it; older ones
// go by exact id, and an image a container uses stays.
func TestReaperKeepsTwoImagesAndAnImageInUse(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	m.rtMu.Lock()
	m.dk = dk
	m.rtMu.Unlock()
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatal(err)
	}
	cur := m.imageTag()
	old := []string{"kran-test-runner:0.0.1", "kran-test-runner:0.0.2", "kran-test-runner:0.0.3", "kran-test-runner:0.0.4"}
	os.WriteFile(filepath.Join(dir, "images"), []byte(cur+"\n"+strings.Join(old, "\n")+"\n"), 0o600)
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, ref := range old { // 0.0.4 the newest use, then 0.0.3, ...
		m.setImageUse(ref, day.Add(time.Duration(i)*24*time.Hour), nil)
	}
	dk.api = fakeDockerAPI(t,
		map[string]string{cur: "sha256:cur", old[0]: "sha256:one", old[1]: "sha256:two", old[2]: "sha256:three", old[3]: "sha256:four"},
		map[string][]containerSummary{old[0]: {{ID: "c1", Names: []string{"/job"}, State: "running", Labels: map[string]string{"kran.ns": m.ns, "kran.role": "other"}}}})
	m.img.mu.Lock()
	m.img.lastPruned = time.Time{}
	m.img.mu.Unlock()
	if err := m.pruneImages(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "removed"))
	removed := strings.Fields(string(b))
	// Kept: the current and 0.0.4 (the one before). 0.0.1 is in use: kept.
	// 0.0.3 and 0.0.2 go, by id.
	want := "sha256:three sha256:two"
	if strings.Join(removed, " ") != want {
		t.Fatalf("removed %v, want %q (the older images by exact id; the image in use and the one before the current stay)", removed, want)
	}
	if !strings.Contains(te.log.String(), "keeping "+old[0]+" while container job runs on it") {
		t.Errorf("the image in use is not reported:\n%s", te.log.String())
	}
}

// Before a runner image is built the Docker disk must keep its floor plus
// the image; short of that the build is refused, and nothing is built.
func TestImageBuildRefusedBelowTheFloor(t *testing.T) {
	te := newTestEnv(t)
	m := te.m
	dk, dir := scriptedDocker(t)
	forgetImage(m)
	m.opts.DiskFloor = 10 * gib
	free := int64(11 * gib) // above the floor, but the 2 GiB image would cross it
	m.tun.dockerDisk = func() (int64, int64, error) { return free, 100 * gib, nil }
	err := m.makeRoomForImage(context.Background(), dk)
	if err == nil || !errors.Is(err, ErrDiskFloor) {
		t.Fatalf("got %v, want a refusal with ErrDiskFloor", err)
	}
	for _, s := range []string{"11 GiB free", "10 GiB free (its floor)", "Docker disk"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("the error does not name %q: %v", s, err)
		}
	}
	if err := m.buildImageLocked(context.Background(), dk); !errors.Is(err, ErrDiskFloor) {
		t.Fatalf("the build itself did not refuse: %v", err)
	}
	if len(builds(t, dir)) != 0 {
		t.Fatal("an image was built below the floor")
	}
	// The size of the last built image counts, not the default.
	os.WriteFile(filepath.Join(m.l.state, imageSizeFile), []byte("1073741824"), 0o600) // 1 GiB
	free = 11*gib + 1
	if err := m.makeRoomForImage(context.Background(), dk); err != nil {
		t.Fatalf("a 1 GiB image fits above 11 GiB free: %v", err)
	}
	if err := m.buildImageLocked(context.Background(), dk); err != nil {
		t.Fatalf("build with room: %v", err)
	}
}
