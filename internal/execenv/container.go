package execenv

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/dockercli"
	"github.com/hafencity-dev/kran/internal/oomscore"
	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/version"
	"github.com/hafencity-dev/kran/internal/workspace"
)

//go:embed runner.Dockerfile
var runnerDockerfile string

// LabelNetwork=private gives a container job a network of its own instead of
// the machine's: loopback, one interface nobody else touches and the way out
// through Docker's bridge (SPEC §6.8). A label, because an origin on an older
// kran passes labels on. The job finds KRAN_NETWORK=private, so it can tell
// that its node knew the label.
const (
	LabelNetwork   = "kran.network"
	networkPrivate = "private"
)

// jobNetwork is the container's --network and what the job is told of it.
func jobNetwork(labels map[string]string) (network, told string) {
	if labels[LabelNetwork] == networkPrivate {
		return "bridge", networkPrivate
	}
	return "host", ""
}

var chromiumPin = regexp.MustCompile(`(?m)^ARG CHROMIUM_VERSION=([0-9]+(?:\.[0-9]+)+)-`)

// chromiumVersion is the browser version the runner image of this Dockerfile
// has at $KRAN_CHROMIUM (152.0.7977.82), or "" when it has none. The node
// names it among its container runtime's toolchains, so an origin that knows
// this version, or one that only passes the reading on, can tell which
// machines run a browser job, and with which browser (SPEC §6.8).
func chromiumVersion(dockerfile string) string {
	if m := chromiumPin.FindStringSubmatch(dockerfile); m != nil {
		return m[1]
	}
	return ""
}

// Fixed paths inside job and helper containers.
const (
	ctrSlots = "/kran/slots"
	ctrCache = "/kran/cache"
	ctrTools = "/kran/tools"
	ctrHome  = "/kran/cache/home"
)

// dockerEnv is a reachable Docker daemon.
type dockerEnv struct {
	cli    string // docker CLI
	host   string // DOCKER_HOST used for every CLI call
	sock   string // unix socket path of the API ("" when not a unix socket)
	api    *dockerAPI
	ver    dockerVersion
	info   dockerInfo
	cliEnv []string

	mu         sync.Mutex
	ready      bool              // volumes and image verified
	sockGID    int               // group of /var/run/docker.sock inside the Docker host
	syncBin    string            // kran binary path inside the sync container
	syncAt     time.Time         // when the sync helper was last seen running with syncBin
	volDirs    map[string]string // volume name → its directory on the Docker host
	volBorn    map[string]string // volume name → CreatedAt when prepareVolumes set it up
	volCheckAt time.Time         // when volumesIntact last verified volBorn
	volPrepGen uint64            // incremented each time prepareVolumes succeeds
	// The access check (checkAccessLocked): its key, its verdict ("" =
	// a job can write its workspace and use the Docker socket) and when it
	// ran.
	accessKey string
	accessWhy string
	accessAt  time.Time
	// What the access check read of the CPUs (cpupool.go): the CPUs a
	// container may run on (nil: not read) and the runtime's conversion of
	// --cpu-shares to weights.
	cpuIDs  []int
	cpuConv cpuConv
}

// syncRecheck: how long a verified sync helper is trusted without asking
// Docker again. Each check is a docker CLI round trip (100 ms or more on a
// Mac); a helper that vanished meanwhile makes the next run fail without
// side effects, which re-checks and retries (volumeRun).
const syncRecheck = time.Minute

// volRecheck: how often verified Docker volumes are re-checked via the Engine
// API. Avoiding 2-3 synchronous HTTP GETs under dk.mu on every AcquireSlot,
// Diff, Commit, and Start eliminates readiness serialization on the hot path
// while still detecting external `docker volume rm` within 30s (or on error).
const volRecheck = 30 * time.Second

// sameDocker reports whether two probes found the same Docker daemon, so
// what was verified on the first still holds.
func sameDocker(a, b *dockerEnv) bool {
	return a != nil && b != nil && a.cli == b.cli && a.host == b.host &&
		a.info.ID == b.info.ID && a.info.ServerVersion == b.info.ServerVersion
}

// inherit carries the verified state of an earlier probe of the same
// Docker daemon over to a fresh one (Refresh probes every few minutes;
// without this every refresh cost the next container sync a volume setup
// container and a helper check).
func (dk *dockerEnv) inherit(old *dockerEnv) {
	if !sameDocker(old, dk) {
		return
	}
	old.mu.Lock()
	ready, gid, bin, at := old.ready, old.sockGID, old.syncBin, old.syncAt
	vcheck := old.volCheckAt
	var dirs map[string]string
	if len(old.volDirs) > 0 {
		dirs = make(map[string]string, len(old.volDirs))
		for k, v := range old.volDirs {
			dirs[k] = v
		}
	}
	var vborn map[string]string
	if len(old.volBorn) > 0 {
		vborn = make(map[string]string, len(old.volBorn))
		for k, v := range old.volBorn {
			vborn[k] = v
		}
	}
	akey, awhy, aat := old.accessKey, old.accessWhy, old.accessAt
	ids, conv := old.cpuIDs, old.cpuConv
	old.mu.Unlock()
	dk.mu.Lock()
	dk.ready, dk.sockGID, dk.syncBin, dk.syncAt, dk.volDirs = ready, gid, bin, at, dirs
	dk.volBorn, dk.volCheckAt = vborn, vcheck
	dk.accessKey, dk.accessWhy, dk.accessAt = akey, awhy, aat
	dk.cpuIDs, dk.cpuConv = ids, conv
	dk.mu.Unlock()
}

func (m *manager) containerSetting() string {
	switch strings.ToLower(strings.TrimSpace(m.opts.Container)) {
	case "false", "off", "no", "0", "disabled":
		return "off"
	case "true", "on", "yes", "1", "enabled":
		return "on"
	}
	return "auto"
}

// findDockerCLI looks on the login PATH, then where Docker Desktop, Colima,
// OrbStack, Rancher Desktop and Homebrew put it.
func findDockerCLI(path, home string) string { return dockercli.Find(path, home) }

func (m *manager) probeDocker(ctx context.Context) (*dockerEnv, string) {
	if m.containerSetting() == "off" {
		return nil, "container runtime disabled in config (runtime.container.enabled)"
	}
	if !m.tun.probeDocker {
		return nil, "docker probing disabled"
	}
	he := m.hostEnv()
	cli := findDockerCLI(he.path, he.home)
	if cli == "" {
		return nil, "Docker is not installed on " + m.opts.NodeName
	}
	base := []string{"PATH=" + he.path, "HOME=" + he.home, "DOCKER_CLI_HINTS=false"}
	if v := os.Getenv("DOCKER_CONFIG"); v != "" {
		base = append(base, "DOCKER_CONFIG="+v)
	}
	host := os.Getenv("DOCKER_HOST")
	ctxHost := ""
	if host == "" {
		ctxHost = dockercli.ContextHost(ctx, cli, base)
	}
	host = dockercli.Endpoint(host, ctxHost, he.home, os.Getenv("XDG_RUNTIME_DIR"), nil)
	dk := &dockerEnv{cli: cli, host: host, cliEnv: append(base, "DOCKER_HOST="+host)}
	sock, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		return nil, fmt.Sprintf("Docker endpoint %s is not a local socket; kran needs a local Docker", host)
	}
	dk.sock = sock
	dk.api = newDockerAPI(sock)
	actx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := dk.api.get(actx, "/version", &dk.ver); err != nil {
		return nil, fmt.Sprintf("Docker is not reachable on %s (%v); start Docker (or Colima) there", m.opts.NodeName, err)
	}
	if err := dk.api.get(actx, "/info", &dk.info); err != nil {
		return nil, fmt.Sprintf("Docker is not reachable on %s (%v)", m.opts.NodeName, err)
	}
	return dk, ""
}

