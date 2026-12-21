package scheduler

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// whyKind classifies why a node cannot take a job, so the queue reason can
// name the binding constraint instead of listing every node.
type whyKind int

const (
	whyPolicy     whyKind = iota // the job's own flags exclude the node; never shown
	whyStatus                    // offline, draining, not accepting, degraded
	whyFailed                    // this job failed to start there before
	whyBreaker                   // repeated start failures
	whyGPU                       // no suitable GPU
	whyCachePause                // a usable runtime waiting for cache maintenance
	whyRuntime                   // no runtime for the job's OS
	whyToolchain                 // missing toolchain
	whyDisk                      // disk floor
	whyIO                        // sustained I/O pressure above the node's limit
	whyNeeds                     // lacks what the job --needs (a refusal of closed loopback ports, a rootless engine)
	whyUnknown                   // node state not known yet
)

type ineligible struct {
	node   string
	kind   whyKind
	reason string // "devmac: draining"
}

// originOnly reports whether the job may run only on the origin.
func (j *sjob) originOnly() bool {
	return j.req.Prefer == proto.PreferLocal || j.req.OriginOnly
}

// policyAllows applies the job's own placement flags to a node.
func (s *sched) policyAllows(j *sjob, node string) bool {
	self := node == s.opts.Origin
	switch {
	case (j.originOnly() || j.originOnlyNow) && !self:
		return false
	case j.req.Prefer == proto.PreferRemote && self:
		return false
	case j.req.Node != "" && j.req.Node != node:
		return false
	case self && j.rejects > 0 && j.noFallback && !j.originOnly():
		return false
	}
	return true
}

// remoteHeld: the job's remote attempts are used up, so the origin takes it
// rather than another remote node, but only until the last backoff ends;
// then every node competes again.
func (s *sched) remoteHeld(j *sjob, now time.Time) bool {
	return j.rejects >= s.opts.MaxRemoteAttempts && now.Before(j.backoffUntil)
}

func (s *sched) originOS() string {
	if e := s.nodes[s.opts.Origin]; e != nil && e.st.Info.OS != "" {
		return e.st.Info.OS
	}
	return ""
}

func (s *sched) gpuWord() string {
	if s.originOS() == "darwin" {
		return "a GPU (NVIDIA, or Apple for macOS jobs)"
	}
	return "an NVIDIA GPU"
}

// gpuMatch: NVIDIA anywhere; an Apple GPU only serves jobs from a Mac
// (they run natively on macOS).
func (s *sched) gpuMatch(e *nodeEntry) bool {
	for _, g := range e.st.Info.GPUs {
		if g.Vendor == "nvidia" || (g.Vendor == "apple" && s.originOS() == "darwin") {
			return true
		}
	}
	return false
}

// ioGateWords says why a node's own gate keeps new jobs off it ("" when it
// does not): its I/O pressure stayed above its limit for the whole window
// (SPEC §6.3). A node that publishes no gate has no limit.
func ioGateWords(g *proto.IOGate) string {
	if g == nil || !g.Above {
		return ""
	}
	return fmt.Sprintf("I/O pressure %s%% above its %s%% limit for %d s", fmtNum(g.Pressure), fmtNum(g.Max), g.WindowSeconds)
}

func (s *sched) breakerReason(e *nodeEntry, now time.Time) string {
	b := e.brk
	if b.fails < breakerThreshold || !now.Before(b.openUntil) {
		return ""
	}
	return fmt.Sprintf("%s: %d failed starts in a row, the machine's own (last: %s); tried again at %s (in %s)",
		e.st.Info.Name, b.fails, b.lastErr, b.openUntil.UTC().Format("15:04:05Z"), fmtDur(b.openUntil.Sub(now).Seconds()))
}

