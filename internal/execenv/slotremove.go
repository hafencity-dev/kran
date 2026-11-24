package execenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Removing a slot of the kran-slots volume (SPEC §6.2). The slot is renamed
// to /kran/slots/.trash/<repo>-<idx>-<nonce> as uid 0 in one atomic step
// and forgotten; only then is the trash entry deleted. A restart or a
// timeout in the middle of the delete leaves a trash entry, never a
// half-deleted slot that could be handed out again; the next daemon start
// sweeps .trash. ".trash" starts with a dot, so it cannot be a repo id.

// errSlotInUse: a running container still mounts the slot.
var errSlotInUse = errors.New("slot in use by a running container")

// trashShell is the shell code every root step starts with: the mount check.
// A mount point inside the path (a bind mount on the same device would make
// `rm --one-file-system` empty its source) refuses the step.
const mountCheckShell = `
nomount() {
  while read -r _ _ _ _ mp _; do
    case "$mp" in "$1"|"$1"/*) echo "kran: $mp is a mount point inside the slot" >&2; return 1;; esac
  done < /proc/self/mountinfo
}
`

// trashSlotShell: $1 repo, $2 index, $3 nonce. Refuses a symlinked repo
// directory or slot, a repo directory that resolves outside the volume, and
// a mount point in the slot; renames the slot into .trash.
const trashSlotShell = `set -e
` + mountCheckShell + `
cd /kran/slots
r=$1; i=$2; n=$3
if [ -L "$r" ]; then echo "kran: $r is a symlink, not a repo directory" >&2; exit 4; fi
[ -d "$r" ] || exit 0
if [ "$(cd -P -- "$r" && pwd -P)" != "/kran/slots/$r" ]; then echo "kran: $r does not resolve inside the volume" >&2; exit 4; fi
if [ -L "$r/$i" ]; then echo "kran: $r/$i is a symlink, not a slot" >&2; exit 4; fi
[ -e "$r/$i" ] || exit 0
nomount "/kran/slots/$r/$i" || exit 5
mkdir -p .trash
mv -T -- "$r/$i" ".trash/$r-$i-$n"
`

// sweepTrashShell deletes every entry of .trash (the same mount check).
const sweepTrashShell = `` + mountCheckShell + `
cd /kran/slots/.trash 2>/dev/null || exit 0
rc=0
for e in *; do
  [ -e "$e" ] || [ -L "$e" ] || continue
  nomount "/kran/slots/.trash/$e" || { rc=5; continue; }
  /bin/rm -rf --one-file-system --preserve-root=all -- "/kran/slots/.trash/$e" || rc=1
done
exit $rc
`

// rootRoute runs shell code as uid 0 against the slots volume.
type rootRoute struct {
	name string // for the log: the helper (id) or the fallback container image
	run  func(ctx context.Context, script string, args ...string) error
}

// slotsRoute finds how to run a root step: the running sync helper,
// checked (labels and the volume at /kran/slots) and used by id; where none
// runs, a throwaway root container of the current runner image when it is
// built, else of the previous one, with the volume mounted and nothing else.
func (m *manager) slotsRoute(ctx context.Context, dk *dockerEnv) (*rootRoute, error) {
	out, err := dk.run(ctx, nil, "inspect", "--format",
		`{{.Id}}|{{.State.Running}}|{{index .Config.Labels "kran.ns"}}|{{index .Config.Labels "kran.role"}}|{{range .Mounts}}{{.Name}}>{{.Destination}};{{end}}`,
		m.syncName())
	if err == nil {
		f := strings.SplitN(strings.TrimSpace(string(out)), "|", 5)
		if len(f) == 5 && f[1] == "true" {
			if f[2] != m.ns || f[3] != "sync" || !strings.Contains(f[4], m.volume("slots")+">"+ctrSlots+";") {
				return nil, fmt.Errorf("%w: the container %s is not this node's sync helper (namespace %q, role %q, mounts %q)",
					ErrRuntimeUnavailable, m.syncName(), f[2], f[3], f[4])
			}
			id := f[0]
			return &rootRoute{name: "sync helper " + short(strings.TrimPrefix(id, "sha256:")), run: func(ctx context.Context, script string, args ...string) error {
				_, err := dk.run(ctx, nil, append([]string{"exec", "--user", "0", id, "sh", "-c", script, "sh"}, args...)...)
				return err
			}}, nil
		}
	}
	image := ""
	if m.imageBuilt(ctx, dk) {
		image = m.imageTag()
	} else {
		image = m.previousRunnerImage()
	}
	if image == "" {
		return nil, fmt.Errorf("%w: no sync helper runs and there is no runner image to remove the slot with", ErrRuntimeUnavailable)
	}
	lab, err := dk.run(ctx, nil, "image", "inspect", "--format", `{{index .Config.Labels "kran.ns"}}`, image)
	if err != nil || strings.TrimSpace(string(lab)) != m.ns {
		return nil, fmt.Errorf("%w: the image %s is not a runner image of namespace %s", ErrRuntimeUnavailable, image, m.ns)
	}
	return &rootRoute{name: "fallback container of " + image, run: func(ctx context.Context, script string, args ...string) error {
		a := []string{"run", "--rm", "--pull=never", "--user", "0", "--network", "none",
			"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
			"--security-opt", "no-new-privileges", "--read-only",
			"--cpus", "1", "--memory", "512m", "--pids-limit", "256",
			"--label", "kran.ns=" + m.ns, "--label", "kran.role=trim",
			"--mount", "type=volume,src=" + m.volume("slots") + ",dst=" + ctrSlots,
			"--entrypoint", "sh", image, "-c", script, "sh"}
		_, err := dk.run(ctx, nil, append(a, args...)...)
		return err
	}}, nil
}

