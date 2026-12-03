package execenv

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// A native job's own Docker socket (SPEC §6.8). A container job reaches
// Docker through kran's proxy, which labels what the job creates and records
// the containers it attaches to (its foreground work); a native
// job's docker CLI reached the engine directly, so the containers it ran in
// the foreground ran on after the job ended (2026-12-02: twelve hours at one
// core), and kran neither stopped nor named them. Now the supervisor of a
// native job serves the same proxy on a socket in the job's directory and
// hands it to the job as DOCKER_HOST (DOCKER_CONTEXT cleared), upstream the
// engine kran itself uses; the end rule of container jobs applies
// (jobctrend.go). It fails open: where the socket cannot be served the job
// runs as before and says so on one line, and a create the proxy cannot read
// goes on as the job sent it, unlabelled.
//
// Left as before: a job that names its own engine (DOCKER_HOST or
// DOCKER_CONTEXT in its environment) or asks for none (KRAN_DOCKER_PROXY=off,
// forwarded with --env), a tool that dials /var/run/docker.sock by its path,
// and a container the job starts with the socket mounted by path (that
// mount is the engine's own socket, as before).

// nativeDocker is what the supervisor needs to serve a native job's socket.
type nativeDocker struct {
	Listen   string `json:"listen"`   // the job's socket (DOCKER_HOST)
	Upstream string `json:"upstream"` // the engine's socket, as kran reaches it
	// HostSocket: the engine's socket as a container's bind mount names it;
	// testcontainers mounts it into its reaper (Ryuk), which must reach the
	// engine itself, not the job's socket that goes with the job.
	HostSocket string `json:"host_socket"`
}

// nativeDockerFor says whether a native job gets its own socket: kran knows
// a local engine, and the job named none of its own nor asked for none. A
// DOCKER_HOST that is no engine of this host does not count as the job's
// own (review of eeecbf2, N-1): a socket in kran's jobs dir (the one a
// native job gives its children, which a nested `kran run` forwards: its
// containers would be the outer job's), or a unix socket that is not here.
func (m *manager) nativeDockerFor(req *StartRequest, env []string, dir string) *nativeDocker {
	if strings.EqualFold(req.Spec.Env["KRAN_DOCKER_PROXY"], "off") {
		return nil
	}
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "DOCKER_HOST="); ok && !m.strayDockerHost(v) {
			return nil
		}
		if strings.HasPrefix(kv, "DOCKER_CONTEXT=") {
			return nil
		}
	}
	dk, _ := m.docker()
	if dk == nil || dk.sock == "" {
		return nil
	}
	if m.tun.nativeSockDir != "" {
		dir = m.tun.nativeSockDir
	}
	return &nativeDocker{Listen: filepath.Join(dir, "docker.sock"), Upstream: dk.sock, HostSocket: dk.hostSocket()}
}

// strayDockerHost: v (a DOCKER_HOST) names no engine of this host: a unix
// socket under kran's jobs dir, or one that is not a socket here.
func (m *manager) strayDockerHost(v string) bool {
	p, ok := strings.CutPrefix(v, "unix://")
	if !ok || p == "" {
		return false
	}
	p = filepath.Clean(p)
	if strings.HasPrefix(p, filepath.Clean(m.l.jobsDir())+string(filepath.Separator)) {
		return true
	}
	fi, err := os.Stat(p)
	return err != nil || fi.Mode()&os.ModeSocket == 0
}

// startNativeDocker serves the job's socket and points the job's
// environment at it; on failure the job runs as before and the returned
// line says so (printed on the job's stderr once it runs).
func (s *supervisor) startNativeDocker() string {
	nd := s.spec.NativeDocker
	if nd == nil || s.spec.Docker != nil {
		return ""
	}
	os.Remove(nd.Listen)
	ln, err := net.Listen("unix", nd.Listen)
	if err != nil {
		return fmt.Sprintf("kran: the job's own Docker socket could not be served (%v); docker reaches the engine directly, and the containers it runs in the foreground do not end with the job\n", err)
	}
	os.Chmod(nd.Listen, 0o600)
	s.nativeLn = ln
	var notified atomic.Bool
	// The record lies in the job dir, where endJobContainers reads it and
	// the node's other jobs read it as this job's holds.
	rec := &attachRecord{path: filepath.Join(s.dir, attachFile)}
	go serveDockerProxyNative(ln, nd.Upstream, s.spec.JobID, rec, func(err error) {
		if notified.CompareAndSwap(false, true) {
			s.logf("the job's Docker proxy passed on a request it could not read, unmarked: %v", err)
		}
	})
	s.spec.Env = nativeDockerEnv(s.spec.Env, nd)
	return ""
}

// nativeDockerEnv is env with DOCKER_HOST at the job's socket and
// DOCKER_CONTEXT cleared; testcontainers' reaper gets the engine's own
// socket unless the job set one.
func nativeDockerEnv(env []string, nd *nativeDocker) []string {
	out := make([]string, 0, len(env)+2)
	tc := false
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "DOCKER_HOST="), strings.HasPrefix(kv, "DOCKER_CONTEXT="):
			continue
		case strings.HasPrefix(kv, "TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE="):
			tc = true
		}
		out = append(out, kv)
	}
	out = append(out, "DOCKER_HOST=unix://"+nd.Listen)
	if !tc && nd.HostSocket != "" {
		out = append(out, "TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE="+nd.HostSocket)
	}
	return out
}
