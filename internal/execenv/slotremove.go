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

// trashDirShell checks .trash (the current directory is /kran/slots): not a
// symlink, a directory, resolving to /kran/slots/.trash. A planted
// `.trash -> repoB` would otherwise move slots into repoB and let the sweep
// delete repoB's.
const trashDirShell = `
if [ -L .trash ] || { [ -e .trash ] && [ ! -d .trash ]; }; then echo "kran: .trash is not a plain directory" >&2; exit 4; fi
`

// trashSlotShell: $1 repo, $2 index, $3 nonce. Refuses a symlinked repo
// directory or slot, a repo directory that does not resolve inside the
// volume, a mount point in the slot, a .trash that is not a plain directory
// and a .trash on another device (mv would copy and delete); renames the
// slot into .trash. Prints "gone" when there is no slot, "moved" after the
// rename.
const trashSlotShell = `set -e
` + mountCheckShell + `
cd /kran/slots
r=$1; i=$2; n=$3
if [ -L "$r" ]; then echo "kran: $r is a symlink, not a repo directory" >&2; exit 4; fi
[ -d "$r" ] || { echo gone; exit 0; }
if [ "$(cd -P -- "$r" && pwd -P)" != "/kran/slots/$r" ]; then echo "kran: $r does not resolve inside the volume" >&2; exit 4; fi
if [ -L "$r/$i" ]; then echo "kran: $r/$i is a symlink, not a slot" >&2; exit 4; fi
[ -e "$r/$i" ] || { echo gone; exit 0; }
nomount "/kran/slots/$r/$i" || exit 5
` + trashDirShell + `
mkdir -p .trash
if [ "$(cd -P -- .trash && pwd -P)" != "/kran/slots/.trash" ]; then echo "kran: .trash is not a plain directory" >&2; exit 4; fi
if [ "$(stat -c %d -- "$r/$i")" != "$(stat -c %d -- .trash)" ]; then echo "kran: .trash is not on the slot's device" >&2; exit 4; fi
mv -T -- "$r/$i" ".trash/$r-$i-$n"
echo moved
`

// sweepTrashShell deletes every entry of .trash by its relative name (the
// same mount check, the same .trash checks).
const sweepTrashShell = `` + mountCheckShell + `
cd /kran/slots || exit 1
[ -e .trash ] || [ -L .trash ] || exit 0
` + trashDirShell + `
cd -P -- .trash
if [ "$(pwd -P)" != "/kran/slots/.trash" ]; then echo "kran: .trash is not a plain directory" >&2; exit 4; fi
rc=0
for e in *; do
  [ -e "$e" ] || [ -L "$e" ] || continue
  nomount "/kran/slots/.trash/$e" || { rc=5; continue; }
  /bin/rm -rf --one-file-system --preserve-root=all -- "$e" || rc=1
done
exit $rc
`