func normArch(a string) string {
	switch a {
	case "aarch64", "arm64":
		return "arm64"
	case "x86_64", "amd64":
		return "amd64"
	}
	return a
}

// vmLayout: Docker runs in a VM of its own (macOS), or a test stands in
// for one (forceVolume).
func (m *manager) vmLayout() bool { return runtime.GOOS != "linux" || m.tun.forceVolume }

// useVolume: container slots live in the kran-slots volume and the sync
// helper writes them, where Docker runs in a VM, and on Linux where the
// Docker daemon is rootless: its user namespace maps the job's uid to
// another uid on the host, so a bind-mounted host directory of the node's
// account is not the job's to write, while the volume is (SPEC §6.8).
func (m *manager) useVolume() bool { return m.vmLayout() || m.rootless.Load() }

// hostSocket is the Docker socket as the daemon resolves a bind mount's
// source: /var/run/docker.sock inside the Docker host (a VM, or the host of
// a rootful daemon). A rootless daemon on Linux listens on a socket of its
// own (its DOCKER_HOST, usually $XDG_RUNTIME_DIR/docker.sock); the
// /var/run/docker.sock it sees is another daemon's (the host's rootful
// one) or none.
func (dk *dockerEnv) hostSocket() string {
	if runtime.GOOS == "linux" && dk.info.rootless() && dk.sock != "" {
		return dk.sock
	}
	return "/var/run/docker.sock"
}

// containerRuntime describes the container runtime for Runtimes().

func (m *manager) containerRuntime(ctx context.Context, dk *dockerEnv, reason string) (proto.Runtime, bool) {
	rt := proto.Runtime{Kind: proto.RuntimeContainer, OS: "linux", Arch: runtime.GOARCH}
	// The Linux binary is the node's own defect, whatever Docker does: say
	// so even while Docker is down, so fixing Docker does not uncover it.
	var prob *proto.RuntimeProblem
	if m.useVolume() && m.opts.LinuxBinary != "" && m.containerSetting() != "off" {
		prob = CheckLinuxRuntime(m.opts.LinuxBinary, version.Version)
	}
	m.reportLinuxRuntime(prob)
	if dk == nil {
		// Worth showing on macOS (that is where Linux jobs need it), when
		// the user enabled it explicitly, or on a node that has used it
		// (it built or ran a runner image): Docker there is away for a
		// while (a restart; it came up after the daemon), and the runtime
		// must show unavailable with the reason, so status and doctor say
		// it and the node's info is read again every 30 s until it is
		// back. Noise elsewhere.
		if runtime.GOOS == "darwin" || m.containerSetting() == "on" || len(m.imageUses()) > 0 {
			rt.Reason = reason
			if prob != nil {
				rt.Reason += "; and " + LinuxRuntimeCause(prob)
			}
			rt.Problem = prob
			return rt, true
		}
		return rt, false
	}
	rt.CPUs, rt.Mem = dk.info.NCPU, dk.info.MemTotal
	rt.Arch = normArch(dk.info.Architecture)
	rt.Docker = true
	rt.NoKillScore = noKillScore(dk.info)
	rt.FsyncOff = m.opts.FsyncOff
	rt.Toolchains = map[string]string{"mise": "auto"}
	if v := chromiumVersion(m.dockerfile()); v != "" {
		rt.Toolchains["chromium"] = v
	}
	switch {
	case dk.info.OSType != "" && dk.info.OSType != "linux":
		rt.Reason = "Docker runs " + dk.info.OSType + " containers; kran needs Linux containers"
	case m.useVolume() && !apiVersionAtLeast(dk.ver.APIVersion, 1, 45):
		rt.Reason = fmt.Sprintf("Docker %s is too old: same-path workspace mounts need Docker 26 or newer", dk.ver.Version)
	case m.useVolume() && m.runnerBinary() == "":
		rt.Reason = "no Linux kran binary for the sync helper; run `kran upgrade` to fetch it"
	case prob != nil:
		rt.Reason = LinuxRuntimeCause(prob)
	default:
		rt.Available = true
	}
	rt.Problem = prob
	return rt, true
}

// reportLinuxRuntime logs the Linux binary's state once at start and again
// whenever it changes (Refresh runs every 30 s while a runtime is
// unavailable; the log gets the line once, `kran status` keeps showing it).
func (m *manager) reportLinuxRuntime(prob *proto.RuntimeProblem) {
	if !m.useVolume() || m.opts.LinuxBinary == "" || m.containerSetting() == "off" {
		return
	}
	key := "ok"
	if prob != nil {
		key = prob.Code + "|" + prob.Path
	}
	m.rtMu.Lock()
	same := m.lrKey == key
	m.lrKey = key
	m.rtMu.Unlock()
	if same {
		return
	}
	if prob == nil {
		m.logf("container runtime: linux runtime for %s found at %s", strings.TrimPrefix(version.Version, "v"), m.opts.LinuxBinary)
		return
	}
	m.logf("container runtime: this node cannot run container jobs until it is fixed (native jobs are unaffected): %s", LinuxRuntimeCause(prob))
}

func checkFile(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a file", p)
	}
	return nil
}

func (m *manager) volume(kind string) string { return m.ns + "-" + kind }
func (m *manager) syncName() string          { return SyncHelperName(m.ns) }

// SyncHelperName is the name of the long-lived helper container a node
// keeps in its container runtime for the given namespace ("": the default).
func SyncHelperName(namespace string) string {
	if namespace == "" {
		namespace = "kran"
	}
	return namespace + "-sync"
}

func (m *manager) dockerfile() string {
	if m.tun.runnerDockerfile != "" {
		return m.tun.runnerDockerfile
	}
	return runnerDockerfile
}

func (m *manager) imageTag() string { return runnerTag(m.ns, version.Version) }

// dockerCmd runs a docker CLI command and returns stdout; errors include
// docker's stderr.
func (dk *dockerEnv) run(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, dk.cli, args...)
	cmd.Env = dk.cliEnv
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 600 {
			msg = "…" + msg[len(msg)-600:]
		}
		return out, fmt.Errorf("docker %s: %v: %s", args[0], err, msg)
	}
	return out, nil
}

// ensureContainerReady makes sure volumes, the runner image and (macOS) the
// sync helper exist, verifying volume generations on start (outside dk.mu so
// concurrent starts do not serialize on Docker API GETs). The image is built
// once per kran version, serialized across processes by a lock file.
func (m *manager) ensureContainerReady(ctx context.Context, onPhase func(proto.Phase)) error {
	return m.ensureContainerReadyOpt(ctx, onPhase, true)
}

