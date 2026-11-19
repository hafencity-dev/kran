package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/proto"
)

// What a machine takes from other machines (SPEC §6.11).

const ciLabel = "class=ci"

// acceptCluster: a (origin) and b with rule (and the others named, plain);
// real schedulers unless fake.
func acceptCluster(t *testing.T, rule proto.AcceptRule, fake bool, others ...string) (*cluster, *testNode, *testNode) {
	c := newCluster(t, append([]string{"a", "b"}, others...)...)
	a, b := c.nodes["a"], c.nodes["b"]
	for _, o := range others {
		c.nodes[o].real = !fake
		c.nodes[o].start()
	}
	b.cfg.Accept.Rule = rule
	b.logs = &logCapture{}
	// b's own admission is always the real scheduler's; with fake, a's
	// placement ignores b's rule (an older or misbehaving origin).
	b.real = true
	if fake {
		a.place = preferRemote("b")
	} else {
		a.real = true
	}
	b.start()
	a.start()
	for _, o := range others {
		waitFor(t, 10*time.Second, o+" online at a", func() bool { return viewOf(a, o).Status == proto.NodeOnline && viewOf(a, o).Info.CPUs > 0 })
	}
	waitFor(t, 10*time.Second, "b online at a with its rule", func() bool {
		ns := viewOf(a, "b")
		return ns.Status == proto.NodeOnline && ns.Info.CPUs > 0 && (rule.Empty() || ns.AcceptRule != nil)
	})
	return c, a, b
}

// failure is why a job did not run: the session's error, or kran's own
// exit (125, --remote) with its reason; "" when the command ran.
func failure(res *cliResult, err error) string {
	switch {
	case err != nil:
		return err.Error()
	case res != nil && res.exit != nil && res.exit.Code == proto.ExitInfra && res.out() == "":
		return res.exit.Reason
	}
	return ""
}

func labelled(spec proto.JobSpec) proto.JobSpec {
	spec.Labels = map[string]string{"class": "ci", "step": "lint"}
	return spec
}

