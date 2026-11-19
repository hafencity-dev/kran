package link

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Preparing a node's Linux runtime before an upgrade switches it
// (SPEC §6.8). The version asked for prepares itself: its binary is put
// beside the installed one (in the node's binary cache) and run there as
// `kran internal prepare-runtime`, which finds or builds the runner image
// of exactly that version while the old daemon keeps serving. Only then is
// the binary replaced and the service restarted.

// PrepareAnswer is what `kran internal prepare-runtime` prints (the JSON of
// execenv.PrepareResult).
type PrepareAnswer struct {
	State   string `json:"state"`
	Version string `json:"version"`
	Image   string `json:"image,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
}

// ParsePrepare reads the answer from a kran's output: its last line that
// is a JSON object with a state. ok is false when there is none: that kran
// does not know the command (it is older than this step).
func ParsePrepare(out []byte) (PrepareAnswer, bool) {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var a PrepareAnswer
		if json.Unmarshal([]byte(l), &a) == nil && a.State != "" {
			return a, true
		}
	}
	return PrepareAnswer{}, false
}

// PrepareVerdict decides whether node may be switched to kran target. own
// is the target version's own answer (nil: it cannot prepare itself);
// found is then what the installed kran says about the target's runner
// image (nil: it cannot say either). It returns a line to show, or the
// error that refuses the switch.
func PrepareVerdict(node, target string, own, found *PrepareAnswer, force bool) (note string, err error) {
	if own != nil {
		switch own.State {
		case "none", "lazy":
			// No container runtime there, or one that never ran a job: nothing
			// to prepare, nothing to lose.
			return "", nil
		case "exists":
			return fmt.Sprintf("The Linux runtime of kran %s is ready on %s (its runner image is there).", target, node), nil
		case "built":
			return fmt.Sprintf("The Linux runtime of kran %s is ready on %s (runner image %s).", target, node, orWord(own.Detail, "built")), nil
		case "failed":
			return "", fmt.Errorf("the Linux runtime of kran %s could not be prepared on %s, so %s was left as it is (its binary, its daemon and the Linux runtime of the version it runs): %s. Fix what the engine reports there and run the upgrade again, or set runtime.container.enabled = false in that node's config if it should not run container jobs",
				target, node, node, orWord(own.Error, "no reason given"))
		}
		return "", fmt.Errorf("the Linux runtime of kran %s could not be prepared on %s: unknown answer %q from its prepare step", target, node, own.State)
	}
	if found == nil || (found.State != "none" && found.State != "lazy" && found.State != "exists" && found.State != "missing") {
		// Nobody can tell: what kran did before this step, said plainly.
		return fmt.Sprintf("kran %s cannot prepare its Linux runtime before the switch, and neither it nor the kran installed on %s can look for its runner image: %s builds it after the restart, as before.", target, node, node), nil
	}
	switch found.State {
	case "none", "lazy":
		return "", nil
	case "exists":
		return fmt.Sprintf("kran %s cannot prepare its Linux runtime before the switch (it is older than that step); its runner image is on %s.", target, node), nil
	}
	if force {
		return fmt.Sprintf("--force: kran %s cannot prepare its Linux runtime before the switch and its runner image is not on %s; switching anyway: it builds the image after the restart, and %s runs no container job until then.", target, node, node), nil
	}
	return "", fmt.Errorf("kran %s cannot prepare its Linux runtime before the switch (it is older than that step) and its runner image %s is not on %s: after the switch %s would run no container job until kran %s has built it, or none at all if that build fails. Switch anyway with --force",
		target, found.Image, node, node, target)
}

func orWord(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

// prepareRuntime prepares the Linux runtime of version ver on the peer
// before it is switched to it. newKran is ver's binary there (staged in
// the cache, or the installed one when it already is ver); installed is
// the kran that is installed there now, asked for ver's image when ver
// cannot prepare itself.
func (c *sshClient) prepareRuntime(ctx context.Context, name, ver, newKran, installed string, force bool) (string, error) {
	ver = strings.TrimPrefix(ver, "v")
	c.o.progress("prepare", fmt.Sprintf("Preparing the Linux runtime of kran %s on %s (its runner image is found or built; the running daemon is not touched)", ver, name))
	var own, found *PrepareAnswer
	out, _ := c.kran(ctx, newKran, nil, "internal", "prepare-runtime")
	if a, ok := ParsePrepare(out); ok {
		own = &a
	} else if installed != "" && installed != newKran {
		out, _ := c.kran(ctx, installed, nil, "internal", "prepare-runtime", "--find", ver)
		if a, ok := ParsePrepare(out); ok {
			found = &a
		}
	}
	return PrepareVerdict(name, ver, own, found, force)
}

// stageKran puts ver's binary for the peer's platform into the peer's
// binary cache, beside what is installed (checked there), and returns its
// path. Nothing that runs there uses it.
func stageKran(ctx context.Context, c *sshClient, src binarySource, cacheDir, ver, rOS, rArch string) (string, error) {
	ver = strings.TrimPrefix(ver, "v")
	dir := fmt.Sprintf("%s/bin/%s/%s-%s", cacheDir, ver, rOS, rArch)
	bin, err := src.acquire(ctx, rOS, rArch)
	if err != nil {
		return "", err
	}
	sum, err := fileSHA256(bin)
	if err != nil {
		return "", err
	}
	if c.remoteSHA(ctx, dir+"/kran") != sum {
		if err := c.pushBinary(ctx, bin, dir); err != nil {
			return "", fmt.Errorf("could not copy kran %s to %s to prepare its Linux runtime: %v", ver, c.dest, err)
		}
	}
	return dir + "/kran", nil
}