func (m *manager) ensureContainerReadyOpt(ctx context.Context, onPhase func(proto.Phase), verifyVolumes bool) error {
	dk, reason := m.docker()
	if dk == nil {
		return fmt.Errorf("%w: %s", ErrRuntimeUnavailable, reason)
	}
	if err := m.makeRoomForImage(ctx, dk); err != nil {
		return err
	}
	m.rtMu.Lock()
	rts := m.runtimes // not Runtimes: a trim pause holds back new slots, not jobs that have one
	m.rtMu.Unlock()
	for _, rt := range rts {
		if rt.Kind == proto.RuntimeContainer && !rt.Available {
			return fmt.Errorf("%w: %s", ErrRuntimeUnavailable, rt.Reason)
		}
	}
	expected := m.expectedVolumes()
	// Snapshot readiness and volume generations under dk.mu, then run the
	// Docker Engine volume inspection OUTSIDE dk.mu so concurrent container
	// starts never serialize behind slow HTTP GETs. Sync hot-path callers
	// (AcquireSlot, Diff, Commit) pass verifyVolumes=false and recheck at
	// volRecheck (30s); job starts pass verifyVolumes=true so recreated
	// volumes are detected immediately before mounting.
	dk.mu.Lock()
	needCheck := dk.ready && (verifyVolumes || len(dk.volBorn) < len(expected) || m.now().Sub(dk.volCheckAt) >= volRecheck)
	var bornSnap map[string]string
	var api *dockerAPI
	var prepGen uint64
	if needCheck {
		api = dk.api
		prepGen = dk.volPrepGen
		bornSnap = make(map[string]string, len(dk.volBorn))
		for k, v := range dk.volBorn {
			bornSnap[k] = v
		}
	}
	dk.mu.Unlock()

	intact, verified := true, false
	if needCheck {
		intact, verified = volumesIntact(ctx, api, bornSnap, expected)
	}

	dk.mu.Lock()
	defer dk.mu.Unlock()
	if needCheck && dk.ready && dk.volPrepGen == prepGen {
		if !intact {
			// Removed, recreated, or missing initial generation behind kran's
			// back (docker volume rm, a prune, a cleanup): Docker recreates a
			// missing named volume empty, without the directories every job
			// mounts from it.
			m.logf("container runtime: a kran volume was removed or recreated; setting the volumes up again")
			dk.ready = false
		} else if verified {
			dk.volCheckAt = m.now()
		}
	}
	if !dk.ready {
		if err := m.ensureImage(ctx, dk, onPhase); err != nil {
			return err
		}
		if err := m.prepareVolumes(ctx, dk); err != nil {
			return err
		}
		dk.ready = true
	}
	if m.useVolume() {
		if err := m.ensureSync(ctx, dk); err != nil {
			return err
		}
	}
	if why := m.checkAccessLocked(ctx, dk); why != "" {
		return fmt.Errorf("%w: %s", ErrRuntimeUnavailable, why)
	}
	return nil
}

func flockCtx(ctx context.Context, f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// prepareVolumes creates kran's volumes and hands their top dirs to the
// node user (jobs run as that user, never root), and learns the group of
// the Docker socket inside the Docker host so jobs can use it.
func (m *manager) prepareVolumes(ctx context.Context, dk *dockerEnv) error {
	vols := []string{"cache", "tools"}
	if m.useVolume() {
		vols = append(vols, "slots")
	}
	args := []string{"run", "--rm", "--user", "0", "--label", "kran.ns=" + m.ns,
		"-v", dk.hostSocket() + ":/var/run/docker.sock"}
	var dirs []string
	for _, v := range vols {
		if _, err := dk.run(ctx, nil, "volume", "create", "--label", "kran.ns="+m.ns, m.volume(v)); err != nil {
			return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
		}
		args = append(args, "--mount", "type=volume,src="+m.volume(v)+",dst=/kran/"+v)
		dirs = append(dirs, "/kran/"+v)
	}
	owner := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid())
	// The cache lock: jobs hold it shared, the cache trim exclusively.
	lock := ctrCache + "/" + cacheLockFile
	script := fmt.Sprintf("mkdir -p %s/bin %s/home %s/mise && touch %s && chown %s %s %s/bin %s/home %s/mise %s && { stat -c %%g /var/run/docker.sock 2>/dev/null || echo -1; }",
		ctrTools, ctrCache, ctrCache, lock, owner, strings.Join(dirs, " "), ctrTools, ctrCache, ctrCache, lock)
	args = append(args, "--entrypoint", "/bin/sh", m.imageTag(), "-c", script)
	out, err := dk.run(ctx, nil, args...)
	if err != nil {
		return fmt.Errorf("%w: preparing volumes: %v", ErrRuntimeUnavailable, err)
	}
	f := strings.Fields(string(out))
	if len(f) > 0 {
		dk.sockGID, _ = strconv.Atoi(f[len(f)-1])
	}
	dk.volDirs = nil // (re)created volumes may live elsewhere
	dk.volBorn = map[string]string{}
	for _, v := range vols {
		if born, ok := volumeCreated(ctx, dk, m.volume(v)); ok {
			dk.volBorn[m.volume(v)] = born
		}
	}
	dk.volPrepGen++
	if len(dk.volBorn) == len(vols) {
		dk.volCheckAt = m.now()
	} else {
		// Initial inspection missed one or more volume generations; keep
		// volCheckAt zero so the next call re-prepares/verifies them.
		dk.volCheckAt = time.Time{}
	}
	return nil
}

// volumeCreated is a volume's creation time as Docker reports it.
func volumeCreated(ctx context.Context, dk *dockerEnv, name string) (string, bool) {
	if dk.api == nil {
		return "", false
	}
	var v struct{ CreatedAt string }
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := dk.api.get(ctx, "/volumes/"+name, &v); err != nil || v.CreatedAt == "" {
		return "", false
	}
	return v.CreatedAt, true
}

// expectedVolumes returns the Docker volume names kran manages on this node.
func (m *manager) expectedVolumes() []string {
	vols := []string{m.volume("cache"), m.volume("tools")}
	if m.useVolume() {
		vols = append(vols, m.volume("slots"))
	}
	return vols
}

// volumesIntact reports whether every expected volume prepareVolumes set up is
// still the same one (one API call each, no process, run without holding
// dk.mu). intact errs towards true on transient API errors so busy Docker does
// not tear down healthy volumes; verified is true only when every expected
// volume was conclusively checked. If an expected volume has no recorded
// initial generation (volBorn[name] == ""), intact returns false so
// prepareVolumes re-runs and guarantees directories/ownership rather than
// blindly trusting a volume that may have been recreated empty.
func volumesIntact(ctx context.Context, api *dockerAPI, volBorn map[string]string, expected []string) (intact, verified bool) {
	if api == nil {
		return true, false
	}
	verified = true
	for _, name := range expected {
		born := volBorn[name]
		if born == "" {
			return false, true // missing initial generation: must re-prepare
		}
		var v struct{ CreatedAt string }
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := api.get(cctx, "/volumes/"+name, &v)
		cancel()
		switch {
		case isNotFound(err):
			return false, true // gone
		case err != nil || v.CreatedAt == "":
			verified = false
			continue
		case v.CreatedAt != born:
			return false, true // recreated
		}
	}
	return true, verified
}

