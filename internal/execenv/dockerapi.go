package execenv

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/dockercli"
)

// dockerAPI is a minimal Docker Engine API client over the daemon's unix
// socket, used for cheap queries (version, info, stats, list). Everything
// that streams or builds goes through the docker CLI, which handles TTYs,
// signal proxying and BuildKit for us.
type dockerAPI struct {
	sock string
	hc   *http.Client
}

func newDockerAPI(sock string) *dockerAPI {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
		MaxIdleConns:    2,
		IdleConnTimeout: 30 * time.Second,
	}
	return &dockerAPI{sock: sock, hc: &http.Client{Transport: tr, Timeout: 20 * time.Second}}
}

func (d *dockerAPI) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker api %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &e) == nil && e.Message != "" {
			return &dockerError{status: resp.StatusCode, msg: e.Message}
		}
		return &dockerError{status: resp.StatusCode, msg: strings.TrimSpace(string(b))}
	}
	if v == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func (d *dockerAPI) postJSON(ctx context.Context, path string, body any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := d.hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker api %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &e) == nil && e.Message != "" {
			return &dockerError{status: resp.StatusCode, msg: e.Message}
		}
		return &dockerError{status: resp.StatusCode, msg: strings.TrimSpace(string(b))}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// updateCPUs updates a running container's CPU quota directly over the Docker
// Engine HTTP API (equivalent to `docker update --cpus`), avoiding CLI process
// forks on every CPU share rebalance.
func (d *dockerAPI) updateCPUs(ctx context.Context, name string, cpus float64) error {
	if math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus <= 0 {
		return fmt.Errorf("docker update %s: invalid cpu ceiling %v", name, cpus)
	}
	nano := int64(math.Round(cpus * 1e9))
	if nano < 10_000_000 { // 0.01 CPU minimum (Docker --cpus unit)
		nano = 10_000_000
	}
	uctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return d.postJSON(uctx, "/containers/"+url.PathEscape(name)+"/update", struct {
		NanoCpus int64 `json:"NanoCpus"`
	}{NanoCpus: nano})
}

type dockerError struct {
	status int
	msg    string
}

func (e *dockerError) Error() string { return fmt.Sprintf("docker: %s (HTTP %d)", e.msg, e.status) }

func isNotFound(err error) bool {
	var de *dockerError
	return errors.As(err, &de) && de.status == http.StatusNotFound
}

type dockerVersion struct {
	Version    string `json:"Version"`
	APIVersion string `json:"ApiVersion"`
	Os         string `json:"Os"`
	Arch       string `json:"Arch"`
}

type dockerInfo struct {
	ID            string `json:"ID"`
	NCPU          int    `json:"NCPU"`
	MemTotal      int64  `json:"MemTotal"`
	OSType        string `json:"OSType"`
	Architecture  string `json:"Architecture"`
	ServerVersion string `json:"ServerVersion"`
	Name          string `json:"Name"`
	DockerRootDir string `json:"DockerRootDir"`
	// CPUSet: the daemon can pin a container to CPUs (--cpuset-cpus).
	CPUSet bool `json:"CPUSet"`
	// SecurityOptions lists e.g. "name=rootless" for a rootless daemon.
	SecurityOptions []string `json:"SecurityOptions"`
	// CgroupDriver ("cgroupfs", "systemd") and CgroupVersion ("1", "2"):
	// where a container's cgroup goes (poolparent.go).
	CgroupDriver  string `json:"CgroupDriver"`
	CgroupVersion string `json:"CgroupVersion"`
}

// rootless reports a rootless Docker daemon: it cannot raise limits above
// its own.
func (i dockerInfo) rootless() bool {
	for _, o := range i.SecurityOptions {
		if o == "name=rootless" || strings.HasPrefix(o, "name=rootless,") {
			return true
		}
	}
	return false
}

type containerSummary struct {
	ID         string            `json:"Id"`
	Names      []string          `json:"Names"`
	Labels     map[string]string `json:"Labels"`
	State      string            `json:"State"`
	HostConfig struct {
		NetworkMode string `json:"NetworkMode"`
	} `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]struct{} `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type string `json:"Type"`
		Name string `json:"Name"`
	} `json:"Mounts"`
}

// containers lists containers (all states) carrying the label filter.
func (d *dockerAPI) containers(ctx context.Context, label string) ([]containerSummary, error) {
	return d.containersWhere(ctx, map[string][]string{"label": {label}})
}