// removeVolumeSlot moves a slot of the volume into .trash as uid 0 and
// returns the trash entry's name ("" when the slot was already gone). The
// caller forgets the slot, then deletes the entry (deleteTrash). The slot's
// path comes only from the pool's reference, validated by slotSubpath.
func (m *manager) removeVolumeSlot(ctx context.Context, s *slot) (string, error) {
	sub, err := slotSubpath(m.pool.ref(s).Path)
	if err != nil {
		return "", err
	}
	repo, idx, _ := strings.Cut(sub, "/")
	full := ctrSlots + "/" + sub
	dk, why := m.docker()
	if dk == nil {
		return "", fmt.Errorf("%w: %s", ErrRuntimeUnavailable, why)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if users := m.slotUsers(rctx, dk, sub); len(users) > 0 {
		err := fmt.Errorf("%w: %s", errSlotInUse, strings.Join(users, ", "))
		m.logf("disk: not removing slot %s (volume %s): %v", full, m.volume("slots"), err)
		return "", err
	}
	route, err := m.slotsRoute(rctx, dk)
	if err != nil {
		m.logf("disk: not removing slot %s (volume %s): %v", full, m.volume("slots"), err)
		return "", err
	}
	nonce := randHex(6)
	if err := route.run(rctx, trashSlotShell, repo, idx, nonce); err != nil {
		m.logf("disk: removing slot %s as uid 0 via %s failed: %v", full, route.name, err)
		return "", slotRemovalError(err)
	}
	m.logf("disk: slot %s moved to %s/.trash as uid 0 via %s (volume %s)", full, ctrSlots, route.name, m.volume("slots"))
	return repo + "-" + idx + "-" + nonce, nil
}

// deleteTrash deletes what removeVolumeSlot moved (and anything an earlier
// run left in .trash). A failure leaves the entry for the next sweep: the
// slot is gone either way.
func (m *manager) deleteTrash(ctx context.Context, what string) {
	dk, _ := m.docker()
	if dk == nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	route, err := m.slotsRoute(rctx, dk)
	if err == nil {
		err = route.run(rctx, sweepTrashShell)
	}
	if err != nil {
		m.logf("disk: deleting %s/.trash (%s) as uid 0 failed, the next daemon start sweeps it: %v", ctrSlots, what, err)
		return
	}
	m.logf("disk: deleted %s/.trash/%s as uid 0", ctrSlots, what)
}

// sweepTrash deletes the trash of an earlier daemon (at start, before slots
// are removed again). It reports whether it could run.
func (m *manager) sweepTrash(ctx context.Context) bool {
	if !m.useVolume() {
		return true
	}
	dk, _ := m.docker()
	if dk == nil {
		return false
	}
	if _, err := dk.run(ctx, nil, "inspect", "--format", "{{.State.Running}}", m.syncName()); err != nil {
		return false // no helper yet: nothing was synced since Docker started
	}
	m.deleteTrash(ctx, "left by an earlier daemon")
	return true
}

// slotRemovalError keeps what the step said; slotOwnedError reads it. An
// error that is not about the slot's content is the runtime's.
func slotRemovalError(err error) error {
	if slotOwnedError(err) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
}

// slotUsers names the running containers that mount the slot sub
// ("<repo>/<idx>"): a volume mount of the slots volume whose subpath is the
// slot (or a parent of it), or a bind mount whose source is in the slot or
// above it (containers a job started through kran's Docker proxy). kran's
// own sync helper and trim hold the whole volume and do not count.
func (m *manager) slotUsers(ctx context.Context, dk *dockerEnv, sub string) []string {
	ids, err := dk.run(ctx, nil, "ps", "--no-trunc", "--quiet")
	if err != nil || strings.TrimSpace(string(ids)) == "" {
		return nil
	}
	out, err := dk.run(ctx, nil, append([]string{"inspect"}, strings.Fields(string(ids))...)...)
	if err != nil {
		return nil
	}
	var cs []struct {
		ID, Name string
		Config   struct{ Labels map[string]string }
		Host     struct {
			Mounts []struct {
				Type, Source  string
				VolumeOptions *struct{ Subpath string }
			}
		} `json:"HostConfig"`
		Mounts []struct{ Type, Name, Source string }
	}
	if json.Unmarshal(out, &cs) != nil {
		return nil
	}
	vol := m.volume("slots")
	volDir := ""
	if dk.api != nil {
		volDir = m.volumeDir(ctx, dk, vol)
	}
	var users []string
	for _, c := range cs {
		if c.Config.Labels["kran.ns"] == m.ns && (c.Config.Labels["kran.role"] == "sync" || c.Config.Labels["kran.role"] == "trim") {
			continue
		}
		name := strings.TrimPrefix(c.Name, "/")
		used := false
		for _, mt := range c.Host.Mounts {
			if mt.Type == "volume" && mt.Source == vol {
				sp := ""
				if mt.VolumeOptions != nil {
					sp = strings.Trim(mt.VolumeOptions.Subpath, "/")
				}
				if sp == "" || sp == sub || strings.HasPrefix(sub, sp+"/") || strings.HasPrefix(sp, sub+"/") {
					used = true
				}
			}
		}
		for _, mt := range c.Mounts {
			if mt.Type == "bind" && volDir != "" {
				src := strings.TrimRight(mt.Source, "/")
				at := volDir + "/" + sub
				if src == volDir || strings.HasPrefix(at, src+"/") || src == at || strings.HasPrefix(src, at+"/") {
					used = true
				}
			}
		}
		if used {
			users = append(users, name)
		}
	}
	return users
}
