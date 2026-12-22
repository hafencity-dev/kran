package execenv

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
)

// Runner image lifecycle: one build at a time, kept building when a job
// that waits for it gives up (the next job finds it ready). A node that
// ran container jobs before (a runner image of another kran version is
// there: the first start after an upgrade) builds it when the daemon
// starts, and its container runtime is not available until the build is
// done, so no job pays for it (devmac, 15.11.2026: the first container job
// after the upgrade ended with infra_error "still being prepared"). A node
// that never ran one builds it lazily on the first container job, as
// before, so a node without container jobs pays nothing. Images of other
// kran versions are removed by the reaper.

// imageBuildTimeout bounds one build (a slow network pulling the base
// image and mise); it is not tied to the job that started the build.
const imageBuildTimeout = 15 * time.Minute

// imagePruneEvery spaces out the reaper's image listing.
const imagePruneEvery = time.Hour

// firstUseMessage is the setup phase shown while the image builds.
const firstUseMessage = "preparing the Linux runtime (first use, some minutes)"

type runnerImage struct {
	mu         sync.Mutex
	ready      bool          // the current tag exists with the current Dockerfile
	building   chan struct{} // closed when the running build ends; nil when idle
	err        error         // result of the last build
	lastPruned time.Time
	started    time.Time // when the running (or last) build started
	failed     time.Time // when the last build failed
	// usedBefore: this namespace had a runner image when the daemon first
	// looked (nil: not asked yet). Asked once: the reaper removes the old
	// images later.
	usedBefore *bool
	// noCacheAt: when a build was last retried without the build cache
	// (at most once per prepareBackoff).
	noCacheAt time.Time
	useMu     sync.Mutex // serializes writes of the image-use record
	guard     imageGuard // one room-making before a build at a time (imageroom.go)
	// trimSkipSaid: the skipped cache trim before a build was logged.
	trimSkipSaid atomic.Bool
}

// prepareBackoff spaces out the builds that start without a job after one
// failed (a job still starts one at once).
const prepareBackoff = 5 * time.Minute

// preparingPrefix starts the container runtime's reason while it is not
// available because its image is being built ahead of the first job.
const preparingPrefix = "preparing the Linux runtime for this kran version"

// prepare starts building the runner image without a job when this node
// ran container jobs before and the image of this version is missing. It
// returns why the runtime is not available yet ("" when it is, or when
// this node builds lazily).
func (m *manager) prepare(ctx context.Context, dk *dockerEnv) string {
	if !m.tun.prepare || dk == nil || m.imageBuilt(ctx, dk) {
		return ""
	}
	m.img.mu.Lock()
	asked := m.img.usedBefore != nil
	m.img.mu.Unlock()
	if !asked {
		used := m.runnerImagesThere(ctx, dk)
		m.img.mu.Lock()
		m.img.usedBefore = &used
		m.img.mu.Unlock()
	}
	m.img.mu.Lock()
	used, building := *m.img.usedBefore, m.img.building != nil
	m.img.mu.Unlock()
	if !used {
		return ""
	}
	if !building {
		// Room first: an image that would push the disk under its floor
		// is not built (imageroom.go).
		if err := m.makeRoomForImage(ctx, dk); err != nil {
			return err.Error()
		}
	}
	m.img.mu.Lock()
	defer m.img.mu.Unlock()
	if m.img.building == nil {
		if m.img.err != nil && m.now().Sub(m.img.failed) < prepareBackoff {
			return m.prepareFailedLocked()
		}
		done := make(chan struct{})
		m.img.building, m.img.started = done, m.now()
		m.logf("container runtime: building the runner image of this kran version before the first job")
		go m.buildImage(dk, done)
	}
	return fmt.Sprintf("%s (since %s); container jobs run elsewhere or wait for it", preparingPrefix, m.img.started.Local().Format("15:04:05"))
}

func (m *manager) prepareFailedLocked() string {
	return fmt.Sprintf("%s failed (%v); tried again at %s", preparingPrefix, m.img.err, m.img.failed.Add(prepareBackoff).Local().Format("15:04:05"))
}

// runnerImagesThere: Docker holds a runner image of this namespace (of any
// kran version).
func (m *manager) runnerImagesThere(ctx context.Context, dk *dockerEnv) bool {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := dk.run(ctx, nil, "image", "ls", "--filter", "label=kran.ns="+m.ns, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), m.ns+"-runner:") {
			return true
		}
	}
	return false
}

