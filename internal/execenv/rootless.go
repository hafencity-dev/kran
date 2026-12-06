package execenv

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"github.com/hafencity-dev/kran/internal/proto"
	"github.com/hafencity-dev/kran/internal/version"
)

// The --needs rootless-engine class (SPEC §6.15): a job that may start a
// rootless container engine (podman) as its own user. Its container
// differs from every other job's in exactly these ways, and only on a
// node whose owner opted in (Options.RootlessEngine):
//
//   - a seccomp profile of its own (rootlessProfile): Docker's default,
//     embedded and pinned by sha256, with the system calls a user
//     namespace needs allowed (rootlessSyscalls), never "unconfined";
//   - no no-new-privileges, so that newuidmap/newgidmap (file
//     capabilities in the class's image, no setuid bit anywhere) can map
//     the job's subordinate ids;
//   - /dev/net/tun, for pasta, the engine's network;
//   - systempaths=unconfined, so that the engine can mount a procfs for
//     the pid namespace of a container it starts;
//   - no Docker init: kran-init hands pid 1 to tini as the job's user, and
//     kran's `docker exec` (the tmpfs watch) runs as the job's user, so no
//     process of the container is root after kran-init's drop (with
//     systempaths unconfined, uid 0 there is the node kernel's root);
//   - the class's image (runner-rootless.Dockerfile) and no Docker socket.
//
// The capabilities stay SETUID, SETGID and KILL; never SYS_ADMIN, never
// --privileged, never an ambient capability.

// seccompDefault is Docker's default seccomp profile (moby/profiles
// seccomp/v0.1.0, the one Docker 29.2.1 builds in).
//
//go:embed seccomp-default.json
var seccompDefault []byte

// seccompDefaultSHA256 pins seccompDefault: a profile that does not hash
// to it is never used, and the class is not offered (rootlessProfile).
const seccompDefaultSHA256 = "01536f1d1df938ae611eba20d6349e0de7a99b6ecdee1549427a0b01b8301e28"

// rootlessSyscalls are the calls the class's profile allows on top of
// Docker's default, each without an argument filter. Docker allows them
// only to a container with CAP_SYS_ADMIN (chroot: CAP_SYS_CHROOT; clone:
// without namespace flags; clone3: not at all). The kernel still checks
// each against the caller's capabilities in the user namespace that owns
// what it changes, so in the container's own namespaces (where the job
// has no capability) they fail as before; they succeed only inside a user
// namespace the job made. Every one of them was needed for `podman run`
// in the class's container (measured 2026-12-06, SPEC §6.15).
var rootlessSyscalls = []string{
	"unshare", "clone", "clone3", "setns", // the namespaces
	"mount", "umount2", "pivot_root", "chroot", // the container's root and its mounts
	"open_tree", "move_mount", "fsopen", "fsconfig", "fsmount", "fspick", "mount_setattr", // the mount API crun uses
	"sethostname", "setdomainname", // the nested container's UTS namespace
}

// rootlessProfile is the class's seccomp profile: Docker's default with
// rootlessSyscalls taken out of every rule they were in and allowed by one
// rule of their own, everything else as Docker has it. It refuses a
// default profile that does not hash to seccompDefaultSHA256.
func rootlessProfile() ([]byte, error) {
	sum := sha256.Sum256(seccompDefault)
	if hex.EncodeToString(sum[:]) != seccompDefaultSHA256 {
		return nil, errors.New("the embedded seccomp profile does not match its pinned sha256")
	}
	var prof map[string]any
	if err := json.Unmarshal(seccompDefault, &prof); err != nil {
		return nil, fmt.Errorf("seccomp profile: %w", err)
	}
	rules, _ := prof["syscalls"].([]any)
	var kept []any
	for _, r := range rules {
		rule, ok := r.(map[string]any)
		if !ok {
			return nil, errors.New("seccomp profile: a rule is not an object")
		}
		names, _ := rule["names"].([]any)
		var left []any
		for _, n := range names {
			if s, _ := n.(string); !slices.Contains(rootlessSyscalls, s) {
				left = append(left, n)
			}
		}
		if len(left) == 0 {
			continue
		}
		rule["names"] = left
		kept = append(kept, rule)
	}
	kept = append(kept, map[string]any{
		"names":   rootlessSyscalls,
		"action":  "SCMP_ACT_ALLOW",
		"comment": "kran --needs rootless-engine (SPEC §6.15): checked by the kernel in the user namespace the job made",
	})
	prof["syscalls"] = kept
	return json.MarshalIndent(prof, "", "\t")
}