// eligible returns the runtimes of v that may run j, or why none may.
func (s *sched) eligible(j *sjob, v *nodeView, now time.Time) ([]rtView, *ineligible) {
	name := v.name
	st := v.e.st
	no := func(k whyKind, format string, args ...any) ([]rtView, *ineligible) {
		return nil, &ineligible{node: name, kind: k, reason: name + ": " + fmt.Sprintf(format, args...)}
	}
	if j.originOnlyNow && !v.self {
		return no(whyFailed, "not tried: the job's start failed on this machine (%s)", j.originFailure)
	}
	if !s.policyAllows(j, name) {
		return no(whyPolicy, "excluded by the job's flags")
	}
	fallback := v.self && j.rejects > 0
	if v.self {
		if st.Info.CPUs == 0 && st.Info.MemTotal == 0 {
			return no(whyUnknown, "this machine's resources are not known yet")
		}
		if st.Status == proto.NodeDraining && !j.originOnly() && !fallback && j.req.Node != name {
			return no(whyStatus, "draining")
		}
	} else {
		switch st.Status {
		case proto.NodeOffline:
			if st.Reason != "" {
				return no(whyStatus, "offline (%s)", st.Reason)
			}
			return no(whyStatus, "offline")
		case proto.NodeDraining:
			return no(whyStatus, "draining")
		case proto.NodeDegraded:
			if st.Reason != "" {
				return no(whyStatus, "%s", strings.TrimPrefix(st.Reason, name+": "))
			}
			return no(whyStatus, "degraded")
		}
		if !st.Accepts {
			return no(whyStatus, "not accepting jobs (accept.enabled is off there)")
		}
		if why := st.AcceptRule.Refuses(name, j.accept); why != "" {
			// The machine does not take this job: it is simply not
			// considered (refusedEverywhere fails a job that may run
			// nowhere else).
			return nil, &ineligible{node: name, kind: whyPolicy, reason: why}
		}
		if st.Info.CPUs == 0 && st.Info.MemTotal == 0 {
			return no(whyUnknown, "resources not known yet")
		}
	}
	if w := ioGateWords(st.IOGate); w != "" && !v.self && !inHoldClass(st, j.accept) {
		// Running jobs are never touched; only a new one waits. The
		// origin's own machine is where its own jobs run anyway, and so
		// never leaves one waiting forever on its own gate (the gate
		// guards a node against other origins' jobs, at Admit); the
		// node's hold class is what keeps the pressure up and holds its
		// room regardless.
		return no(whyIO, "%s", w)
	}
	if x := j.excluded[name]; x != nil && x.active(now) {
		if x.busy {
			return no(whyFailed, "busy (%s); tried again in %s",
				x.msg, fmtDur(x.until.Sub(now).Seconds()))
		}
		return no(whyFailed, "failed to start this job (%s); backed off for %s, tried again in %s",
			x.msg, fmtDur(x.wait.Seconds()), fmtDur(x.until.Sub(now).Seconds()))
	}
	if !v.self && s.remoteHeld(j, now) {
		return no(whyFailed, "%d remote starts failed for this job; remote nodes are tried again in %s",
			j.rejects, fmtDur(j.backoffUntil.Sub(now).Seconds()))
	}
	if !v.self {
		if r := s.breakerReason(v.e, now); r != "" {
			return nil, &ineligible{node: name, kind: whyBreaker, reason: r}
		}
		// The job's own working tree failed to start there: it waits or
		// goes elsewhere; the node stays for every other tree. A job of the
		// node's hold class is not held back by its tree (the held room is
		// for it), only by the node's own failures above.
		if b := s.treeBrk[j.root+"\x00"+name]; b != nil && b.fails >= breakerThreshold && now.Before(b.openUntil) && !inHoldClass(st, j.accept) {
			return nil, &ineligible{node: name, kind: whyBreaker, reason: fmt.Sprintf(
				"%s: %d starts of this working tree (%s) failed there in a row (last: %s); its jobs try %s again at %s (in %s)",
				name, b.fails, j.root, b.lastErr, name, b.openUntil.UTC().Format("15:04:05Z"), fmtDur(b.openUntil.Sub(now).Seconds()))}
		}
	}
	if j.req.GPU && !s.gpuMatch(v.e) {
		return no(whyGPU, "no %s", strings.TrimPrefix(strings.TrimPrefix(s.gpuWord(), "a "), "an "))
	}
	if ok, words := s.needsMetWhy(j, name); !ok {
		return no(whyNeeds, "%s", words)
	}

	// Runtimes: the job's OS policy, then toolchains.
	want := s.originOS()
	osAny := j.req.OS == proto.OSAny
	var byOS []rtView
	var unavailable []rtView
	for _, rv := range v.rts {
		if !osAny && want != "" && rv.rt.OS != want {
			continue
		}
		if j.req.GPU && rv.rt.Kind == proto.RuntimeContainer && !s.hasNvidia(v.e) {
			continue // an Apple GPU is not reachable from a Linux container
		}
		if j.req.Has(proto.NeedRootlessEngine) && rv.rt.Kind != proto.RuntimeContainer {
			continue // the class is a container of kran's (SPEC §6.15)
		}
		if !rv.usable(st, j.accept) {
			unavailable = append(unavailable, rv)
			continue
		}
		byOS = append(byOS, rv)
	}
	if len(byOS) == 0 {
		osName := want
		if j.req.Has(proto.NeedRootlessEngine) && len(unavailable) == 0 {
			return no(whyRuntime, "no container runtime (--needs rootless-engine runs only in kran's Linux container)")
		}
		if osName == "" || osAny {
			osName = "usable"
		}
		for _, u := range unavailable {
			if u.paused {
				return no(whyCachePause, "%s", u.rt.Reason)
			}
		}
		for _, u := range unavailable {
			if u.rt.Problem != nil && u.rt.Reason != "" {
				// The node's own defect, with its fix: say it once, by name.
				return no(whyRuntime, "cannot run container jobs: %s", u.rt.Reason)
			}
		}
		if len(unavailable) > 0 && unavailable[0].rt.Reason != "" {
			return no(whyRuntime, "no %s runtime (%s)", osName, unavailable[0].rt.Reason)
		}
		if len(unavailable) > 0 {
			return no(whyRuntime, "no %s runtime (%s runtime unavailable)", osName, unavailable[0].rt.Kind)
		}
		return no(whyRuntime, "no %s runtime", osName)
	}
	var ok []rtView
	missing := ""
	for _, rv := range byOS {
		if v.self {
			ok = append(ok, rv) // the user's own machine is what they would use anyway
			continue
		}
		if m := missingToolchain(rv.rt, j.req.Toolchains); m != "" {
			if missing == "" {
				missing = m
			}
			continue
		}
		ok = append(ok, rv)
	}
	if len(ok) == 0 {
		return no(whyToolchain, "missing toolchain %s", missing)
	}
	if !v.self {
		m := st.Metrics
		floor := proto.DiskFloor(st.Info.DiskTotal)
		if !m.Time.IsZero() && m.DiskFree > 0 && m.DiskFree < floor {
			return no(whyDisk, "disk almost full (%s free)", fmtBytes(m.DiskFree))
		}
		// A runtime with a disk of its own (a Mac's Linux VM) is judged by
		// that disk too (SPEC §6.3): the host's free space says nothing
		// about it.
		kept := ok[:0:0]
		var short *diskBound
		for _, rv := range ok {
			if b := runtimeDisk(st, rv.rt.Kind); b.short {
				short = &b
				continue
			}
			kept = append(kept, rv)
		}
		if len(kept) == 0 && short != nil {
			return no(whyDisk, "%s", runtimeDiskReason(st, ok[0].rt, *short))
		}
		ok = kept
		// Origin↔target parity (SPEC §6.3, "the first reading"): skip remote
		// runtimes whose daemon has not read its host/VM memory yet instead
		// of placing there only to bounce off Admit with busy.
		kept = ok[:0:0]
		unreadWhy := ""
		for _, rv := range ok {
			if why := firstReadingBusy(st, rv, now); why != "" {
				if unreadWhy == "" {
					unreadWhy = why
				}
				continue
			}
			kept = append(kept, rv)
		}
		if len(kept) == 0 && unreadWhy != "" {
			return no(whyStatus, "%s", unreadWhy)
		}
		ok = kept
	}
	// Prefer native over container when both may run the job.
	sort.SliceStable(ok, func(a, b int) bool {
		return ok[a].rt.Kind == proto.RuntimeNative && ok[b].rt.Kind != proto.RuntimeNative
	})
	return ok, nil
}