// TestAcceptRuleKeepsTheSchedulerAway: b refuses jobs labelled
// class=ci, c takes anything. a's scheduler never sends one to b (b
// never sees an admission to refuse): labelled --remote jobs run on c, an
// auto one here or on c; an unlabelled job pinned to b runs there. The
// status carries the rule.
func TestAcceptRuleKeepsTheSchedulerAway(t *testing.T) {
	_, a, b := acceptCluster(t, proto.AcceptRule{Refuse: []string{ciLabel}}, false, "c")
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()

	for i := 0; i < 3; i++ {
		spec := labelled(shSpec(ws, "echo ran"))
		spec.Req.Prefer = proto.PreferRemote
		res, err := runCLI(ctx, a.sock(), spec, cliOpts{})
		if err != nil || res.exit == nil || res.exit.Node != "c" {
			t.Fatalf("labelled --remote #%d: %v %+v", i, err, res)
		}
	}
	if n := b.logs.count("accept: refused"); n != 0 {
		t.Fatalf("b had to refuse %d jobs: a's scheduler sent them\n%s", n, b.logs.all())
	}
	res, err := runCLI(ctx, a.sock(), labelled(shSpec(ws, "echo here")), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node == "b" || res.out() != "here\n" {
		t.Fatalf("auto labelled: %v %+v", err, res)
	}
	if n := b.logs.count("accept: refused"); n != 0 {
		t.Fatalf("b had to refuse %d jobs\n%s", n, b.logs.all())
	}
	spec := shSpec(ws, "echo there")
	spec.Req.Node = "b"
	res, err = runCLI(ctx, a.sock(), spec, cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node != "b" {
		t.Fatalf("unlabelled -n b: %v %+v", err, res)
	}
	if n := b.logs.count("accept: refused"); n != 0 {
		t.Fatalf("b had to refuse %d jobs: a's scheduler sent them\n%s", n, b.logs.all())
	}
	if r := viewOf(a, "b").AcceptRule; r == nil || r.Summary() != "refuses class=ci" {
		t.Fatalf("a's view of b's rule: %+v", r)
	}
}

// TestAcceptRuleNamedJobFailsWithItsSentence: a job pinned to b that b
// refuses fails at once and says why; one b takes runs there.
func TestAcceptRuleNamedJobFailsWithItsSentence(t *testing.T) {
	_, a, _ := acceptCluster(t, proto.AcceptRule{Refuse: []string{ciLabel}}, false)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := labelled(shSpec(ws, "echo should-not-run"))
	spec.Req.Node = "b"
	_, err := runCLI(ctx, a.sock(), spec, cliOpts{})
	want := "b does not take jobs with class=ci (its accept.refuse); run it without -n b or on another machine"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("pinned labelled: %v", err)
	}
	spec = shSpec(ws, "echo there")
	spec.Req.Node = "b"
	if res, err := runCLI(ctx, a.sock(), spec, cliOpts{}); err != nil || res.exit == nil || res.exit.Node != "b" {
		t.Fatalf("pinned unlabelled: %v %+v", err, res)
	}
}

// TestAcceptRulePinnedOnly: b takes only jobs that name it.
func TestAcceptRulePinnedOnly(t *testing.T) {
	_, a, _ := acceptCluster(t, proto.AcceptRule{PinnedOnly: true}, false)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := shSpec(ws, "echo should-not-run")
	spec.Req.Prefer = proto.PreferRemote
	if why := failure(runCLI(ctx, a.sock(), spec, cliOpts{})); !strings.Contains(why, "b takes only jobs that name it (kran run -n b; its accept.pinned_only)") {
		t.Fatalf("--remote not named: %s", why)
	}
	spec = shSpec(ws, "echo named")
	spec.Req.Node = "b"
	if res, err := runCLI(ctx, a.sock(), spec, cliOpts{}); err != nil || res.exit == nil || res.exit.Node != "b" || res.out() != "named\n" {
		t.Fatalf("named: %v %+v", err, res)
	}
}

// TestAcceptRuleHoldsWhenTheSchedulerDoesNot: an origin whose scheduler
// ignores b's rule (a fake one, as an older or misbehaving kran) sends a
// labelled job there: b refuses it ("refused"), and the job runs here.
func TestAcceptRuleHoldsWhenTheSchedulerDoesNot(t *testing.T) {
	_, a, b := acceptCluster(t, proto.AcceptRule{Refuse: []string{ciLabel}}, true)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), labelled(shSpec(ws, "echo ran")), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node == "b" || res.out() != "ran\n" {
		t.Fatalf("labelled job sent to b: %v %+v", err, res)
	}
	if b.logs.count("accept: refused") == 0 {
		t.Fatalf("b did not refuse:\n%s", b.logs.all())
	}
	// The same origin's unlabelled job runs on b.
	res, err = runCLI(ctx, a.sock(), shSpec(ws, "echo there"), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node != "b" {
		t.Fatalf("unlabelled: %v %+v", err, res)
	}
}

// TestAcceptRuleOlderOriginIsRefusedWhenTheRuleNeedsLabels: an admit
// without the job's labels and pin (an older origin) is refused by a rule
// that needs them, with what to do; a rule on owners alone judges it.
func TestAcceptRuleOlderOriginIsRefusedWhenTheRuleNeedsLabels(t *testing.T) {
	c, a, b := acceptCluster(t, proto.AcceptRule{Refuse: []string{ciLabel}}, false)
	_ = c
	sess, err := a.daemon().peers.session("b")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	body := admitBody{Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}, Runtime: proto.RuntimeNative,
		Owner: proto.Owner{Kind: proto.OwnerHuman, ID: "t"}}
	err = peerOneShot(ctx, sess, proto.PeerAdmit, "t0lder00001", body, nil)
	if peerCode(err) != codeRefused || !strings.Contains(err.Error(), "cannot tell whether this is one: a runs an older kran") {
		t.Fatalf("admit without facts: %v", err)
	}
	body.Facts = true
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, "t0lder00002", body, nil); err != nil {
		t.Fatalf("admit with facts, no label: %v", err)
	}
	peerOneShot(ctx, sess, proto.PeerJobCancel, "t0lder00002", nil, nil)
	body.Labels = map[string]string{"class": "ci"}
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, "t0lder00003", body, nil); peerCode(err) != codeRefused {
		t.Fatalf("admit with the refused label: %v", err)
	}

	// Owners are judged without facts.
	b.stop()
	b.cfg.Accept.Rule = proto.AcceptRule{Refuse: []string{"owner:ci"}}
	b.start()
	waitFor(t, 10*time.Second, "b back", func() bool { return viewOf(a, "b").Status == proto.NodeOnline })
	sess, err = a.daemon().peers.session("b")
	if err != nil {
		t.Fatal(err)
	}
	body = admitBody{Origin: "a", Alloc: proto.Resources{CPUs: 1, Mem: 1 << 30}, Runtime: proto.RuntimeNative,
		Owner: proto.Owner{Kind: proto.OwnerHuman, ID: "t"}}
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, "t0lder00004", body, nil); err != nil {
		t.Fatalf("owner rule, human owner, no facts: %v", err)
	}
	peerOneShot(ctx, sess, proto.PeerJobCancel, "t0lder00004", nil, nil)
	body.Owner = proto.Owner{Kind: proto.OwnerCI, ID: "build"}
	if err := peerOneShot(ctx, sess, proto.PeerAdmit, "t0lder00005", body, nil); peerCode(err) != codeRefused || !strings.Contains(err.Error(), "does not take jobs with owner:ci") {
		t.Fatalf("owner rule, ci owner: %v", err)
	}
}