// ensureSync keeps the long-lived helper container that writes slots into
// the kran-slots volume (macOS: the volume lives inside the Docker VM). The
// helper binary lives in that container's own root-owned file system, not
// in a volume: job containers mount the volumes, and a job that replaced the
// helper would write every repo's slots. (A job given the Docker socket can
// still reach it; SPEC §9.)
func (m *manager) ensureSync(ctx context.Context, dk *dockerEnv) error {
	name := m.syncName()
	sum, err := m.linuxBinaryHash()
	if err != nil {
		return fmt.Errorf("%w: Linux kran binary: %v", ErrRuntimeUnavailable, err)
	}
	bin := "/usr/local/bin/kran-sync-" + sum[:16]
	if dk.syncBin == bin && m.now().Sub(dk.syncAt) < syncRecheck {
		return nil
	}
	out, err := dk.run(ctx, nil, "inspect", "--format", `{{.State.Running}} {{.Config.Image}}`, name)
	running := err == nil && strings.HasPrefix(string(out), "true ") && strings.TrimSpace(strings.TrimPrefix(string(out), "true ")) == m.imageTag()
	if !running {
		// The volumes may be gone with it (docker volume prune, a
		// reset Docker VM): set them up again first.
		if err := m.prepareVolumes(ctx, dk); err != nil {
			return err
		}
		dk.run(ctx, nil, "rm", "--force", name)
		_, err := dk.run(ctx, nil, m.syncHelperArgs(name)...)
		if err != nil {
			return fmt.Errorf("%w: starting the sync helper: %v", ErrRuntimeUnavailable, err)
		}
		dk.syncBin = ""
	}
	if dk.syncBin == bin {
		return nil
	}
	// The binary there is checked by its content, not only that it is
	// there: a copy cut short (a daemon restart in the middle, live on
	// 2026-11-20) left a third of it, which `test -x` took for good, and
	// every sync failed until the helper was recreated.
	switch st, err := checkSyncBin(ctx, dk, name, bin, sum); {
	case err != nil:
		// The look could not run: nothing is copied on its word; the
		// start fails and the next one looks again (review S1).
		return fmt.Errorf("%w: could not check the sync helper's binary: %v", ErrRuntimeUnavailable, err)
	case st == syncBinWhole:
	default:
		if st == syncBinMismatch {
			m.logf("container runtime: the sync helper's binary %s is not whole (its SHA-256 differs); installing it again", bin)
		}
		if err := installSyncBin(ctx, dk, name, m.runnerBinary(), bin, sum); err != nil {
			return err
		}
	}
	dk.syncBin = bin
	dk.syncAt = m.now()
	return nil
}

// syncBinState is what a look at a helper binary found.
type syncBinState int

const (
	syncBinWhole    syncBinState = iota // its SHA-256 is the binary's
	syncBinAbsent                       // no such file
	syncBinMismatch                     // a file whose SHA-256 differs: cut short, or another file
)

// checkSyncBin looks at the helper's file p: whole (its SHA-256, by
// sha256sum in the helper, is sum, the hash whose start names it), absent,
// or a mismatch. err: the look itself could not run (the helper does not
// answer, docker failed); then nothing is known, and nothing is copied on
// its word (review S1).
func checkSyncBin(ctx context.Context, dk *dockerEnv, name, p, sum string) (syncBinState, error) {
	out, err := dk.run(ctx, nil, "exec", name, "sh", "-c", `if [ -e "$1" ]; then sha256sum "$1"; else echo absent; fi`, "sh", p)
	if err != nil {
		return syncBinMismatch, err
	}
	f := strings.Fields(string(out))
	switch {
	case len(f) == 1 && f[0] == "absent":
		return syncBinAbsent, nil
	case len(f) >= 1 && f[0] == sum:
		return syncBinWhole, nil
	case len(f) >= 1 && len(f[0]) == 64:
		return syncBinMismatch, nil
	}
	return syncBinMismatch, fmt.Errorf("unexpected answer %q", strings.TrimSpace(string(out)))
}

// ctrRunnerKran is the kran binary inside the runner image, the helper's
// own: the same Linux binary, so a copy of it inside the helper costs no
// transfer from the host.
const ctrRunnerKran = "/usr/local/lib/kran/kran"

// installSyncBin puts the Linux kran binary into the helper whole or not
// at all: copied under a name of its own for this attempt (review S3),
// checked by its SHA-256, made root's and executable, and only then
// renamed to bin. It copies the image's own binary inside the helper
// first and the host's (src) only when that one is not the right one. A
// copy cut short leaves only its temporary file (removed at the next
// attempt); bin is whole or absent.
func installSyncBin(ctx context.Context, dk *dockerEnv, name, src, bin, sum string) error {
	tag := make([]byte, 6)
	rand.Read(tag)
	tmp := bin + ".part-" + hex.EncodeToString(tag)
	// Temporary files of attempts a restart cut short.
	dk.run(ctx, nil, "exec", "--user", "0", name, "sh", "-c", `rm -f "$1".part-*`, "sh", bin)
	fail := func(what string, err error) error {
		dk.run(ctx, nil, "exec", "--user", "0", name, "rm", "-f", tmp)
		return fmt.Errorf("%w: %s: %v", ErrRuntimeUnavailable, what, err)
	}
	state := syncBinAbsent
	if _, err := dk.run(ctx, nil, "exec", "--user", "0", name, "cp", ctrRunnerKran, tmp); err == nil {
		st, err := checkSyncBin(ctx, dk, name, tmp, sum)
		if err != nil {
			return fail("checking the Linux kran binary copied in the sync helper (the check could not run)", err)
		}
		state = st
	}
	if state != syncBinWhole {
		if _, err := dk.run(ctx, nil, "cp", src, name+":"+tmp); err != nil {
			return fail("copying the Linux kran binary", err)
		}
		st, err := checkSyncBin(ctx, dk, name, tmp, sum)
		if err != nil {
			return fail("checking the Linux kran binary copied into the sync helper (the check could not run)", err)
		}
		if st != syncBinWhole {
			return fail("installing the Linux kran binary", fmt.Errorf("the copy is not whole (its SHA-256 differs from %s); it is copied again at the next start", sum[:16]))
		}
	}
	for _, step := range [][]string{{"chown", "0:0", tmp}, {"chmod", "0755", tmp}, {"mv", "-f", tmp, bin}} {
		if _, err := dk.run(ctx, nil, append([]string{"exec", "--user", "0", name}, step...)...); err != nil {
			return fail("installing the Linux kran binary", err)
		}
	}
	return nil
}