// loopbackNeedWords is why a machine whose closed 127.0.0.1 ports do not
// refuse is skipped for a job that needs a refusal, after "<machine>: ".
const loopbackNeedWords = "closed 127.0.0.1 ports do not refuse there (--needs loopback-refusal)"

// needsMet reports whether the machine offers what the job --needs, as far
// as its last reading says (SPEC §6.3).
func (s *sched) needsMet(j *sjob, name string) bool {
	ok, _ := s.needsMetWhy(j, name)
	return ok
}

// needsMetWhy is needsMet with why not, after "<machine>: ". Each need
// has its own rule for a machine without a reading:
//   - loopback-refusal (§6.14): only a reading of "hangs" fails it; a
//     machine not read yet, or an older one that does not read it, is
//     placed on as before.
//   - rootless-engine (§6.15): only a reading of "ok" passes; none (an
//     older node, one whose owner did not opt in), "blocked" and
//     "unknown" fail it, and so does the origin's own machine: a job
//     there runs as the caller's process, never in kran's container.
func (s *sched) needsMetWhy(j *sjob, name string) (bool, string) {
	e := s.nodes[name]
	if j.req.NeedsLoopbackRefusal() && e != nil && !e.st.LoopbackRefusal.RefusesClosedPorts() {
		return false, loopbackNeedWords
	}
	if j.req.Has(proto.NeedRootlessEngine) {
		if ok, words := s.rootlessOffered(name); !ok {
			return false, words
		}
	}
	return true, ""
}