// rootlessProfilePath writes the class's profile into the state directory
// once, under a name of its own content, and returns its path: the docker
// CLI reads it on this machine at `docker run` and hands it to the engine,
// so a Docker VM needs no file.
func (m *manager) rootlessProfilePath() (string, error) {
	b, err := rootlessProfile()
	if err != nil {
		return "", err
	}
	p := filepath.Join(m.l.state, "rootless-seccomp-"+hashString(string(b))[:16]+".json")
	if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, b) {
		return p, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return "", fmt.Errorf("seccomp profile: %w", err)
	}
	if err := os.Rename(tmp, p); err != nil {
		return "", fmt.Errorf("seccomp profile: %w", err)
	}
	return p, nil
}

// rootlessSecurityArgs are the class's `docker run` options in the place
// of `--security-opt no-new-privileges` (container.go, common): the probe
// uses the same.
func rootlessSecurityArgs(profile string) []string {
	return []string{"--security-opt", "seccomp=" + profile, "--security-opt", "systempaths=unconfined", "--device", "/dev/net/tun"}
}

// The class's image: this version's runner image and an engine.
//
//go:embed runner-rootless.Dockerfile
var rootlessDockerfile string

// rootlessTag is the class's image tag: a repository of its own, so the
// runner image's pruning never mistakes it for an older runner image.
func (m *manager) rootlessTag() string {
	return m.ns + "-rootless:" + strings.TrimPrefix(runnerTag(m.ns, version.Version), m.ns+"-runner:")
}

// rootlessLabel identifies what the class's image was built from: its
// Dockerfile and the runner image under it.
func (m *manager) rootlessLabel() string {
	return hashString(rootlessDockerfile + "\x00" + m.dockerfileLabel())[:16]
}

// rootlessImg serializes the class image's builds in this process; a lock
// file does across processes sharing one Docker. It also keeps the build's
// backoff (rootlessBackoff).
var rootlessImg struct {
	sync.Mutex
	// label: what the failures were of (rootlessLabel: the class's
	// Dockerfile and the runner image under it); a new one, or a new
	// daemon (its config read anew), starts with no backoff.
	label    string
	failures int
	until    time.Time // no build before then
	last     error     // the last failure, said while backing off
}

// The class image's build backs off after a failure (a pin the mirror no
// longer has fails every build until a new kran): 2 minutes after the
// first, doubling up to an hour; a success, a new label or a daemon start
// resets it.
const (
	rootlessBackoffFirst = 2 * time.Minute
	rootlessBackoffMax   = time.Hour
)

// rootlessBackoff is the wait after the n-th failure in a row.
func rootlessBackoff(n int) time.Duration {
	d := rootlessBackoffFirst
	for i := 1; i < n && d < rootlessBackoffMax; i++ {
		d *= 2
	}
	return min(d, rootlessBackoffMax)
}