// linuxBinaryHash hashes the Linux kran binary (runnerBinary), once per
// version of the file (it is tens of MB; every container sync needs its
// name).
func (m *manager) linuxBinaryHash() (string, error) {
	p := m.runnerBinary()
	if p == "" {
		return "", errors.New("no Linux kran binary")
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	m.binMu.Lock()
	defer m.binMu.Unlock()
	if m.binKey.path == p && m.binKey.size == fi.Size() && m.binKey.mtime.Equal(fi.ModTime()) {
		return m.binSum, nil
	}
	sum, err := fileHash(p)
	if err != nil {
		return "", err
	}
	m.binKey.path, m.binKey.size, m.binKey.mtime, m.binSum = p, fi.Size(), fi.ModTime(), sum
	return sum, nil
}

func fileHash(p string) (string, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	return hashString(string(b)), nil
}

// volumeApply runs one apply request against a slot in the volume.
func (m *manager) volumeApply(ctx context.Context, req applyReq, open blobOpener) (applyNeed, error) {
	return m.volumeRun(ctx, req, open, nil)
}

// volumeSync runs op sync: one scan of the slot in the volume, then a
// commit in the same helper run when proceed approves the need list (the
// blob store holds everything). The caller holds blobs.trimMu (shared).
func (m *manager) volumeSync(ctx context.Context, slot string, mf *proto.Manifest, q quickCheck, proceed func(applyNeed) bool) (applyNeed, bool, error) {
	committed := false
	need, err := m.volumeRun(ctx, applyReq{Op: "sync", Slot: slot, Manifest: mf, Stale: q.staleList(), HashAll: q.hashAll}, m.openBlob, func(n applyNeed) bool {
		committed = proceed(n)
		return committed
	})
	if err != nil {
		return need, false, err
	}
	return need, committed, nil
}

// volumeRun runs one helper process for req. The manifest goes in the
// compact encoding; a helper that answers nothing (its container was
// gone) is retried once after the helper is checked and restarted.
func (m *manager) volumeRun(ctx context.Context, req applyReq, open blobOpener, proceed func(applyNeed) bool) (applyNeed, error) {
	req.Compact = req.Manifest != nil && proto.SortedByPath(req.Manifest.Entries)
	for attempt := 0; ; attempt++ {
		need, err := m.volumeExec(ctx, req, open, proceed)
		switch {
		case err == nil:
			return need, nil
		case attempt == 0 && errors.Is(err, errNoReply) && ctx.Err() == nil:
			m.logf("sync helper did not answer (%v); checking it and its binary, and retrying", err)
			if dk, _ := m.docker(); dk != nil {
				// Check the binary again too (syncBinIntact), not only that
				// the helper runs: a binary cut short dies at once.
				dk.mu.Lock()
				dk.syncAt, dk.syncBin = time.Time{}, ""
				dk.mu.Unlock()
			}
		case attempt == 0 && req.Compact && strings.Contains(err.Error(), "request without manifest"):
			req.Compact = false // a helper from an older kran: JSON it is
		default:
			return need, err
		}
	}
}

func (m *manager) volumeExec(ctx context.Context, req applyReq, open blobOpener, proceed func(applyNeed) bool) (applyNeed, error) {
	if err := m.ensureContainerReadyOpt(ctx, nil, false); err != nil {
		return applyNeed{}, err
	}
	dk, _ := m.docker()
	dk.mu.Lock()
	bin := dk.syncBin
	dk.mu.Unlock()
	args := []string{"exec", "--interactive"}
	if req.asRoot {
		// Only the repair of a slot's ownership (slotowner.go) needs the
		// rights to give entries of another user back.
		args = append(args, "--user", "0")
	}
	args = append(args, m.syncName(), bin, "internal", "apply", "--base", ctrSlots)
	cmd := exec.CommandContext(ctx, dk.cli, args...)
	cmd.Env = dk.cliEnv
	return m.runApplyCmd(ctx, cmd, req, open, proceed)
}

// runApplyCmd runs cmd, a process that speaks the apply protocol on its
// stdin and stdout, for req.
func (m *manager) runApplyCmd(ctx context.Context, cmd *exec.Cmd, req applyReq, open blobOpener, proceed func(applyNeed) bool) (applyNeed, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return applyNeed{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return applyNeed{}, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return applyNeed{}, fmt.Errorf("sync helper: %w", err)
	}
	need, _, derr := driveApply(ctx, stdin, stdout, req, open, proceed)
	stdin.Close()
	werr := cmd.Wait()
	if derr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			derr = fmt.Errorf("%w (%s)", derr, msg)
		}
		return need, derr
	}
	if werr != nil {
		return need, fmt.Errorf("sync helper: %v: %s", werr, strings.TrimSpace(stderr.String()))
	}
	return need, nil
}

// reservedMount reports container paths a workspace must not shadow.
func reservedMount(root string) bool {
	// docker reads --mount as CSV, later keys winning: ",src=/" would add one.
	if root == "/" || !path.IsAbs(root) || strings.ContainsAny(root, ",\"\n\r\x00") {
		return true
	}
	for _, p := range []string{"/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/sbin", "/sys", "/usr", "/kran", "/var/run", "/run"} {
		if root == p || strings.HasPrefix(root, p+"/") {
			return true
		}
	}
	return false
}