// rootRoute runs shell code as uid 0 against the slots volume.
type rootRoute struct {
	name string // for the log: the helper (id) or the fallback container image
	run  func(ctx context.Context, script string, args ...string) ([]byte, error)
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
			mounted := false
			for _, e := range strings.Split(f[4], ";") {
				mounted = mounted || e == m.volume("slots")+">"+ctrSlots
			}
			if f[2] != m.ns || f[3] != "sync" || !mounted {
				return nil, fmt.Errorf("%w: the container %s is not this node's sync helper (namespace %q, role %q, mounts %q)",
					ErrRuntimeUnavailable, m.syncName(), f[2], f[3], f[4])
			}
			id := f[0]
			return &rootRoute{name: "sync helper " + short(strings.TrimPrefix(id, "sha256:")), run: func(ctx context.Context, script string, args ...string) ([]byte, error) {
				return dk.run(ctx, nil, append([]string{"exec", "--user", "0", id, "sh", "-c", script, "sh"}, args...)...)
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
	return &rootRoute{name: "fallback container of " + image, run: func(ctx context.Context, script string, args ...string) ([]byte, error) {
		a := []string{"run", "--rm", "--pull=never", "--user", "0", "--network", "none",
			"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "FOWNER",
			"--security-opt", "no-new-privileges", "--read-only",
			"--cpus", "1", "--memory", "512m", "--pids-limit", "256",
			"--label", "kran.ns=" + m.ns, "--label", "kran.role=trim",
			"--mount", "type=volume,src=" + m.volume("slots") + ",dst=" + ctrSlots,
			"--entrypoint", "sh", image, "-c", script, "sh"}
		return dk.run(ctx, nil, append(a, args...)...)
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
	users, err := m.slotUsers(rctx, dk, sub)
	if err != nil {
		// Not knowing who mounts the slot is not a reason to remove it.
		err = fmt.Errorf("%w: cannot tell whether a container mounts the slot: %v", ErrRuntimeUnavailable, err)
		m.logf("disk: not removing slot %s (volume %s): %v", full, m.volume("slots"), err)
		return "", err
	}
	if len(users) > 0 {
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
	out, err := route.run(rctx, trashSlotShell, repo, idx, nonce)
	if err != nil {
		m.logf("disk: removing slot %s as uid 0 via %s failed: %v", full, route.name, err)
		err = slotRemovalError(err)
		if uncertainEnd(ctx, err) {
			return "", &cutShortError{err}
		}
		return "", err
	}
	if strings.Contains(string(out), "gone") && !strings.Contains(string(out), "moved") {
		m.logf("disk: slot %s was already gone (checked as uid 0 via %s, volume %s)", full, route.name, m.volume("slots"))
		return "", nil
	}
	m.logf("disk: slot %s moved to %s/.trash as uid 0 via %s (volume %s)", full, ctrSlots, route.name, m.volume("slots"))
	return repo + "-" + idx + "-" + nonce, nil
}

// cutShortError: the rename step itself was cut short (a context or a
// signal), so whether the slot moved is not known.
type cutShortError struct{ err error }

func (e *cutShortError) Error() string { return e.err.Error() }
func (e *cutShortError) Unwrap() error { return e.err }

// slotExists asks, as uid 0, whether the slot is still in the volume.
func (m *manager) slotExists(ctx context.Context, s *slot) (bool, error) {
	dk, _ := m.docker()
	if dk == nil {
		return false, fmt.Errorf("%w: no Docker", ErrRuntimeUnavailable)
	}
	route, err := m.slotsRoute(ctx, dk)
	if err != nil {
		return false, err
	}
	out, err := route.run(ctx, `[ -e "/kran/slots/$1/$2" ] && echo present || echo absent`, s.repo, fmt.Sprint(s.index))
	if err != nil {
		return false, err
	}
	return strings.Contains(string(out), "present"), nil
}

// retryParked looks again at the slots whose removal was cut in the rename
// step: gone (the rename happened) they are forgotten, still there they
// are handed back. A look that cannot run keeps them parked for the next
// pass.
func (m *manager) retryParked(ctx context.Context) {
	m.stuckMu.Lock()
	parked := m.parked
	m.parked = nil
	m.stuckMu.Unlock()
	for _, s := range parked {
		present, err := m.slotExists(ctx, s)
		switch {
		case err != nil:
			m.stuckMu.Lock()
			m.parked = append(m.parked, s)
			m.stuckMu.Unlock()
		case present:
			m.logf("slot %s/%d: still there after the cut-short removal; handed back", short(s.repo), s.index)
			m.pool.unremove(s)
		default:
			m.logf("slot %s/%d: gone after the cut-short removal; forgotten", short(s.repo), s.index)
			m.pool.forget(s)
			m.clearStuck(s)
		}
	}
}

// deleteTrash deletes what removeVolumeSlot moved (and anything an earlier
// run left in .trash). A failure leaves the entry for the next sweep: the
// slot is gone either way.
func (m *manager) deleteTrash(ctx context.Context, what string) bool {
	dk, _ := m.docker()
	if dk == nil {
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	route, err := m.slotsRoute(rctx, dk)
	if err == nil {
		_, err = route.run(rctx, sweepTrashShell)
	}
	if err != nil {
		m.logf("disk: deleting everything in %s/.trash (%s) as uid 0 failed, the next pass sweeps it again: %v", ctrSlots, what, err)
		return false
	}
	m.logf("disk: deleted everything in %s/.trash as uid 0 (%s)", ctrSlots, what)
	return true
}

// sweepTrash deletes the trash of an earlier daemon (at start, before slots
// are removed again). It reports whether the sweep ran and succeeded.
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
	return m.deleteTrash(ctx, "whole sweep: left by an earlier daemon")
}

// slotRemovalError keeps what the step said; slotOwnedError reads it. An
// error that is not about the slot's content is the runtime's.
func slotRemovalError(err error) error {
	if slotOwnedError(err) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrRuntimeUnavailable, err)
}

// slotUsers names the containers that mount the slot sub ("<repo>/<idx>"),
// running ones and those labelled kran.job that a restart policy would start
// again: a volume mount of the slots volume (a subpath that is the slot or
// a parent of it, or the whole volume, also through `-v kran-slots:/x`), or
// a bind mount whose source is in the slot or above it (containers a job
// started through kran's Docker proxy). kran's own sync helper and trim hold
// the whole volume and do not count. An error means "not known": the caller
// must not remove the slot.
func (m *manager) slotUsers(ctx context.Context, dk *dockerEnv, sub string) ([]string, error) {
	ids, err := dk.run(ctx, nil, "ps", "--all", "--no-trunc", "--quiet")
	if err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	list := strings.Fields(string(ids))
	if len(list) == 0 {
		return nil, nil
	}
	out, err := dk.run(ctx, nil, append([]string{"inspect"}, list...)...)
	var cs []inspectedContainer
	if err == nil {
		if err := json.Unmarshal(out, &cs); err != nil {
			return nil, fmt.Errorf("reading the container list: %w", err)
		}
	} else {
		// A container that vanished between the list and the inspect is
		// skipped; anything else fails the whole look.
		for _, id := range list {
			one, err := dk.run(ctx, nil, "inspect", id)
			if err != nil {
				if strings.Contains(err.Error(), "No such") {
					continue
				}
				return nil, fmt.Errorf("inspecting container %s: %w", short(id), err)
			}
			var got []inspectedContainer
			if err := json.Unmarshal(one, &got); err != nil {
				return nil, fmt.Errorf("reading container %s: %w", short(id), err)
			}
			cs = append(cs, got...)
		}
	}
	vol := m.volume("slots")
	volDir, volDirTried := "", false
	var users []string
	for _, c := range cs {
		lab := c.Config.Labels
		if lab["kran.ns"] == m.ns && (lab["kran.role"] == "sync" || lab["kran.role"] == "trim") {
			continue
		}
		_, isJob := lab["kran.job"]
		restarts := c.HostConfig.RestartPolicy.Name != "" && c.HostConfig.RestartPolicy.Name != "no"
		if !c.State.Running && !(isJob && restarts) {
			continue
		}
		used, subMount := false, false
		for _, mt := range c.HostConfig.Mounts {
			if mt.Type == "volume" && mt.Source == vol {
				subMount = true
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
			switch {
			case mt.Type == "volume" && mt.Name == vol && !subMount:
				used = true // -v kran-slots:/x: the whole volume
			case mt.Type == "bind":
				if !volDirTried {
					volDirTried = true
					if dk.api != nil {
						volDir = m.volumeDir(ctx, dk, vol)
					}
				}
				if volDir == "" {
					return nil, fmt.Errorf("the place of volume %s on the Docker host is not known, so the bind mounts of %s cannot be compared", vol, strings.TrimPrefix(c.Name, "/"))
				}
				src := strings.TrimRight(mt.Source, "/")
				at := volDir + "/" + sub
				if src == volDir || strings.HasPrefix(at, src+"/") || src == at || strings.HasPrefix(src, at+"/") {
					used = true
				}
			}
		}
		if used {
			users = append(users, strings.TrimPrefix(c.Name, "/"))
		}
	}
	return users, nil
}

type inspectedContainer struct {
	ID, Name   string
	State      struct{ Running bool }
	Config     struct{ Labels map[string]string }
	HostConfig struct {
		RestartPolicy struct{ Name string }
		Mounts        []struct {
			Type, Source  string
			VolumeOptions *struct{ Subpath string }
		}
	}
	Mounts []struct{ Type, Name, Source string }
}