// rootlessOffered applies NeedRootlessEngine to one machine.
func (s *sched) rootlessOffered(name string) (bool, string) {
	if name == s.opts.Origin {
		return false, "kran runs a job on its own machine as the caller's process, not in its container (--needs rootless-engine)"
	}
	e := s.nodes[name]
	if e == nil {
		return false, "not known (--needs rootless-engine)"
	}
	r := e.st.RootlessEngine
	switch {
	case r.Offers():
		return true, ""
	case r == nil:
		return false, "does not offer a rootless container engine to jobs (--needs rootless-engine; its owner has not opted in, or it runs an older kran)"
	default:
		return false, r.Words() + " (--needs rootless-engine)"
	}
}

// rootlessMayOffer: the machine offers NeedRootlessEngine, or may soon:
// it opted in and has not read it yet, or its state is not known yet (a
// machine not connected since this daemon started). A job waits for such
// a machine as for any other; it is placed there only on "ok".
func (s *sched) rootlessMayOffer(name string) bool {
	if name == s.opts.Origin {
		return false
	}
	e := s.nodes[name]
	if e == nil {
		return false
	}
	st := e.st
	return st.RootlessEngine.Offers() || st.RootlessEngine.Pending() || (st.Info.CPUs == 0 && st.Info.MemTotal == 0)
}

// needsNowhere says why a job that --needs something can run nowhere, and
// for loopback-refusal the machines that read "hangs" (the daemon reads
// them once more before it gives the job up). "" while any machine its
// flags allow may still offer every need (the job may wait for it as for
// any machine).
func (s *sched) needsNowhere(j *sjob) (string, []string) {
	if j.req.NeedsLoopbackRefusal() {
		if why, hang := s.loopbackNowhere(j); why != "" {
			return why, hang
		}
	}
	if j.req.Has(proto.NeedRootlessEngine) {
		return s.rootlessNowhere(j), nil
	}
	return "", nil
}

// loopbackNowhere: every machine the job's flags allow reads "hangs".
func (s *sched) loopbackNowhere(j *sjob) (string, []string) {
	var hang []string
	for _, name := range s.nodeNames() {
		if !s.policyAllows(j, name) {
			continue
		}
		if e := s.nodes[name]; e == nil || e.st.LoopbackRefusal.RefusesClosedPorts() {
			return "", nil
		}
		hang = append(hang, name)
	}
	if len(hang) == 0 {
		return "", nil
	}
	which := "the only machine"
	if len(hang) > 1 {
		which = "the only machines"
	}
	return fmt.Sprintf("closed 127.0.0.1 ports do not refuse on %s, %s the job's flags allow, and --needs loopback-refusal keeps it off such a machine",
		strings.Join(hang, ", "), which), hang
}

// rootlessNowhere: no machine the job's flags allow offers a rootless
// engine or may soon (SPEC §6.15); each is named with why.
func (s *sched) rootlessNowhere(j *sjob) string {
	var why []string
	for _, name := range s.nodeNames() {
		if !s.policyAllows(j, name) {
			continue
		}
		if s.rootlessMayOffer(name) {
			return ""
		}
		_, w := s.rootlessOffered(name)
		why = append(why, name+": "+strings.TrimSuffix(w, " (--needs rootless-engine)"))
	}
	if len(why) == 0 {
		return "no machine the job's flags allow offers --needs rootless-engine"
	}
	return "no machine the job's flags allow offers --needs rootless-engine (" + strings.Join(why, "; ") + ")"
}