// containerSpec fills spec for the container runtime (SPEC §6.8).
func (m *manager) containerSpec(ctx context.Context, spec *superSpec, req *StartRequest, s *slot) error {
	if err := m.ensureContainerReady(ctx, req.OnPhase); err != nil {
		return err
	}
	dk, _ := m.docker()
	spec.RuntimeMem = dk.info.MemTotal
	m.containerCPUs(spec, req, dk)
	// On a Mac: the job's containers, and what they create, under the
	// pool's parent, whose CPUs are the pool's (poolparent.go).
	if parent := m.poolParent(dk); parent != "" {
		if spec.CPUAskCap {
			m.widenPoolParent(ctx, dk)
		} else if cpus := poolCPUsOf(spec, dk); cpus != "" && m.ensurePoolParent(ctx, dk, parent, cpus) {
			spec.CgroupParent = parent
		}
	}
	root := path.Clean(req.Spec.Workspace.Root)
	if reservedMount(root) {
		return fmt.Errorf("%w: workspace %s cannot be mounted at the same path in a container", ErrRuntimeUnavailable, root)
	}
	cwd := path.Clean(req.Spec.Cwd)
	if cwd != root && !strings.HasPrefix(cwd, root+"/") {
		cwd = path.Join(root, req.Spec.Workspace.Rel)
	}
	var slotMount string
	if s.loc == locVolume {
		slotMount = fmt.Sprintf("type=volume,src=%s,dst=%s,volume-subpath=%s", m.volume("slots"), root, m.pool.ref(s).Path)
	} else {
		slotMount = fmt.Sprintf("type=bind,src=%s,dst=%s", m.pool.hostPath(s), root)
	}

	// Toolchains come from mise: the origin's versions unless the
	// workspace pins its own, each installed on first use into the shared
	// tools volume (SPEC §6.8).
	oe := req.Spec.OriginEnv
	if oe == nil {
		oe = &proto.OriginEnv{}
	}
	tools := containerToolchains(oe.Toolchains, req.Spec.Req.Toolchains)
	wrap := func(argv []string) []string {
		if len(tools.eager) == 0 {
			return argv
		}
		return append(append(append([]string{"mise", "exec"}, tools.eager...), "--"), argv...)
	}
	home, homeMount := ctrHomeFor(root, oe.Home, apiVersionAtLeast(dk.ver.APIVersion, 1, 45))
	// A job the node gives a home of its own (runtime.container.fresh_home_for,
	// SPEC §6.8): an empty volume of its own instead of the shared home.
	fresh := freshHomeFor(m.opts.FreshHomeFor, req.Spec)
	if fresh {
		home, homeMount = ctrFreshHomeFor(root, oe.Home), false
	}
	user := ctrUser(oe, m.hostEnv().user)
	initTools, initShims := tools.initEnv()
	// A job of the --needs rootless-engine class (rootless.go, SPEC
	// §6.15) gets its own container options and image, and never the
	// Docker socket; every other job's arguments are as before.
	class := req.Spec.Req.Has(proto.NeedRootlessEngine)
	noDocker := req.Spec.Req.NoDocker || class
	image, security, initArgs := m.imageTag(), []string{"--security-opt", "no-new-privileges"}, []string{"--init"}
	if class {
		if !m.opts.RootlessEngine {
			return fmt.Errorf("%w: %s does not offer --needs rootless-engine (its owner has not opted in: no accept-rootless-engine beside its config.toml)", ErrRuntimeUnavailable, m.opts.NodeName)
		}
		profile, err := m.rootlessProfilePath()
		if err != nil {
			return fmt.Errorf("%w: --needs rootless-engine: %v", ErrRuntimeUnavailable, err)
		}
		if err := m.ensureRootlessImage(ctx, dk); err != nil {
			return err
		}
		// No Docker init: it would stay root for the job's life, and uid 0
		// is the node's root to /proc/sys here. kran-init is pid 1 and
		// gives that place to tini as the job's user (runner-init.sh).
		image, security, initArgs = m.rootlessTag(), rootlessSecurityArgs(profile), nil
	}
	dk.mu.Lock()
	sockGID := dk.sockGID
	dk.mu.Unlock()
	var groups []string
	if !noDocker && sockGID > 0 {
		groups = append(groups, strconv.Itoa(sockGID))
	}

	spec.Tmpfs = ctrTmpfsSize(startLimits(*req).Mem, req.Spec.Req.Tmpfs)
	if spec.MemMax > 0 && spec.Tmpfs > spec.MemMax {
		m.logf("job %s: --tmpfs %s is more than the job's %s memory cap: its pages count in the cap, so the job is ended before the tmpfs is full", req.Spec.ID, fmtGiB(spec.Tmpfs), fmtGiB(spec.MemMax))
	}
	fixed := map[string]string{
		"HOME": home, "USER": user, "LOGNAME": user, "SHELL": "/bin/bash", "PATH": ctrPathFor(home, fresh), "TMPDIR": ctrTmp,
		"GOCACHE": ctrCache + "/go-build", "GOMODCACHE": ctrCache + "/gomod",
		"npm_config_cache": ctrCache + "/npm", "npm_config_store_dir": ctrCache + "/pnpm-store",
		"UV_CACHE_DIR": ctrCache + "/uv", "PIP_CACHE_DIR": ctrCache + "/pip", "CARGO_HOME": ctrCache + "/cargo",
		"MISE_DATA_DIR": ctrTools + "/mise", "MISE_CACHE_DIR": ctrCache + "/mise", "MISE_STATE_DIR": ctrCache + "/mise-state", "MISE_YES": "1",
		"MISE_GLOBAL_CONFIG_FILE": ctrMiseConf, "MISE_TRUSTED_CONFIG_PATHS": root,
		"KRAN_JOB_ID": req.Spec.ID, "KRAN_NODE": m.opts.NodeName, "KRAN_ORIGIN": req.Origin, "KRAN_ORIGIN_ROOT": root,
		"KRAN_CPUS_ASK": cpusAskEnv(spec.CPUs),
		// Read by kran-init, which unsets them before the job starts.
		"KRAN_INIT_UID": strconv.Itoa(os.Getuid()), "KRAN_INIT_GID": strconv.Itoa(os.Getgid()),
		"KRAN_INIT_GROUPS": strings.Join(groups, ","), "KRAN_INIT_USER": user, "KRAN_INIT_GROUP": nodeGroupName(),
		"KRAN_INIT_TOOLS": initTools, "KRAN_INIT_SHIMS": initShims, "KRAN_INIT_TZ": oe.TZ,
	}
	network, told := jobNetwork(req.Spec.Labels)
	if told != "" {
		fixed["KRAN_NETWORK"] = told
	}
	if spec.Tmpfs > 0 {
		fixed["KRAN_TMPFS"] = ctrTmpfs
	}
	if class {
		// kran-init writes the user's subordinate ids and the engine's
		// configuration (storage on the job's /tmp).
		fixed["KRAN_INIT_ROOTLESS"] = strconv.Itoa(rootlessSubIDs(os.Getuid()))
	}
	if !noDocker {
		fixed["KRAN_INIT_DOCKER_MAP"] = encodeDockerMaps(m.dockerMaps(ctx, dk, s, root, home, homeMount))
		// The proxy gives what the job creates the job's own score.
		if score, ok := ctrOOMScore(spec, dk.info.rootless()); ok {
			fixed["KRAN_INIT_OOM_SCORE"] = strconv.Itoa(score)
		}
		// ... and the job's CPU pool, where it has a cpuset (SPEC §6.8),
		// and the pool's parent cgroup (poolparent.go).
		if spec.CPUSet != "" {
			fixed["KRAN_INIT_CPUSET"] = spec.CPUSet
		}
		if spec.CgroupParent != "" {
			fixed["KRAN_INIT_CGROUP_PARENT"] = spec.CgroupParent
		}
	}
	if m.opts.FsyncOff && class {
		// The filter sets no_new_privs on the job's process, which would
		// stop newuidmap: the class keeps fsync on (SPEC §6.15).
		fixed["KRAN_INIT_NOFSYNC_OFF_REASON"] = "a --needs rootless-engine job keeps it on (the filter would set no_new_privs, which stops newuidmap)"
	} else if m.opts.FsyncOff {
		if err := m.markFsyncOff(ctx, s); err != nil {
			// Without a durable mark a crash could leave a torn slot
			// unnoticed: this job keeps fsync on and says so.
			m.logf("job %s: fsync stays on: the slot's fsync-off mark could not be written: %v", req.Spec.ID, err)
			fixed["KRAN_INIT_NOFSYNC_OFF_REASON"] = "the slot's mark could not be written"
		} else {
			fixed["KRAN_INIT_NOFSYNC"] = fsyncRulesFor(root, home, fresh)
			if m.tun.nofsyncTrace != "" {
				fixed["KRAN_INIT_NOFSYNC_TRACE"] = m.tun.nofsyncTrace
			}
		}
	}
	if req.Spec.TTY != nil && req.Spec.Env["TERM"] == "" {
		fixed["TERM"] = "xterm-256color"
	}
	if fresh {
		for k, v := range freshHomeEnv(req.Spec.Env) {
			fixed[k] = v
		}
	}
	// User variables travel by name through the docker CLI's environment
	// (`-e NAME`), so their values never show up in a process listing.
	cliEnv := append([]string(nil), dk.cliEnv...)
	cliKeys := map[string]bool{}
	for _, kv := range cliEnv {
		k, _, _ := strings.Cut(kv, "=")
		cliKeys[k] = true
	}
	var envArgs []string
	userKeys := make([]string, 0, len(req.Spec.Env))
	for k := range req.Spec.Env {
		userKeys = append(userKeys, k)
	}
	sort.Strings(userKeys)
	for _, k := range userKeys {
		v := req.Spec.Env[k]
		if k == "" || strings.ContainsAny(k, "=\x00") || hostSpecificEnv(k) || ctrDropEnv(k, v) {
			continue
		}
		if _, ok := fixed[k]; ok {
			continue
		}
		if cliKeys[k] || strings.HasPrefix(k, "DOCKER_") {
			envArgs = append(envArgs, "-e", k+"="+v)
			continue
		}
		cliEnv = append(cliEnv, k+"="+v)
		envArgs = append(envArgs, "-e", k)
	}
	fixedKeys := make([]string, 0, len(fixed))
	for k := range fixed {
		fixedKeys = append(fixedKeys, k)
	}
	sort.Strings(fixedKeys)
	for _, k := range fixedKeys {
		envArgs = append(envArgs, "-e", k+"="+fixed[k])
	}

	common := func(name string) []string {
		// kran-init starts as root with only the capabilities it needs to
		// write the user entry and drop to the job's uid (KILL: tini
		// forwards signals to it); the job never gains privileges (the
		// rootless-engine class: only what newuidmap and newgidmap carry
		// as file capabilities, within that set; rootless.go).
		a := []string{"run", "--name", name, "--label", "kran.job=" + req.Spec.ID, "--label", "kran.ns=" + m.ns}
		a = append(a, initArgs...)
		a = append(a, "--network", network,
			"--user", "0:0", "--entrypoint", ctrInit)
		a = append(a, ctrCapArgs...)
		a = append(a, security...)
		a = append(a, "--shm-size", strconv.FormatInt(ctrShmSize(spec.MemMax), 10),
			// /tmp lives on the Docker host's disk, where nested
			// containers can bind it (dockerproxy.go); anonymous, so
			// removing the container (--volumes) removes it too. The
			// labels let the reaper find one a crash left behind.
			"--mount", "type=volume,dst="+ctrTmp+",volume-label=kran.ns="+m.ns+",volume-label=kran.tmp=1",
			"-e", "KRAN_INIT_CONTAINER="+name,
			"--mount", "type=volume,src="+m.volume("cache")+",dst="+ctrCache,
			"--mount", "type=volume,src="+m.volume("tools")+",dst="+ctrTools,
		)
		if homeMount {
			// nocopy: Docker would otherwise hand the home directory to
			// root when it creates the workdir's mount points in it.
			a = append(a, "--mount", "type=volume,src="+m.volume("cache")+",dst="+home+",volume-subpath=home,volume-nocopy=true")
		}
		if fresh {
			// kran-init gives the home and the folders Docker made in it
			// to the job's user (CAP_CHOWN), before it drops to that user.
			a = append(a, "--mount", freshHomeMount(home, m.ns), "--cap-add", "CHOWN")
		}
		a = append(a, "--mount", slotMount)
		if spec.Tmpfs > 0 {
			a = append(a, "--tmpfs", ctrTmpfsArg(spec.Tmpfs))
		}
		// The Docker socket lets testcontainers and docker compose work in
		// jobs; it is root-equivalent on rootful Docker (SPEC §9), so a
		// project can opt out. kran-init puts the bind-mount proxy in
		// front of it (dockerproxy.go).
		if !noDocker {
			a = append(a, "-v", dk.hostSocket()+":"+ctrDockerHost)
		}
		a = append(a, ctrLimitArgs(spec, dk.info.rootless())...)
		if spec.CgroupParent != "" {
			a = append(a, "--cgroup-parent", spec.CgroupParent)
		}
		return append(a, envArgs...)
	}
	name := m.ns + "-job-" + req.Spec.ID
	run := common(name)
	if req.Spec.TTY != nil {
		run = append(run, "--interactive", "--tty")
	} else if req.Spec.Stdin {
		run = append(run, "--interactive")
	}
	argv := containerArgv(req.Spec.Argv)
	run = append(run, "--workdir", cwd, image)
	jobArgv := argv
	st := m.setupFor(req, s, hostRootOf(m, s))
	if script := m.goPreflightFor(req, s, hostRootOf(m, s), root, st); script != "" {
		jobArgv = workspace.GoPreflightArgv(argv, script)
	}
	run = append(run, wrap(jobArgv)...)

	step := &dockerStep{CLI: dk.cli, Env: cliEnv, Name: name, RunArgs: run, API: dk.sock}
	if class {
		// What kran execs into the job's container (the tmpfs watch) runs
		// as the job's user: no root process in the class's container.
		step.ExecUser = strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	}
	if st != nil {
		step.SetupName = name + "-setup"
		sa := common(step.SetupName)
		if m.opts.FsyncOff {
			sa = append(sa, "-e", "KRAN_INIT_NOFSYNC_QUIET=1") // the job's own start says it
		}
		sa = append(sa, "--workdir", root, image)
		sa = append(sa, wrap([]string{"/bin/sh", "-c", st.Run})...)
		step.SetupArgs = sa
		spec.Setup = st
	}
	spec.Docker = step
	spec.Argv = argv
	return nil
}

