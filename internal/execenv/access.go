package execenv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// accessRecheck: how soon a failed access check runs again, so a host that
// was fixed takes container jobs again without a restart. A passed check
// holds while the Docker daemon, the image and the layout stay the same.
const accessRecheck = 5 * time.Minute

// accessScript runs in the check's container as the job's user: it makes
// and removes a file under $1 (where the job's workspace lives) and looks
// at the Docker socket a job gets ($2). One line per item: "ws=ok" or
// "ws=<error>", "so=ok|denied|absent". It also reads what a job's CPU
// arguments need (cpupool.go): "cw=" the cpu.weight its --cpu-shares 256
// became ("v1:<shares>" on cgroup v1), "ca=" the CPUs a container may run
// on (its cpuset's effective CPUs, else its affinity).
const accessScript = `w=$1; s=$2; d="$w/.kran-access-$$"
if e=$( { mkdir "$d" && : >"$d/f" && rm -f "$d/f" && rmdir "$d"; } 2>&1 ); then echo ws=ok; else echo "ws=$(printf '%s' "$e" | tr '\n' ' ' | cut -c1-300)"; fi
if [ -S "$s" ]; then if [ -r "$s" ] && [ -w "$s" ]; then echo so=ok; else echo so=denied; fi; else echo so=absent; fi
cw=$(cat /sys/fs/cgroup/cpu.weight 2>/dev/null)
[ -n "$cw" ] || { v=$(cat /sys/fs/cgroup/cpu/cpu.shares /sys/fs/cgroup/cpu,cpuacct/cpu.shares 2>/dev/null | head -n 1); [ -z "$v" ] || cw="v1:$v"; }
echo "cw=$cw"
ca=$(cat /sys/fs/cgroup/cpuset.cpus.effective 2>/dev/null)
[ -n "$ca" ] || ca=$(sed -n 's/^Cpus_allowed_list:[[:space:]]*//p' /proc/self/status)
echo "ca=$ca"`

// accessKeyFor names what the check's verdict depends on.
func (m *manager) accessKeyFor(dk *dockerEnv) string {
	return strings.Join([]string{m.imageTag(), dk.host, dk.hostSocket(), strconv.FormatBool(m.useVolume()),
		strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid()), strconv.Itoa(dk.sockGID)}, "|")
}

// checkAccessLocked tells whether a container job here can write its
// workspace and use the Docker socket it is given, by running a short
// container exactly as a job would get them ("" when it can). A node whose
// jobs could not write their workspace (rootless Docker with workspaces on
// the host, a uid mapping, a read-only mount) looked healthy and failed
// every job in its first step (SPEC §6.8). dk.mu must be held, the image
// built and the volumes prepared.
func (m *manager) checkAccessLocked(ctx context.Context, dk *dockerEnv) string {
	key := m.accessKeyFor(dk)
	if dk.accessKey == key && (dk.accessWhy == "" || m.now().Sub(dk.accessAt) < accessRecheck) {
		return dk.accessWhy
	}
	why, cpu, err := m.runAccessCheck(ctx, dk)
	if err != nil {
		// Docker could not run the check (or the caller gave up): no
		// verdict on the node, and nothing cached; the job path fails on
		// Docker itself, the next look asks again.
		if ctx.Err() == nil {
			m.logf("container runtime: could not run the access check: %v", err)
		}
		return ""
	}
	was := dk.accessKey == key && dk.accessWhy != ""
	dk.accessKey, dk.accessWhy, dk.accessAt = key, why, m.now()
	dk.cpuIDs, dk.cpuConv = cpu.ids, cpu.conv
	switch {
	case why != "":
		m.logf("container runtime: %s", why)
	case was:
		m.logf("container runtime: container jobs can write their workspace and use Docker again")
	}
	return why
}

// refreshAccess is the access check as Refresh runs it: on a node whose
// runner image is built, so `kran status` and `kran doctor` show a runtime
// that cannot run a job before a job finds out.
func (m *manager) refreshAccess(ctx context.Context, dk *dockerEnv) string {
	dk.mu.Lock()
	defer dk.mu.Unlock()
	if !dk.ready {
		if err := m.prepareVolumes(ctx, dk); err != nil {
			return "" // the job path reports it
		}
		dk.ready = true
	}
	if m.useVolume() {
		if err := m.ensureSync(ctx, dk); err != nil {
			return ""
		}
	}
	return m.checkAccessLocked(ctx, dk)
}

// cpuReading is what the access check read of the CPUs.
type cpuReading struct {
	ids  []int
	conv cpuConv
}

// runAccessCheck runs the check's container. why is the verdict ("" =
// fine); err means the check itself could not run.
func (m *manager) runAccessCheck(ctx context.Context, dk *dockerEnv) (why string, cpu cpuReading, err error) {
	uid := os.Getuid()
	args := []string{"run", "--rm", "--label", "kran.ns=" + m.ns, "--label", "kran.role=access-check",
		"--network", "none", "--user", fmt.Sprintf("%d:%d", uid, os.Getgid()),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--cpu-shares", "256"}
	if dk.sockGID > 0 {
		args = append(args, "--group-add", strconv.Itoa(dk.sockGID))
	}
	var where, what string
	if m.useVolume() {
		where, what = ctrSlots, "kran's slots volume"
		args = append(args, "--mount", "type=volume,src="+m.volume("slots")+",dst="+ctrSlots)
	} else {
		where = filepath.Join(m.l.slotsDir(), ".kran-access")
		what = where
		if err := os.MkdirAll(where, 0o755); err != nil {
			return "", cpu, err
		}
		args = append(args, "--mount", "type=bind,src="+where+",dst="+where)
	}
	sock := dk.hostSocket()
	args = append(args, "-v", sock+":"+ctrDockerHost, "--entrypoint", "/bin/sh", m.imageTag(), "-c", accessScript, "sh", where, ctrDockerHost)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := dk.run(cctx, nil, args...)
	if err != nil {
		return "", cpu, err
	}
	ws, so := "", ""
	for _, l := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(l, "cw="); ok {
			cpu.conv = cpuConvOf(v)
		}
		if v, ok := strings.CutPrefix(l, "ca="); ok {
			cpu.ids = parseCPUList(v)
		}
		if v, ok := strings.CutPrefix(l, "ws="); ok {
			ws = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(l, "so="); ok {
			so = strings.TrimSpace(v)
		}
	}
	if ws == "" || so == "" {
		return "", cpu, fmt.Errorf("unexpected answer: %q", strings.TrimSpace(string(out)))
	}
	var probs []string
	if ws != "ok" {
		probs = append(probs, fmt.Sprintf("container jobs cannot write their workspace here: a container running as the job's user (uid %d) could not create a file in %s (%s)", uid, what, ws))
	}
	switch so {
	case "ok":
	case "absent":
		probs = append(probs, fmt.Sprintf("container jobs get no Docker socket here: %s does not exist for the Docker daemon", sock))
	default:
		probs = append(probs, fmt.Sprintf("container jobs cannot use Docker here: the job's user cannot open the Docker socket mounted from %s", sock))
	}
	return strings.Join(probs, "; "), cpu, nil
}