func (s *sched) hasNvidia(e *nodeEntry) bool {
	for _, g := range e.st.Info.GPUs {
		if g.Vendor == "nvidia" {
			return true
		}
	}
	return false
}

// missingToolchain returns "tool@version" for the first pinned toolchain the
// runtime cannot provide, or "". The container runtime installs any
// toolchain through mise; Go fetches its own toolchain (GOTOOLCHAIN=auto);
// a native runtime with mise can install the rest. A runtime that reports
// no toolchains at all is assumed capable (not probed yet).
func missingToolchain(rt proto.Runtime, need map[string]string) string {
	if len(need) == 0 || rt.Kind == proto.RuntimeContainer || rt.Toolchains == nil {
		return ""
	}
	if rt.Toolchains["mise"] != "" {
		return ""
	}
	tools := make([]string, 0, len(need))
	for t := range need {
		tools = append(tools, t)
	}
	sort.Strings(tools)
	for _, tool := range tools {
		want := need[tool]
		have := rt.Toolchains[tool]
		if tool == "go" && have != "" {
			continue
		}
		if have == "" || !versionSatisfies(have, want) {
			if want == "" {
				return tool
			}
			return tool + "@" + want
		}
	}
	return ""
}

// versionSatisfies checks an installed version against a pin: "24" or
// "24.8" match by prefix components; ">=20", "^20.1", "~20.1" and "20.x" are
// understood loosely; anything else is accepted.
func versionSatisfies(have, want string) bool {
	want = strings.TrimSpace(want)
	if want == "" || want == "*" || want == "latest" || want == "lts" {
		return true
	}
	hv := versionParts(have)
	if len(hv) == 0 {
		return false
	}
	op := ""
	for _, p := range []string{">=", "^", "~", ">", "="} {
		if strings.HasPrefix(want, p) {
			op, want = p, strings.TrimSpace(strings.TrimPrefix(want, p))
			break
		}
	}
	wv := versionParts(strings.TrimSuffix(strings.TrimSuffix(want, ".x"), ".*"))
	if len(wv) == 0 {
		return true
	}
	cmp := func(n int) int {
		for i := 0; i < n && i < len(wv); i++ {
			h := 0
			if i < len(hv) {
				h = hv[i]
			}
			if h != wv[i] {
				if h < wv[i] {
					return -1
				}
				return 1
			}
		}
		return 0
	}
	switch op {
	case ">=":
		return cmp(len(wv)) >= 0
	case ">":
		return cmp(len(wv)) > 0
	case "^":
		return hv[0] == wv[0] && cmp(len(wv)) >= 0
	case "~":
		return cmp(min(2, len(wv))) == 0 && cmp(len(wv)) >= 0
	}
	return cmp(len(wv)) == 0
}

func versionParts(v string) []int {
	v = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(v), "v"), "go")
	var out []int
	for _, p := range strings.Split(v, ".") {
		end := 0
		for end < len(p) && p[end] >= '0' && p[end] <= '9' {
			end++
		}
		if end == 0 {
			break
		}
		n, _ := strconv.Atoi(p[:end])
		out = append(out, n)
		if end < len(p) {
			break // "1.25rc1"
		}
	}
	return out
}

// refusedEverywhere returns why j can run nowhere when every machine its
// flags allow is another machine whose accept rule refuses it (SPEC
// §6.11): a job pinned to such a machine, or a --remote job. "" while any
// allowed machine may take it, or its rule is not known yet (it has not
// reported: the job waits for it as for any machine).
func (s *sched) refusedEverywhere(j *sjob) string {
	var why []string
	for _, name := range s.nodeNames() {
		if !s.policyAllows(j, name) {
			continue
		}
		e := s.nodes[name]
		if name == s.opts.Origin || e == nil || e.st.Info.CPUs == 0 && e.st.Info.MemTotal == 0 {
			return ""
		}
		w := e.st.AcceptRule.Refuses(name, j.accept)
		if w == "" {
			return ""
		}
		why = append(why, w)
	}
	if len(why) == 0 {
		return ""
	}
	out := strings.Join(why, "; ")
	switch {
	case j.req.Node != "":
		out += "; run it without -n " + j.req.Node + " or on another machine"
	case j.req.Prefer == proto.PreferRemote:
		out += "; no other machine takes it (rerun without --remote to run it here)"
	}
	return out
}