func (m *manager) rootlessImageExists(ctx context.Context, dk *dockerEnv) bool {
	out, err := dk.run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "kran.rootless.dockerfile"}}`, m.rootlessTag())
	return err == nil && strings.TrimSpace(string(out)) == m.rootlessLabel()
}

// ensureRootlessImage builds the class's image from the runner image when
// it is missing (one apt layer, about 110 MB). Only a node that opted in
// ever builds it.
func (m *manager) ensureRootlessImage(ctx context.Context, dk *dockerEnv) error {
	if !m.opts.RootlessEngine {
		return errors.New("this machine does not offer --needs rootless-engine (its owner has not opted in: no accept-rootless-engine beside its config.toml)")
	}
	rootlessImg.Lock()
	defer rootlessImg.Unlock()
	if m.rootlessImageExists(ctx, dk) {
		return nil
	}
	label := m.rootlessLabel()
	if rootlessImg.label != label {
		rootlessImg.label, rootlessImg.failures, rootlessImg.until, rootlessImg.last = label, 0, time.Time{}, nil
	}
	if now := m.now(); now.Before(rootlessImg.until) {
		return fmt.Errorf("%w (%d in a row; built again at %s)", rootlessImg.last, rootlessImg.failures, rootlessImg.until.UTC().Format("15:04:05Z"))
	}
	lock, err := os.OpenFile(filepath.Join(m.l.state, "rootless-image.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("image lock: %w", err)
	}
	defer lock.Close()
	if err := flockCtx(ctx, lock); err != nil {
		return err
	}
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)
	if m.rootlessImageExists(ctx, dk) {
		return nil
	}
	if err := m.checkImageRoom(ctx, dk); err != nil {
		return err
	}
	tag := m.rootlessTag()
	m.logf("building %s (--needs rootless-engine; the owner opted in)", tag)
	start := time.Now()
	bctx, cancel := context.WithTimeout(ctx, imageBuildTimeout)
	defer cancel()
	out, err := dk.runBuild(bctx, []byte(rootlessDockerfile), "build", "--quiet", "--build-arg", "BASE="+m.imageTag(),
		"--tag", tag, "--label", "kran.rootless.dockerfile="+m.rootlessLabel(), "--label", "kran.ns="+m.ns, "-")
	if err != nil {
		err = fmt.Errorf("%w: building the rootless-engine image failed: %s", ErrRuntimeUnavailable, buildFailure(err, out))
		rootlessImg.failures++
		rootlessImg.until, rootlessImg.last = m.now().Add(rootlessBackoff(rootlessImg.failures)), err
		m.logf("container runtime: %v; built again in %s", err, rootlessBackoff(rootlessImg.failures))
		return err
	}
	rootlessImg.failures, rootlessImg.until, rootlessImg.last = 0, time.Time{}, nil
	m.logf("built %s in %s", tag, time.Since(start).Round(time.Second))
	return nil
}

// pruneRootlessImages removes the class's images of other kran versions
// (an older version's is no way back: an older kran does not know the
// class), and this version's too where the owner turned the class off.
// Called by pruneImages with its listing.
func (m *manager) pruneRootlessImages(ctx context.Context, dk *dockerEnv, list string) {
	keep := m.rootlessTag()
	if !m.opts.RootlessEngine {
		keep = "" // the owner turned the class off: its image goes too
	}
	for _, ref := range staleRunnerImages(list, m.ns+"-rootless", keep) {
		if _, err := dk.run(ctx, nil, "image", "rm", ref); err != nil {
			m.logf("container runtime: could not remove %s: %v", ref, err)
		}
	}
}

// rootlessSubIDs is the first subordinate id kran-init gives the job's
// user (65536 of them), kept clear of the user's own id.
func rootlessSubIDs(uid int) int {
	if uid >= 100000 && uid < 100000+65536 {
		return 200000
	}
	return 100000
}

// The probe's checks, in order (rootlessProbeScript prints one line each).
var rootlessChecks = []string{"userns", "newuidmap", "mapwrite", "subids", "procfs", "overlay", "tun", "engine", "image", "sysctl", "noroot"}

// rootlessProbeScript runs as the job's user in the probe container, after
// kran-init: what a job of the class needs, one line per check
// ("kran-rootless <check> ok" or "kran-rootless <check> fail <what it
// said>").
const rootlessProbeScript = `say() { printf 'kran-rootless %s %s\n' "$1" "$2"; }
chk() { n=$1; shift; if r=$("$@" 2>&1); then say "$n" ok; else say "$n" "fail $(printf '%s' "$r" | tr '\n' ' ' | cut -c1-200)"; fi; }
chk userns unshare --user true
if command -v newuidmap >/dev/null && command -v newgidmap >/dev/null; then say newuidmap ok; else say newuidmap "fail newuidmap or newgidmap is not in the image"; fi
chk mapwrite unshare --map-root-user true
chk subids unshare --map-auto --map-root-user true
chk procfs unshare --map-auto --map-root-user --mount --pid --fork --mount-proc true
d=$(mktemp -d) && mkdir "$d/l" "$d/u" "$d/w" "$d/m" && chk overlay unshare --map-auto --map-root-user --mount mount -t overlay overlay -o "lowerdir=$d/l,upperdir=$d/u,workdir=$d/w" "$d/m"
if [ -c /dev/net/tun ]; then say tun ok; else say tun "fail /dev/net/tun is not in the container"; fi
chk engine podman --version
# Nothing in the image may give privileges but the two helpers' file
# capabilities (no-new-privileges is off for the class).
su=$(find / -xdev -type f -perm /6000 2>/dev/null | tr '\n' ' ')
caps=$(find / -xdev -type f -exec getcap {} + 2>/dev/null | sed -E 's/ (cap_|=).*$//' | sort | tr '\n' ' ')
if [ -n "$su" ]; then say image "fail setuid or setgid files: $su"
elif [ "$caps" != "/usr/bin/newgidmap /usr/bin/newuidmap " ]; then say image "fail file capabilities on: $caps"
else say image ok; fi
# The job's user cannot write the node's kernel settings (systempaths are
# unconfined for the class: only uid 0 could).
w=
for f in /proc/sysrq-trigger /proc/sys/kernel/core_pattern /proc/sys/kernel/hostname /proc/sys/kernel/modprobe /proc/sys/vm/drop_caches; do
	[ -e "$f" ] && [ -w "$f" ] && w="$w $f"
