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
	"sync"
	"testing"
	"time"
)

// The containers a job created are read on their own cadence: listed every
// createdListEvery, read every createdReadEvery, with the last figures in
// between; CPUs are rates between two reads of the same container; one that
// cannot be read keeps its last reading until a list drops it; a list that
// fails keeps the containers known.
func TestCreatedReaderSumsTheJobsContainers(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	ids := []string{"a", "b"}
	var listErr error
	readings := map[string]statsSample{"a": {need: 2 << 30, cpu: 10}, "b": {need: 1 << 30, cpu: 100}}
	failRead := map[string]bool{}
	lists, reads := 0, 0
	r := &createdReader{
		list: func(context.Context) ([]string, error) { lists++; return ids, listErr },
		read: func(_ context.Context, id string) (statsSample, error) {
			reads++
			if failRead[id] {
				return statsSample{}, errors.New("gone")
			}
			return readings[id], nil
		},
	}
	if r.measures(t0) {
		t.Fatal("measures before its first list")
	}
	mem, cpus := r.use(t0)
	if mem != 3<<30 || cpus != 0 || lists != 1 || reads != 2 {
		t.Fatalf("first: %d GiB, %.2f CPUs, %d lists, %d reads; want 3 GiB, 0 CPUs (no rate yet), 1, 2", mem>>30, cpus, lists, reads)
	}
	if !r.measures(t0) {
		t.Fatal("does not measure after a list")
	}
	// Within createdReadEvery: the last figures, nothing asked.
	if mem, _ := r.use(t0.Add(time.Second)); mem != 3<<30 || lists != 1 || reads != 2 {
		t.Fatalf("between reads: %d GiB, %d lists, %d reads", mem>>30, lists, reads)
	}
	// 5 s later: a used 5 CPU-seconds (1 CPU), b 10 (2 CPUs); a grew.
	readings["a"] = statsSample{need: 4 << 30, cpu: 15}
	readings["b"] = statsSample{need: 1 << 30, cpu: 110}
	mem, cpus = r.use(t0.Add(createdReadEvery))
	if mem != 5<<30 || cpus < 2.99 || cpus > 3.01 {
		t.Fatalf("second read: %d GiB, %.2f CPUs; want 5 GiB, 3 CPUs", mem>>30, cpus)
	}
	// t0+10 s: listed again (the same two) and read; b cannot be read, its
	// last reading stands.
	failRead["b"] = true
	readings["a"] = statsSample{need: 4 << 30, cpu: 20}
	mem, cpus = r.use(t0.Add(createdListEvery))
	if mem != 5<<30 || cpus < 2.99 || cpus > 3.01 || lists != 2 {
		t.Fatalf("b unread: %d GiB, %.2f CPUs, %d lists; want b's last reading kept", mem>>30, cpus, lists)
	}
	// From t0+20 s the lists fail: the containers stay known.
	listErr = errors.New("engine busy")
	if mem, _ := r.use(t0.Add(2 * createdListEvery)); mem != 5<<30 || lists != 3 {
		t.Fatalf("failed list: %d GiB, %d lists; want the known containers", mem>>30, lists)
	}
	// Lists that fail for more than three intervals after the last good one
	// (t0+10 s): it no longer says it measures them, so the node counts them
	// at their peaks again.
	r.use(t0.Add(3 * createdListEvery))
	r.use(t0.Add(4 * createdListEvery))
	if !r.measures(t0.Add(4*createdListEvery)) || r.measures(t0.Add(4*createdListEvery+time.Second)) {
		t.Fatal("measures should end three list intervals after the last good list")
	}
	// b is gone from the list: no longer counted; a new one, c, is read at once.
	listErr = nil
	ids = []string{"a", "c"}
	readings["c"] = statsSample{need: 512 << 20, cpu: 1}
	mem, _ = r.use(t0.Add(5 * createdListEvery))
	if mem != 4<<30+512<<20 || !r.measures(t0.Add(5*createdListEvery)) {
		t.Fatalf("after b went: %d MiB, want a's 4 GiB and c's 512 MiB", mem>>20)
	}
	if _, ok := r.last["b"]; ok {
		t.Fatal("b's reading kept after the list dropped it")
	}
}

// Nothing created: one list per createdListEvery, no reads.
func TestCreatedReaderWithoutContainers(t *testing.T) {
	t0 := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	lists := 0
	r := &createdReader{
		list: func(context.Context) ([]string, error) { lists++; return nil, nil },
		read: func(context.Context, string) (statsSample, error) {
			t.Fatal("read without containers")
			return statsSample{}, nil
		},
	}
	for i := 0; i < 20; i++ {
		if mem, cpus := r.use(t0.Add(time.Duration(i) * time.Second)); mem != 0 || cpus != 0 {
			t.Fatalf("use %d: %d, %.2f", i, mem, cpus)
		}
	}
	if lists != 2 {
		t.Fatalf("%d lists in 20 s, want 2", lists)
	}
}

// Over the Docker API the reader lists by the job's kran.created_by label,
// takes only running containers carrying exactly that label, and reads
// each with a one-shot stats call; its memory leaves page cache out.
func TestCreatedReaderOverTheDockerAPI(t *testing.T) {
	dir, err := os.MkdirTemp("", "kc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var filters []string
	mux := http.NewServeMux()
	mux.HandleFunc("/containers/json", func(w http.ResponseWriter, r *http.Request) {
		var f map[string][]string
		json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
		mu.Lock()
		filters = append(filters, f["label"]...)
		mu.Unlock()
		json.NewEncoder(w).Encode([]containerSummary{
			{ID: "run1", State: "running", Labels: map[string]string{createdByLabel: "0hjob"}},
			{ID: "done1", State: "exited", Labels: map[string]string{createdByLabel: "0hjob"}},
			{ID: "other", State: "running", Labels: map[string]string{createdByLabel: "0hjobother"}},
		})
	})
	mux.HandleFunc("/containers/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/stats") || r.URL.Query().Get("one-shot") != "true" {
			http.NotFound(w, r)
			return
		}
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/stats")
		if id != "run1" {
			t.Errorf("stats of %s", id)
		}
		w.Write([]byte(`{"memory_stats":{"usage":3221225472,"stats":{"active_file":536870912,"inactive_file":536870912}},"cpu_stats":{"cpu_usage":{"total_usage":7000000000}}}`))
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	r := newCreatedReader(newDockerAPI(sock), "0hjob")
	mem, _ := r.use(time.Now())
	if mem != 2<<30 {
		t.Fatalf("mem %d MiB, want 2048 (3 GiB less 1 GiB of page cache)", mem>>20)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(filters) != 1 || filters[0] != createdByLabel+"=0hjob" {
		t.Fatalf("filters %q", filters)
	}
}