// containersWhere lists containers (all states) matching Docker filters.
func (d *dockerAPI) containersWhere(ctx context.Context, filters map[string][]string) ([]containerSummary, error) {
	f, _ := json.Marshal(filters)
	var out []containerSummary
	err := d.get(ctx, "/containers/json?all=1&filters="+url.QueryEscape(string(f)), &out)
	return out, err
}

type statsSample struct {
	// mem is what `docker stats` shows (usage less inactive page cache);
	// need is what the kernel cannot take back: usage less all of the page
	// cache on the file LRUs (active_file + inactive_file), i.e. anonymous
	// memory, shmem/tmpfs and kernel memory (SPEC §6.3). need == mem when
	// the engine reports no file LRUs.
	mem, need int64
	// split: the engine reported the file LRUs, so need leaves page cache out.
	split bool
	cpu   float64 // seconds
}

// statsNeed is what of a container's memory the kernel cannot take back
// (statsSample.need; dockercli.HeldMemory, which the node counts the
// containers jobs left running by too).
func statsNeed(usage int64, st map[string]int64) (int64, bool) {
	return dockercli.HeldMemory(usage, st)
}

// stats returns one stats sample of a running container.
func (d *dockerAPI) stats(ctx context.Context, name string) (statsSample, error) {
	var st struct {
		MemoryStats struct {
			Usage int64            `json:"usage"`
			Stats map[string]int64 `json:"stats"`
		} `json:"memory_stats"`
		CPUStats struct {
			CPUUsage struct {
				TotalUsage int64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
	}
	if err := d.get(ctx, "/containers/"+url.PathEscape(name)+"/stats?stream=false&one-shot=true", &st); err != nil {
		return statsSample{}, err
	}
	// Like `docker stats`: page cache that can be reclaimed is not "used".
	mem := st.MemoryStats.Usage - st.MemoryStats.Stats["inactive_file"]
	if mem < 0 {
		mem = st.MemoryStats.Usage
	}
	need, ok := statsNeed(st.MemoryStats.Usage, st.MemoryStats.Stats)
	if !ok {
		need = mem
	}
	return statsSample{mem: mem, need: min(need, mem), split: ok, cpu: float64(st.CPUStats.CPUUsage.TotalUsage) / 1e9}, nil
}

// apiVersionAtLeast compares "1.45"-style API versions.
func apiVersionAtLeast(v string, major, minor int) bool {
	var a, b int
	if _, err := fmt.Sscanf(v, "%d.%d", &a, &b); err != nil {
		return false
	}
	return a > major || a == major && b >= minor
}

// createdUse is what the running containers the job created through
// kran's Docker proxy use now (createdReader); nothing without the Docker
// API. Called by the sampling goroutine only.
func (s *supervisor) createdUse(now time.Time) (int64, float64) {
	if s.created == nil {
		d := s.spec.Docker
		if d == nil || d.API == "" || s.spec.JobID == "" {
			return 0, 0
		}
		s.statMu.Lock()
		if s.api == nil {
			s.api = newDockerAPI(d.API)
		}
		api := s.api
		s.statMu.Unlock()
		s.created = newCreatedReader(api, s.spec.JobID)
	}
	return s.created.use(now)
}

// dockerStats is the supervisor's usage probe for container jobs.
func (s *supervisor) dockerStats(name string) (statsSample, bool) {
	d := s.spec.Docker
	if d == nil || d.API == "" {
		return statsSample{}, false
	}
	s.statMu.Lock()
	if s.api == nil {
		s.api = newDockerAPI(d.API)
	}
	api := s.api
	s.statMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := api.stats(ctx, name)
	return st, err == nil
}

// archiveFile reads one file of a container (running or stopped) through
// the engine's archive API (`docker cp`): its last limit bytes, from the
// start of a line where the file is longer (an append-only record keeps its
// newest lines: review of 1c278f1, R2-1); a path that is not there is an
// error.
func (d *dockerAPI) archiveFile(ctx context.Context, id, path string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/containers/"+url.PathEscape(id)+"/archive?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Transport: d.hc.Transport}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, &dockerError{status: resp.StatusCode, msg: "archive " + path}
	}
	tr := tar.NewReader(resp.Body)
	for {
		h, err := tr.Next()
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg {
			if h.Size <= limit {
				return io.ReadAll(io.LimitReader(tr, limit))
			}
			if _, err := io.CopyN(io.Discard, tr, h.Size-limit); err != nil {
				return nil, err
			}
			b, err := io.ReadAll(io.LimitReader(tr, limit))
			if err != nil {
				return nil, err
			}
			// The first line was cut: it starts after the first newline.
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				b = b[i+1:]
			}
			return b, nil
		}
	}
}