done
if [ -n "$w" ]; then say sysctl "fail writable by the job's user:$w"; else say sysctl ok; fi
# No process of the container is root once kran-init dropped (tini is pid 1
# as the job's user): every uid of every process (real, effective, saved, fs).
r=
for p in /proc/[0-9]*; do
	while read -r k a b c d; do
		[ "$k" = Uid: ] || continue
		case " $a $b $c $d " in *" 0 "*) r="$r ${p#/proc/}" ;; esac
		break
	done <"$p/status" 2>/dev/null
done
if [ -n "$r" ]; then say noroot "fail processes with uid 0:$r"; else say noroot ok; fi
`

// rootlessProbeLabel marks the probe's container, so that the reaper
// removes one a probe left (rootlessReap).
const rootlessProbeLabel = "kran.rootless-probe"

func rootlessProbeName(ns string, now time.Time) string {
	return fmt.Sprintf("%s-rootless-probe-%d", ns, now.UnixNano())
}

// rootlessProbeArgs is the probe's `docker run`: the class's image and
// options (ctrCapArgs, rootlessSecurityArgs, no Docker init), kran-init with the node's
// user and the class's subordinate ids, a /tmp volume of its own, 1 CPU
// and 512 MiB, and rootlessProbeScript as the job's user.
func (m *manager) rootlessProbeArgs(profile string, now time.Time) []string {
	user := ctrUser(&proto.OriginEnv{}, m.hostEnv().user)
	args := []string{"run", "--rm", "--name", rootlessProbeName(m.ns, now), "--label", "kran.ns=" + m.ns, "--label", rootlessProbeLabel + "=1",
		"--network", "host", "--user", "0:0", "--entrypoint", ctrInit}
	args = append(args, ctrCapArgs...)
	args = append(args, rootlessSecurityArgs(profile)...)
	return append(args, "--memory", "512m", "--cpus", "1",
		"--mount", "type=volume,dst="+ctrTmp+",volume-label=kran.ns="+m.ns+",volume-label=kran.tmp=1",
		"-e", "KRAN_INIT_UID="+strconv.Itoa(os.Getuid()), "-e", "KRAN_INIT_GID="+strconv.Itoa(os.Getgid()),
		"-e", "KRAN_INIT_USER="+user, "-e", "KRAN_INIT_GROUP="+nodeGroupName(), "-e", "KRAN_INIT_ROOTLESS="+strconv.Itoa(rootlessSubIDs(os.Getuid())),
		"-e", "HOME="+ctrTmp, "-e", "TMPDIR="+ctrTmp,
		m.rootlessTag(), "/bin/sh", "-c", rootlessProbeScript)
}

// parseRootlessProbe reads the probe's output: "ok" when every check
// passed, "blocked" naming the first that failed, "unknown" when the probe
// said nothing of a check (it did not run, or ended early). runErr is the
// docker CLI's error, if any.
func parseRootlessProbe(out string, runErr error, at time.Time) proto.RootlessEngine {
	got := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(l), "kran-rootless ")
		if !ok {
			continue
		}
		name, res, _ := strings.Cut(rest, " ")
		if _, seen := got[name]; !seen {
			got[name] = res
		}
	}
	for _, c := range rootlessChecks {
		res, ok := got[c]
		switch {
		case !ok && len(got) == 0 && runErr != nil:
			return proto.RootlessEngine{State: proto.RootlessBlocked, At: at, Why: "the probe container did not start: " + oneLine(runErr.Error(), 300)}
		case !ok:
			return proto.RootlessEngine{State: proto.RootlessUnknown, At: at, Why: "the probe said nothing of " + c}
		case res == "ok":
		default:
			return proto.RootlessEngine{State: proto.RootlessBlocked, At: at, Why: c + ": " + strings.TrimSpace(strings.TrimPrefix(res, "fail"))}
		}
	}
	return proto.RootlessEngine{State: proto.RootlessOK, At: at}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// rootlessProbeTimeout bounds one probe (the image build before it has its
// own bound).
var rootlessProbeTimeout = 2 * time.Minute

// ProbeRootlessEngine reads whether a job of the class can start a
// rootless engine here (SPEC §6.15): one throw-away container of the
// class's image with the class's options, kran-init's user and subordinate
// ids, and rootlessProbeScript as the job's user. "unknown" while the
// runner image is not built or Docker does not answer: the daemon asks
// again.
func (m *manager) ProbeRootlessEngine(ctx context.Context) proto.RootlessEngine {
	now := m.now()
	unknown := func(why string) proto.RootlessEngine {
		return proto.RootlessEngine{State: proto.RootlessUnknown, At: now, Why: why}
	}
	if !m.opts.RootlessEngine {
		return unknown("its owner has not opted in")
	}
	dk, reason := m.docker()
	if dk == nil {
		return unknown("no container runtime: " + reason)
	}
	if !m.imageBuilt(ctx, dk) {
		return unknown("the runner image of this kran version is not built yet")
	}
	profile, err := m.rootlessProfilePath()
	if err != nil {
		return proto.RootlessEngine{State: proto.RootlessBlocked, At: now, Why: err.Error()}
	}
	if err := m.ensureRootlessImage(ctx, dk); err != nil {
		return unknown(oneLine(err.Error(), 300))
	}
	args := m.rootlessProbeArgs(profile, now)
	name := rootlessProbeName(m.ns, now)
	rootlessProbing.Store(name)
	defer rootlessProbing.Store("")
	pctx, cancel := context.WithTimeout(ctx, rootlessProbeTimeout)
	defer cancel()
	out, err := dk.run(pctx, nil, args...)
	if pctx.Err() != nil {
		// Only the docker CLI ended: its container may still run. It goes
		// now, by its exact name (the reaper takes one this misses).
		rctx, rcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer rcancel()
		if _, rerr := dk.run(rctx, nil, "rm", "--force", "--volumes", name); rerr != nil {
			m.logf("container runtime: could not remove the rootless-engine probe %s: %v", name, rerr)
		}
		return unknown(fmt.Sprintf("the probe container did not end within %s", rootlessProbeTimeout))
	}
	r := parseRootlessProbe(string(out), err, now)
	if r.Why != "" {
		m.logf("container runtime: --needs rootless-engine: %s (%s)", r.State, r.Why)
	} else {
		m.logf("container runtime: --needs rootless-engine: %s", r.State)
	}
	return r
}

// rootlessProbing is the name of the probe container this process runs
// now ("" when none): the reaper leaves that one alone.
var rootlessProbing atomic.Value

// rootlessReap removes probe containers of this namespace that no probe
// runs any more (a daemon that ended during one, a removal that failed).
func (m *manager) rootlessReap(ctx context.Context, dk *dockerEnv) {
	if dk.api == nil {
		return
	}
	cs, err := dk.api.containers(ctx, rootlessProbeLabel)
	if err != nil {
		return
	}
	running, _ := rootlessProbing.Load().(string)
	var names []string
	for _, c := range cs {
		if c.Labels["kran.ns"] != m.ns || c.Labels[rootlessProbeLabel] == "" {
			continue
		}
		for _, n := range c.Names {
			n = strings.TrimPrefix(n, "/")
			if n != running && strings.HasPrefix(n, m.ns+"-rootless-probe-") {
				names = append(names, n)
			}
		}
	}
	if len(names) == 0 {
		return
	}
	m.logf("reaper: removing %d left-over rootless-engine probe containers", len(names))
	dk.run(ctx, nil, append([]string{"rm", "--force", "--volumes"}, names...)...)
}