// runnerInit is the job containers' entrypoint, built into the image as
// /usr/local/lib/kran/init (SPEC §6.8).
//
//go:embed runner-init.sh
var runnerInit string

// dockerfileLabel identifies what the image was built from: the
// Dockerfile, kran-init and the kran binary in it.
func (m *manager) dockerfileLabel() string {
	sum, err := m.linuxBinaryHash()
	if err != nil {
		sum = "none"
	}
	return hashString(m.dockerfile() + "\x00" + runnerInit + "\x00" + sum)[:16]
}

// runnerBinary is the Linux kran binary for the image: the one `kran link`
// placed for the Docker VM (macOS), else this binary itself (Linux).
func (m *manager) runnerBinary() string {
	if m.opts.LinuxBinary != "" || runtime.GOOS != "linux" {
		return m.opts.LinuxBinary
	}
	return m.opts.Self
}

// noBinary stands in for a missing kran binary in the image: kran-init
// then gives jobs Docker's socket directly, and no cache trim runs.
const noBinary = "#!/bin/sh\necho 'kran: this runner image has no kran binary' >&2\nexit 1\n"

// buildContext is the image's build context: the Dockerfile, kran-init
// and the kran binary (kranBin; "" for noBinary).
func buildContext(dockerfile, kranBin string) ([]byte, error) {
	kran := []byte(noBinary)
	if kranBin != "" {
		b, err := os.ReadFile(kranBin)
		if err != nil {
			return nil, err
		}
		kran = b
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for _, f := range []struct {
		name, body string
		mode       int64
	}{{"Dockerfile", dockerfile, 0o644}, {"kran-init", runnerInit, 0o755}, {"kran", string(kran), 0o755}} {
		hdr := &tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.body)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if _, err := io.WriteString(tw, f.body); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// imageExists asks Docker whether the current tag was built from the
// current Dockerfile.
func (m *manager) imageExists(ctx context.Context, dk *dockerEnv) bool {
	out, err := dk.run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "kran.dockerfile"}}`, m.imageTag())
	return err == nil && strings.TrimSpace(string(out)) == m.dockerfileLabel()
}

// imageBuilt reports (and remembers) whether the runner image is ready.
func (m *manager) imageBuilt(ctx context.Context, dk *dockerEnv) bool {
	m.img.mu.Lock()
	ready := m.img.ready
	m.img.mu.Unlock()
	if ready || dk == nil {
		return ready
	}
	if !m.imageExists(ctx, dk) {
		return false
	}
	m.img.mu.Lock()
	m.img.ready = true
	m.img.mu.Unlock()
	return true
}

// ensureImage returns once the runner image exists, building it if needed.
// The build runs detached from ctx: a job that stops waiting (its origin
// timed out and ran it locally) does not throw away a half-done build.
func (m *manager) ensureImage(ctx context.Context, dk *dockerEnv, onPhase func(proto.Phase)) error {
	if m.imageBuilt(ctx, dk) {
		return nil
	}
	m.img.mu.Lock()
	done := m.img.building
	if done == nil {
		done = make(chan struct{})
		m.img.building, m.img.started = done, m.now()
		go m.buildImage(dk, done)
	}
	m.img.mu.Unlock()
	if onPhase != nil {
		onPhase(proto.Phase{State: proto.JobSetup, Message: firstUseMessage})
	}
	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("%w: the Linux runtime on %s is still being prepared (first use); the next job will use it", ErrRuntimeUnavailable, m.opts.NodeName)
	}
	m.img.mu.Lock()
	defer m.img.mu.Unlock()
	if m.img.ready {
		return nil
	}
	return m.img.err
}

func (m *manager) buildImage(dk *dockerEnv, done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), imageBuildTimeout)
	defer cancel()
	err := m.buildImageLocked(ctx, dk)
	m.img.mu.Lock()
	m.img.err = err
	m.img.ready = err == nil
	m.img.building = nil
	failedWhy := ""
	if err != nil {
		m.img.failed = m.now()
		failedWhy = m.prepareFailedLocked()
	}
	m.img.mu.Unlock()
	close(done)
	m.rtMu.Lock()
	for i := range m.runtimes {
		rt := &m.runtimes[i]
		if rt.Kind != proto.RuntimeContainer {
			continue
		}
		preparing := !rt.Available && strings.HasPrefix(rt.Reason, preparingPrefix)
		switch {
		case err == nil:
			rt.FirstUse = false
			if preparing { // available now, without waiting for the next probe
				rt.Available, rt.Reason = true, ""
			}
		case preparing:
			rt.Reason = failedWhy
		}
	}
	m.rtMu.Unlock()
	if err != nil {
		m.logf("container runtime: %v", err)
	}
}

// buildImageLocked builds under a lock file so that two daemons (or a
// daemon and the tests) sharing one Docker never build the same tag twice.
func (m *manager) buildImageLocked(ctx context.Context, dk *dockerEnv) error {
	tag := m.imageTag()
	if m.imageExists(ctx, dk) {
		return nil
	}
	lock, err := os.OpenFile(filepath.Join(m.l.state, "runner-image.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("image lock: %w", err)
	}
	defer lock.Close()
	if err := flockCtx(ctx, lock); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if m.imageExists(ctx, dk) {
		return nil
	}
	// Never push the node under its disk floor with an image (SPEC 6.8).
	if err := m.checkImageRoom(ctx, dk); err != nil {
		return err
	}
	m.logf("building %s (first container job on this node)", tag)
	start := time.Now()
	bin := m.runnerBinary()
	if bin != "" && checkFile(bin) != nil {
		bin = ""
	}
	bctx, err := buildContext(m.dockerfile(), bin)
	if err != nil {
		return fmt.Errorf("runner image build context: %w", err)
	}
	args := func(extra ...string) []string {
		a := append([]string{"build", "--quiet"}, extra...)
		return append(a, "--tag", tag, "--label", "kran.dockerfile="+m.dockerfileLabel(), "--label", "kran.ns="+m.ns, "-")
	}
	out, err := dk.runBuild(ctx, bctx, args()...)
	if err != nil && ctx.Err() == nil && cacheSuspect(out) {
		err = m.rebuildWithoutCache(ctx, dk, bctx, tag, buildFailure(err, out), args("--no-cache"))
	} else if err != nil {
		err = fmt.Errorf("%w: building the runner image failed: %s", ErrRuntimeUnavailable, buildFailure(err, out))
	}
	if err != nil {
		return err
	}
	m.noteImageUse(tag, nil)
	m.recordImageSize(ctx, dk, tag)
	m.logf("built %s in %s", tag, time.Since(start).Round(time.Second))
	return nil
}

// rebuildWithoutCache builds once more with --no-cache after a build that
// failed on cached layers (SPEC §6.8), at most once per prepareBackoff: a
// job starts a build at once, and each of them would otherwise download
// the whole image again. first is why the cached build failed.
func (m *manager) rebuildWithoutCache(ctx context.Context, dk *dockerEnv, bctx []byte, tag, first string, args []string) error {
	m.img.mu.Lock()
	last := m.img.noCacheAt
	due := last.IsZero() || m.now().Sub(last) >= prepareBackoff
	if due {
		m.img.noCacheAt = m.now()
	}
	m.img.mu.Unlock()
	if !due {
		return fmt.Errorf("%w: building the runner image failed on cached layers (%s); it is built without the build cache again at %s",
			ErrRuntimeUnavailable, first, last.Add(prepareBackoff).Local().Format("15:04:05"))
	}
	m.logf("building %s failed on cached layers (%s); building it once more without the build cache (this needs the network: the base image if it is not here, the package mirrors and the tool downloads the image is made of)", tag, first)
	out, err := dk.runBuild(ctx, bctx, args...)
	if err != nil {
		return fmt.Errorf("%w: building the runner image failed on cached layers (%s) and also without the build cache (%s)",
			ErrRuntimeUnavailable, first, buildFailure(err, out))
	}
	return nil
}

// runBuild runs a docker build and returns what it printed (both streams,
// at most the last 256 KiB): a failed build's output says which steps
// came from the cache.
func (dk *dockerEnv) runBuild(ctx context.Context, stdin []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, dk.cli, args...)
	cmd.Env = dk.cliEnv
	cmd.Stdin = bytes.NewReader(stdin)
	var out tailBuffer
	out.max = 256 << 10
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// buildFailure is a failed build's reason as one bounded line: the last
// lines the engine printed (the error is at the end), else the exit error.
func buildFailure(err error, out string) string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > 2 {
		lines = lines[len(lines)-2:]
	}
	msg := strings.Join(lines, "; ")
	if msg == "" {
		msg = err.Error()
	}
	const max = 240
	if r := []rune(msg); len(r) > max {
		msg = "…" + string(r[len(r)-max:])
	}
	return msg
}

// cacheSuspect reports whether a failed build's output shows that the
// build cache may be what failed: the failure came at the first step that
// was not a cache hit, after at least one that was, and before that step
// ran a command of its own. A legacy builder fails
// so when a cached layer's parent image is gone ("unknown parent image
// ID"): every later build finds the same cache and fails the same way,
// and only a build without the cache gets past it. A step that ran before
// the failing one proves the cached chain could be built on: then the
// failure is the step's own (a download, a command), and building again
// without the cache would only repeat it.
//
// Two shapes of output are read, by their step markers only: a legacy
// builder's "Step n/m" blocks ("Using cache" for a hit, "Running in" for a
// step that ran), and, for any other builder, lines ending in "CACHED".
func cacheSuspect(out string) bool {
	lines := strings.Split(out, "\n")
	legacy := false
	hits, ran := 0, 0
	stepHit, stepRan := false, false
	closeStep := func() {
		if stepHit {
			hits++
		} else if stepRan {
			ran++
		}
		stepHit, stepRan = false, false
	}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		switch {
		case strings.HasPrefix(l, "Step ") && strings.Contains(l, "/") && strings.Contains(l, " : "):
			if legacy {
				closeStep()
			}
			legacy = true
		case legacy && l == "---> Using cache":
			stepHit = true
		case legacy && strings.HasPrefix(l, "---> Running in "):
			stepRan = true
		}
	}
	if legacy {
		// The last step is the failing one. When its own command ran (a
		// container started on the cached layers), the cache carried it:
		// the failure is the command's.
		return hits > 0 && ran == 0 && !stepHit && !stepRan
	}
	for _, l := range lines {
		if strings.HasSuffix(strings.TrimSpace(l), " CACHED") {
			return true
		}
	}
	return false
}

// keptOtherImages is how many runner images of other kran versions the
// reaper keeps next to the current one, the one this node used most
// recently: the version it ran before (the way back, SPEC §6.8). Older ones
// go, each by its exact id once no container uses it.
const keptOtherImages = 1

// pruneImages removes runner images of other kran versions in this
// namespace (left behind by upgrades), except the keptOtherImages this
// node used most recently. It removes nothing while this version's image is not
// built: a build may be reusing the layers of an image it would remove (a
// legacy builder then fails with "unknown parent image ID" at its first
// step that is not a cache hit), and the previous version's image is the
// way back. Images still used by a container are kept by Docker; the next
// pass tries again.
func (m *manager) pruneImages(ctx context.Context) error {
	dk, _ := m.docker()
	if dk == nil {
		return nil
	}
	m.img.mu.Lock()
	due := m.now().Sub(m.img.lastPruned) >= imagePruneEvery
	if due {
		m.img.lastPruned = m.now()
	}
	m.img.mu.Unlock()
	if !due {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := dk.run(ctx, nil, "image", "ls", "--filter", "label=kran.ns="+m.ns,
		"--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return fmt.Errorf("list runner images: %w", err)
	}
	m.pruneRootlessImages(ctx, dk, string(out))
	stale := staleRunnerImages(string(out), m.ns+"-runner", m.imageTag())
	m.img.mu.Lock()
	building := m.img.building != nil
	m.img.mu.Unlock()
	if building || !m.imageBuilt(ctx, dk) {
		if len(stale) > 0 {
			// Look again soon: the image is being built, or about to be.
			m.img.mu.Lock()
			m.img.lastPruned = m.now().Add(imageRetryAfter - imagePruneEvery)
			m.img.mu.Unlock()
		}
		return nil
	}
	// This version's image is in use; the records of images that are gone go.
	listed := map[string]bool{m.imageTag(): true}
	for _, ref := range stale {
		listed[ref] = true
	}
	m.noteImageUse(m.imageTag(), listed)
	stale = m.olderThanKept(stale)
	m.pruneStoppedContainers(ctx, dk)
	kept := false
	cur := m.imageID(ctx, dk, m.imageTag())
	for _, ref := range stale {
		// Another tag of the current image only goes as a tag: the
		// containers on it are the current ones.
		target := ref
		if id := m.imageID(ctx, dk, ref); id != "" && id != cur {
			if busy := m.releaseImage(ctx, dk, ref); busy != "" {
				m.logf("reaper: keeping %s while %s runs on it", ref, busy)
				kept = true
				continue
			}
			target = id // exact id: never another image that shares the tag name
		}
		_, err := dk.run(ctx, nil, "image", "rm", target)
		if err != nil && target != ref {
			// Several tags on the id (docker refuses without --force):
			// drop this tag only.
			_, err = dk.run(ctx, nil, "image", "rm", ref)
		}
		if err != nil {
			m.logf("reaper: keeping %s: %v", ref, err)
			kept = true
			continue
		}
		m.logf("reaper: removed old runner image %s", ref)
	}
	if kept {
		// A job of the old version still runs: try again soon.
		m.img.mu.Lock()
		m.img.lastPruned = m.now().Add(imageRetryAfter - imagePruneEvery)
		m.img.mu.Unlock()
	}
	// Rebuilds of the same tag (a new kran binary, a changed Dockerfile)
	// leave the old image dangling.
	if out, err := dk.run(ctx, nil, "image", "prune", "--force", "--filter", "label=kran.ns="+m.ns); err != nil {
		m.logf("reaper: pruning dangling runner images: %v", err)
	} else if r := pruneSummary(string(out)); r != "" {
		m.logf("reaper: removed dangling runner images: %s", r)
	}
	return nil
}

// olderThanKept returns the images of refs beyond the keptOtherImages
// this node used most recently, by kran's own record (imageUses): the
// engine's build times do not say that (a builder may stamp an image with
// its base image's time). An image the record does not know counts as the
// oldest.
func (m *manager) olderThanKept(refs []string) []string {
	if len(refs) <= keptOtherImages {
		return nil
	}
	uses := m.imageUses()
	sorted := append([]string(nil), refs...)
	sort.SliceStable(sorted, func(a, b int) bool {
		ua, ub := uses[sorted[a]], uses[sorted[b]]
		if !ua.Equal(ub) {
			return ua.After(ub)
		}
		return sorted[a] > sorted[b]
	})
	return sorted[keptOtherImages:]
}

// imageUsesFile records, per runner image tag, when this node's kran last
// built it, found it for a version about to run, or ran on it.
const imageUsesFile = "runner-images.json"

func (m *manager) imageUses() map[string]time.Time {
	uses := map[string]time.Time{}
	if b, err := os.ReadFile(filepath.Join(m.l.state, imageUsesFile)); err == nil {
		_ = json.Unmarshal(b, &uses)
	}
	return uses
}

// noteImageUse records that tag is in use now; keep, when set, drops the
// records of tags that are gone.
func (m *manager) noteImageUse(tag string, keep map[string]bool) {
	m.setImageUse(tag, m.now(), keep)
}

func (m *manager) setImageUse(tag string, at time.Time, keep map[string]bool) {
	m.img.useMu.Lock()
	defer m.img.useMu.Unlock()
	uses := m.imageUses()
	for t := range uses {
		if keep != nil && !keep[t] {
			delete(uses, t)
		}
	}
	uses[tag] = at.UTC()
	b, err := json.Marshal(uses)
	if err != nil {
		return
	}
	p := filepath.Join(m.l.state, imageUsesFile)
	tmp := p + fmt.Sprintf(".tmp.%d", os.Getpid())
	if os.WriteFile(tmp, b, 0o600) != nil || os.Rename(tmp, p) != nil {
		os.Remove(tmp)
	}
}

// imageID is the ID of image ref ("" when unknown).
func (m *manager) imageID(ctx context.Context, dk *dockerEnv, ref string) string {
	if dk.api == nil {
		return ""
	}
	var img struct{ Id string }
	if dk.api.get(ctx, "/images/"+url.PathEscape(ref)+"/json", &img) != nil {
		return ""
	}
	return img.Id
}

// imageRetryAfter: how soon the reaper tries again to remove an old
// runner image a job still used.
const imageRetryAfter = 5 * time.Minute

// releaseImage removes this namespace's containers that keep an old
// runner image (ref) alive without doing work: the sync helper of the old
// version (ensureSync starts a new one from the current image when a sync
// needs it; it never uses one of another image) and stopped containers.
// It returns what still runs on ref (a job of the old version), "" when
// nothing does.
func (m *manager) releaseImage(ctx context.Context, dk *dockerEnv, ref string) string {
	if dk.api == nil {
		return ""
	}
	cs, err := dk.api.containersWhere(ctx, map[string][]string{"ancestor": {ref}})
	if err != nil {
		return ""
	}
	for _, c := range cs {
		if c.Labels["kran.ns"] != m.ns {
			if _, job := c.Labels["kran.job"]; !job {
				continue // not ours: Docker keeps the image for it
			}
		}
		running := c.State == "running" || c.State == "restarting" || c.State == "paused"
		jobID, job := c.Labels["kran.job"]
		if job && (running || m.jobSupervised(jobID)) {
			// Its supervisor still owns it (and reads its exit status).
			return "job container " + strings.TrimPrefix(firstName(c.Names), "/")
		}
		if running && c.Labels["kran.role"] != "sync" && c.Labels["kran.role"] != "trim" {
			return "container " + strings.TrimPrefix(firstName(c.Names), "/")
		}
		if _, err := dk.run(ctx, nil, "rm", "--force", "--volumes", c.ID); err != nil {
			return "container " + strings.TrimPrefix(firstName(c.Names), "/")
		}
		m.logf("reaper: removed %s container %s of the old runner image %s", orDefault(c.Labels["kran.role"], "stopped"), strings.TrimPrefix(firstName(c.Names), "/"), ref)
		if c.Labels["kran.role"] == "sync" {
			dk.mu.Lock()
			dk.syncBin, dk.syncAt = "", time.Time{}
			dk.mu.Unlock()
		}
	}
	return ""
}

// jobSupervised: a supervisor of this state dir still owns job id (its
// status is not written yet and the supervisor lives).
func (m *manager) jobSupervised(id string) bool {
	if validJobID(id) != nil {
		return false
	}
	dir := m.l.job(id)
	if _, err := os.Stat(filepath.Join(dir, fileSpec)); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, fileStatus)); err == nil {
		return false
	}
	return supervisorAlive(dir)
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// pruneStoppedContainers removes stopped containers of this namespace that
// are not a job's (those are the supervisor's and reapContainers'
// business): a sync helper or trim left behind by a crash or a Docker
// restart. A running one is never touched.
func (m *manager) pruneStoppedContainers(ctx context.Context, dk *dockerEnv) {
	if dk.api == nil {
		return
	}
	cs, err := dk.api.containers(ctx, "kran.ns="+m.ns)
	if err != nil {
		return
	}
	var ids []string
	for _, c := range cs {
		if _, job := c.Labels["kran.job"]; job || c.Labels["kran.ns"] != m.ns {
			continue
		}
		switch c.State {
		case "exited", "created", "dead":
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	if _, err := dk.run(ctx, nil, append([]string{"rm", "--volumes"}, ids...)...); err != nil {
		m.logf("reaper: removing stopped containers: %v", err)
		return
	}
	m.logf("reaper: removed %d stopped kran containers", len(ids))
}

// pruneSummary sums up docker's prune output: images deleted and the
// space reclaimed ("" when nothing was deleted).
func pruneSummary(out string) string {
	n, space := 0, ""
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "deleted:") {
			n++
		}
		if v, ok := strings.CutPrefix(ln, "Total reclaimed space:"); ok {
			space = strings.TrimSpace(v)
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d layers or images, %s reclaimed", n, space)
}

// staleRunnerImages picks repo:tag lines of repo other than current.
func staleRunnerImages(list, repo, current string) []string {
	var out []string
	for _, ln := range strings.Split(list, "\n") {
		ref := strings.TrimSpace(ln)
		r, tag, ok := strings.Cut(ref, ":")
		if !ok || r != repo || tag == "" || tag == "<none>" || ref == current {
			continue
		}
		out = append(out, ref)
	}
	return out
}