func hostRootOf(m *manager, s *slot) string {
	if s.loc == locHost {
		return m.pool.hostPath(s)
	}
	return ""
}

// containerArgv maps a macOS origin's shell to one the runner image has.
func containerArgv(argv []string) []string {
	out := append([]string(nil), argv...)
	if len(out) > 0 && path.IsAbs(out[0]) && shellNames[path.Base(out[0])] {
		switch path.Base(out[0]) {
		case "zsh":
			out[0] = "/usr/bin/zsh"
		case "bash":
			out[0] = "/bin/bash"
		default:
			out[0] = "/bin/sh"
		}
	}
	return out
}

// volumeDir is where a volume's data lives on the Docker host (cached; a
// volume keeps its place until it is removed, and prepareVolumes then
// forgets them).
func (m *manager) volumeDir(ctx context.Context, dk *dockerEnv, name string) string {
	dk.mu.Lock()
	dir, ok := dk.volDirs[name]
	dk.mu.Unlock()
	if ok {
		return dir
	}
	var v struct{ Mountpoint string }
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := dk.api.get(ctx, "/volumes/"+name, &v); err != nil || !cleanAbs(v.Mountpoint) {
		return ""
	}
	dk.mu.Lock()
	if dk.volDirs == nil {
		dk.volDirs = map[string]string{}
	}
	dk.volDirs[name] = v.Mountpoint
	dk.mu.Unlock()
	return v.Mountpoint
}

