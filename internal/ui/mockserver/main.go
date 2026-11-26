// Command mockserver runs a simulated kran daemon API for UI development:
//
//	go run ./internal/ui/mockserver                 # API + built UI on :7271
//	go run ./internal/ui/mockserver -nodes 10 -jobs 200   # load test
//	go run ./internal/ui/mockserver -top            # kran top against the simulation
//	go run ./internal/ui/mockserver -as devmac      # as a machine that sent no job sees it
//
// The Vite dev server (cd web && npm run dev) proxies /api here.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/tui"
	"github.com/hafencity-dev/kran/internal/ui"
	"github.com/hafencity-dev/kran/internal/ui/mock"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:7271", "listen address")
	token := flag.String("token", "", "require this token (as a non-loopback UI would)")
	nodes := flag.Int("nodes", 3, "number of nodes (3 = gx10, devmac, e2e; more adds build nodes)")
	jobs := flag.Int("jobs", 0, "active jobs to sustain (0 = realistic)")
	seed := flag.Uint64("seed", 7, "simulation seed")
	top := flag.Bool("top", false, "run kran top against the simulation instead of serving HTTP")
	mesh := flag.Bool("mesh", false, "also show jobs of two linked machines (one of them stale)")
	as := flag.String("as", "", "show the mesh as this machine of it sees it (e.g. devmac: a machine that sent no job)")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opt := mock.Options{Seed: *seed, ExtraNodes: max(0, *nodes-3), TargetActive: *jobs, Viewer: *as}
	if *mesh {
		opt.MeshJobs = exampleMeshJobs(time.Now())
	}
	sim := mock.New(opt)
	go sim.Run(ctx.Done())

	if *top {
		if err := tui.Run(ctx, mock.Client{S: sim}); err != nil {
			fmt.Fprintln(os.Stderr, "kran top:", err)
			os.Exit(1)
		}
		return
	}

	api := sim.Handler(*token)
	assets := ui.Handler()
	srv := &http.Server{
		Addr: *addr,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				api.ServeHTTP(w, r)
				return
			}
			assets.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	url := "http://" + *addr + "/"
	if *token != "" {
		url += "#token=" + *token
	}
	log.Printf("mock kran daemon on %s", url)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// exampleMeshJobs: two running jobs and a waiting one of a linked
// "laptop", a running one of a "mini" that stopped answering, and one of a
// "ci-box" seen through the laptop.
func exampleMeshJobs(now time.Time) []proto.MeshJob {
	job := func(id, origin, node string, s proto.JobState) proto.Job {
		return proto.Job{
			Spec: proto.JobSpec{ID: id, Argv: []string{"go", "test", "./internal/" + id + "/..."}, Cwd: "/work/app",
				Workspace: proto.Workspace{Name: "app", Branch: "main"},
				Req:       proto.Requirements{CPUs: 4, Mem: 8 << 30},
				Owner:     proto.Owner{Kind: proto.OwnerAgent, ID: "a1", Name: "claude · app-a1"}, Priority: proto.PriorityNormal},
			State: s, Node: node, Origin: origin, QueuedAt: now.Add(-3 * time.Minute),
			Estimate: proto.Estimate{CPUs: 2, Mem: 4 << 30, Duration: 240, Source: "learned"},
			Alloc:    proto.Resources{CPUs: 4, Mem: 8 << 30},
		}
	}
	r1 := job("store", "laptop", "devmac", proto.JobRunning)
	r1.StartedAt, r1.Live = now.Add(-2*time.Minute), &proto.Resources{CPUs: 2.2, Mem: 3 << 30}
	w1 := job("api", "laptop", "", proto.JobQueued)
	w1.QueuePos, w1.Reason = 1, "waiting: every machine is busy; devmac frees 4 CPUs in ~2m"
	r2 := job("cache", "mini", "mini", proto.JobRunning)
	r2.StartedAt = now.Add(-5 * time.Minute)
	r3 := job("lint", "ci-box", "e2e", proto.JobRunning)
	r3.StartedAt, r3.Live = now.Add(-time.Minute), &proto.Resources{CPUs: 1.1, Mem: 1 << 30}
	return []proto.MeshJob{{Job: r1}, {Job: w1}, {Job: r2, Stale: true, SeenAt: now.Add(-20 * time.Second)}, {Job: r3, Via: "laptop"}}
}