// TestAcceptRuleRemoteOnlyToRefusersFailsAtOnce: a --remote job whose
// only other machine refuses it fails at once with that machine's
// sentence, instead of waiting for it.
func TestAcceptRuleRemoteOnlyToRefusersFailsAtOnce(t *testing.T) {
	_, a, b := acceptCluster(t, proto.AcceptRule{Refuse: []string{ciLabel}}, false)
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	spec := labelled(shSpec(ws, "echo should-not-run"))
	spec.Req.Prefer = proto.PreferRemote
	why := failure(runCLI(ctx, a.sock(), spec, cliOpts{}))
	if !strings.Contains(why, "b does not take jobs with class=ci (its accept.refuse)") || !strings.Contains(why, "no other machine takes it") {
		t.Fatalf("--remote labelled: %s", why)
	}
	if n := b.logs.count("accept: refused"); n != 0 {
		t.Fatalf("b had to refuse %d jobs\n%s", n, b.logs.all())
	}
}

// TestAcceptRuleRefusedAtJobStart: an origin whose admit hides the job's
// labels (b admits it) is caught at job.start, from the spec the job runs
// with: b refuses before anything starts, and the job runs elsewhere.
func TestAcceptRuleRefusedAtJobStart(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	b.cfg.Accept.Rule = proto.AcceptRule{Refuse: []string{ciLabel}}
	b.logs = &logCapture{}
	b.real = true
	a.place = preferRemote("b")
	a.admitHidesLabels = true
	b.start()
	a.start()
	waitFor(t, 10*time.Second, "b online at a", func() bool { return viewOf(a, "b").Status == proto.NodeOnline })
	ws := workspaceDir(t, map[string]string{"f": "x"})
	ctx, cancel := testContext(30 * time.Second)
	defer cancel()
	res, err := runCLI(ctx, a.sock(), labelled(shSpec(ws, "echo ran")), cliOpts{})
	if err != nil || res.exit == nil || res.exit.Node == "b" || res.out() != "ran\n" {
		t.Fatalf("labelled job: %v %+v", err, res)
	}
	if b.logs.count("accept: refused job") == 0 || b.logs.count("at its start") == 0 || b.logs.count("at admission") != 0 {
		t.Fatalf("b's log:\n%s", b.logs.all())
	}
}