// dockerMaps tells the job's Docker proxy where its mounts live on the
// Docker host: the workspace (the slot), the home directory and the
// caches. A mount whose place is unknown is left out (its bind mounts
// then behave as without the proxy).
func (m *manager) dockerMaps(ctx context.Context, dk *dockerEnv, s *slot, root, home string, homeMount bool) []dockerMap {
	var maps []dockerMap
	add := func(ctr, host string) {
		if host != "" && cleanAbs(host) {
			maps = append(maps, dockerMap{Ctr: ctr, Host: host})
		}
	}
	cache, tools := m.volumeDir(ctx, dk, m.volume("cache")), m.volumeDir(ctx, dk, m.volume("tools"))
	if s.loc == locVolume {
		if d := m.volumeDir(ctx, dk, m.volume("slots")); d != "" {
			add(root, d+"/"+m.pool.ref(s).Path)
		}
	} else {
		add(root, m.pool.hostPath(s))
	}
	if homeMount && cache != "" {
		add(home, cache+"/home")
	}
	if cache != "" {
		add(ctrCache, cache)
	}
	if tools != "" {
		add(ctrTools, tools)
	}
	return maps
}

// Kill order in a full Linux VM or host (SPEC §6.8). The kernel's OOM
// killer ends the process with the highest badness: its resident memory
// (plus swap and page tables) plus oom_score_adj thousandths of the
// memory it may use (RAM + swap of the VM or host). Everything that is
// not kran's sits at 0 (Docker's default; dockerd -500, containerd -999),
// so a positive score puts kran's job containers first, and a larger one
// puts a job without --mem before one that asked for its memory (the land
// gate's sides do). In a 39.1 GiB VM, 900 adds 35.2 GiB (a job without
// --mem goes before any other process but a much larger one) and 500 adds
// 19.6 GiB (a job with --mem goes before any non-kran process up to
// 19.6 GiB larger than itself, a 6 GiB Postgres or Qdrant easily, and
// after a job without --mem unless it is 15.6 GiB larger than that one).
// Where memory is lent (SPEC §6.3), a job that runs on lent memory (a
// borrower) gets 1000, the most there is: it goes before every other
// process, of any size, so the kernel never ends a job it borrowed from
// while it lives unless a lender alone fills nearly the whole memory. A
// job that may lend memory gets 100: after every other kran job, still
// before the owner's own containers (0).
// kran's helpers (sync helper, cache trim) stay at 0: they are small, so
// they come after every job, and a negative score would rank them above
// the machine's own containers and fail on rootless Docker. Raising a
// score needs no privilege, lowering one does: on rootless Docker a
// container starts at the daemon's own score (200 on a node measured
// 2026-12-01, where `--oom-score-adj 1000` read back 1000), so kran sets
// only the borrower's 1000 there, a raise, and leaves every other job at
// the inherited score: a borrower still goes before every other job, and
// 100, 50 or 500 might sit below the daemon's and be refused. The score
// is set only here, when kran creates its own job container: never with
// `docker update`, never through /proc, never on a container kran finds.
const (
	ctrOOMScoreBorrower = oomscore.Borrower // a job on lent memory (SPEC §6.3)
	ctrOOMScoreDefault  = 900               // a job without --mem: the node's default cap
	ctrOOMScoreExplicit = 500               // a job whose memory was asked for (--mem)
	ctrOOMScoreLender   = oomscore.Lender   // a job that may lend memory: after kran's other jobs, before the owner's
	ctrOOMScoreKept     = oomscore.Kept     // a firm or hold-class job where memory is lent: after the lenders
)

// ctrLimitArgs are a job container's resource arguments: open files, the
// memory cap, CPUs, priority and its place in the kernel's kill order.
// Never --oom-kill-disable: a job over its cap must die, not hang.
func ctrLimitArgs(spec *superSpec, rootless bool) []string {
	var a []string
	if !rootless {
		// Docker's default soft limit of 1024 open files breaks file
		// watchers and big test runs; the hard limit stays Docker's.
		a = append(a, "--ulimit", "nofile=65536:524288")
	}
	if spec.MemMax > 0 {
		a = append(a, "--memory", strconv.FormatInt(spec.MemMax, 10), "--memory-swap", strconv.FormatInt(spec.MemMax, 10))
	}
	a = append(a, ctrCPUArgs(spec)...)
	if score, ok := ctrOOMScore(spec, rootless); ok {
		a = append(a, "--oom-score-adj", strconv.Itoa(score))
	}
	return a
}

// ctrCPUArgs are a job container's CPU arguments (cpupool.go, SPEC §6.8).
// "ask": capped at its ask, niced by a flat weight against the owner's own
// containers (1024), as before. Otherwise no cap at its ask: a weight in
// proportion to it, the CPUs every job container shares and a quota of
// the pool's size.
func ctrCPUArgs(spec *superSpec) []string {
	var a []string
	if spec.CPUAskCap {
		if spec.CPUs > 0 {
			a = append(a, "--cpus", strconv.FormatFloat(spec.CPUs, 'f', 2, 64))
		}
		if spec.Nice > 0 {
			a = append(a, "--cpu-shares", "256")
		}
		return a
	}
	if spec.CPUShares > 0 {
		a = append(a, "--cpu-shares", strconv.Itoa(spec.CPUShares))
	}
	if spec.CPUSet != "" {
		a = append(a, "--cpuset-cpus", spec.CPUSet)
	}
	if spec.CPUPoolMax > 0 {
		a = append(a, "--cpus", strconv.FormatFloat(spec.CPUPoolMax, 'f', 2, 64))
	}
	return a
}

// noKillScore reports a daemon on which kran cannot give a borrower's
// container its kill score (ctrOOMScore), so a borrower there is not first
// in the kernel's kill order (proto.Runtime.NoKillScore). None is left in
// this version: rootless Docker takes the borrower's raise too.
func noKillScore(info dockerInfo) bool {
	_, scored := ctrOOMScore(&superSpec{Borrower: true}, info.rootless())
	return !scored
}

// ctrOOMScore is a job container's oom_score_adj; on rootless Docker only a
// borrower's (a raise above the daemon's inherited score).
func ctrOOMScore(spec *superSpec, rootless bool) (int, bool) {
	if rootless {
		if spec.Borrower {
			return ctrOOMScoreBorrower, true
		}
		return 0, false
	}
	switch {
	case spec.Borrower:
		return ctrOOMScoreBorrower, true
	case spec.LendsMem:
		return ctrOOMScoreLender, true
	case spec.Kept && spec.NodeLendsMem:
		return ctrOOMScoreKept, true
	}
	if spec.MemMax > 0 && !spec.MemDefault {
		return ctrOOMScoreExplicit, true
	}
	return ctrOOMScoreDefault, true
}

// syncHelperArgs starts the long-lived sync helper (macOS volume layout).
// No --oom-score-adj: it stays at Docker's 0 (see ctrOOMScoreDefault).
func (m *manager) syncHelperArgs(name string) []string {
	return []string{"run", "--detach", "--name", name, "--label", "kran.ns=" + m.ns, "--label", "kran.role=sync",
		"--restart", "unless-stopped", "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"--network", "none",
		"--mount", "type=volume,src=" + m.volume("slots") + ",dst=" + ctrSlots,
		"--entrypoint", "/bin/sh", m.imageTag(), "-c", "trap 'exit 0' TERM INT; while :; do sleep 3600 & wait $!; done"}
}
