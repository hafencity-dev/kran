package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

type stateClient struct {
	fakeClient
	st   *proto.State
	jobs []proto.Job
	// trimLeftIncomplete: TrimLeft answers that it removed nothing.
	trimLeftIncomplete bool
	log                string
	got                []string
	// drainErr / drainRes: what SetDrain answers (nil: success as asked).
	drainErr error
	drainRes *proto.DrainResult
}

func (c *stateClient) State(context.Context) (*proto.State, error) { return c.st, nil }
func (c *stateClient) Jobs(context.Context, int) ([]proto.Job, error) {
	return c.jobs, nil
}
func (c *stateClient) Log(_ context.Context, id string, f bool, w io.Writer) error {
	c.got = append(c.got, "log:"+id)
	_, err := io.WriteString(w, c.log)
	return err
}
func (c *stateClient) Cancel(_ context.Context, id string) error {
	c.got = append(c.got, "cancel:"+id)
	return nil
}
func (c *stateClient) SetReserve(_ context.Context, n string, r proto.ReserveRequest) (proto.ReserveResult, error) {
	c.got = append(c.got, "reserve:"+n)
	if c.drainErr != nil {
		return proto.ReserveResult{}, c.drainErr
	}
	res := proto.ReserveResult{Node: n, Reserve: proto.Resources{CPUs: 2, Mem: 8 << 30}}
	if !r.Clear {
		if r.CPUs != nil {
			res.Reserve.CPUs = *r.CPUs
		}
		if r.Mem != nil {
			res.Reserve.Mem = *r.Mem
		}
		res.By = "here"
	}
	return res, nil
}
func (c *stateClient) SetDrain(_ context.Context, n string, on, here bool) (proto.DrainResult, error) {
	verb := map[bool]string{true: "drain", false: "resume"}[on]
	if here {
		verb += "-here"
	}
	c.got = append(c.got, verb+":"+n)
	if c.drainErr != nil {
		return proto.DrainResult{}, c.drainErr
	}
	if c.drainRes != nil {
		return *c.drainRes, nil
	}
	scope := proto.DrainMesh
	if here {
		scope = proto.DrainHere
	}
	return proto.DrainResult{Node: n, Draining: on, Mesh: on && !here, Here: on && here, Scope: scope}, nil
}
func (c *stateClient) Close() error { return nil }

func testApp(cl client.Client) (*App, *bytes.Buffer, *bytes.Buffer) {
	out, errb := &bytes.Buffer{}, &bytes.Buffer{}
	a := &App{Out: out, Err: errb, Env: func() []string { return nil }, In: nil,
		Dial: func(context.Context) (client.Client, error) {
			if cl == nil {
				return nil, client.ErrNoDaemon
			}
			return cl, nil
		},
		Self: func() (string, error) { return "/usr/bin/kran", nil }}
	return a, out, errb
}

func sampleState() *proto.State {
	return &proto.State{
		Self: "gx10",
		Nodes: []proto.NodeState{
			{Self: true, Status: proto.NodeOnline, Accepts: true, Info: proto.NodeInfo{Name: "gx10", CPUs: 20, MemTotal: 119 << 30},
				Free: proto.Resources{CPUs: 18, Mem: 96 << 30}, Running: 1},
			{Status: proto.NodeOnline, Accepts: true, Info: proto.NodeInfo{Name: "devmac", CPUs: 32, MemTotal: 256 << 30},
				Free: proto.Resources{CPUs: 28, Mem: 200 << 30}, Link: proto.LinkInfo{Connected: true, RTTMillis: 3, BandwidthBps: 480 << 20}},
			{Status: proto.NodeOffline, Reason: "ssh: connection refused", Info: proto.NodeInfo{Name: "old"}},
		},
		Jobs: []proto.Job{
			{Spec: proto.JobSpec{ID: "j1", Argv: []string{"go", "test", "./..."}}, State: proto.JobRunning, Node: "devmac", QueuedAt: time.Now().Add(-30 * time.Second)},
			{Spec: proto.JobSpec{ID: "j2", Shell: "make test"}, State: proto.JobQueued, Reason: "needs 6 GiB, devmac has 3.1 GiB free", QueuedAt: time.Now()},
			{Spec: proto.JobSpec{ID: "j0"}, State: proto.JobSucceeded},
		},
		Stats: proto.Stats{JobsToday: 14, OffloadedToday: 9, FallbacksToday: 1, SavedSecondsToday: 125},
	}
}

func TestStatusHuman(t *testing.T) {
	a, out, _ := testApp(&stateClient{st: sampleState()})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 {
		t.Fatal(code)
	}
	s := out.String()
	for _, want := range []string{"gx10 (this machine)", "18 of 20 cpus free", "devmac", "rtt 3 ms", "480.0 MiB/s", "ssh: connection refused",
		"go test ./...", "waiting: needs 6 GiB", "make test", "14 jobs, 9 offloaded", "2m05s saved"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
	if strings.Contains(s, "j0") || strings.Contains(s, "\x1b[") {
		t.Errorf("finished jobs and color codes must not show:\n%s", s)
	}
}

func TestStatusJSONAndNoDaemon(t *testing.T) {
	a, out, _ := testApp(&stateClient{st: sampleState()})
	if code := a.Execute(context.Background(), []string{"status", "--json"}); code != 0 || !strings.Contains(out.String(), `"self": "gx10"`) {
		t.Fatal(code, out.String())
	}
	a, _, errb := testApp(nil)
	if code := a.Execute(context.Background(), []string{"status"}); code != 1 || !strings.Contains(errb.String(), "kran service start") {
		t.Fatal(code, errb.String())
	}
}

func TestCancelResolvesPrefixAndDrain(t *testing.T) {
	cl := &stateClient{jobs: []proto.Job{{Spec: proto.JobSpec{ID: "01abc"}}, {Spec: proto.JobSpec{ID: "01abd"}}, {Spec: proto.JobSpec{ID: "02zzz"}}}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"cancel", "02"}); code != 0 || cl.got[0] != "cancel:02zzz" {
		t.Fatal(code, cl.got, errb.String())
	}
	if code := a.Execute(context.Background(), []string{"cancel", "01"}); code != 1 || !strings.Contains(errb.String(), "matches 2 jobs") {
		t.Fatal(code, errb.String())
	}
	if code := a.Execute(context.Background(), []string{"cancel", "zz9"}); code != 1 || !strings.Contains(errb.String(), "no job matches") {
		t.Fatal(code, errb.String())
	}
	if code := a.Execute(context.Background(), []string{"drain", "devmac"}); code != 0 || cl.got[len(cl.got)-1] != "drain:devmac" || !strings.Contains(out.String(), "kran resume devmac") {
		t.Fatal(code, cl.got)
	}
}

func TestLogsDefaultsToLatest(t *testing.T) {
	now := time.Now()
	cl := &stateClient{log: "hello\n", jobs: []proto.Job{{Spec: proto.JobSpec{ID: "old"}, QueuedAt: now.Add(-time.Hour)}, {Spec: proto.JobSpec{ID: "new"}, QueuedAt: now}}}
	a, out, _ := testApp(cl)
	if code := a.Execute(context.Background(), []string{"logs"}); code != 0 || cl.got[0] != "log:new" || out.String() != "hello\n" {
		t.Fatal(code, cl.got, out.String())
	}
}

// TestLogsSayHowAFailedJobEnded: kran logs repeats kran's word on a job
// that did not succeed (here the OOM killer); a placement rationale or a
// successful job adds nothing.
func TestLogsSayHowAFailedJobEnded(t *testing.T) {
	oom := "the kernel's out-of-memory killer ended a process of the job on gx10: the machine ran out of memory (the job has no memory cap of its own)"
	cl := &stateClient{log: "building\n", jobs: []proto.Job{
		{Spec: proto.JobSpec{ID: "j1"}, State: proto.JobFailed, Reason: oom, PlaceReason: "here (--local)"},
		{Spec: proto.JobSpec{ID: "j2"}, State: proto.JobFailed, Reason: "here (--local)", PlaceReason: "here (--local)"},
		{Spec: proto.JobSpec{ID: "j3"}, State: proto.JobSucceeded, Reason: "here (--local)"},
	}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"logs", "j1"}); code != 0 || out.String() != "building\n" || errb.String() != "kran: "+oom+"\n" {
		t.Fatalf("%d out=%q err=%q", code, out, errb)
	}
	for _, id := range []string{"j2", "j3"} {
		errb.Reset()
		if code := a.Execute(context.Background(), []string{"logs", id}); code != 0 || errb.Len() != 0 {
			t.Errorf("%s: %d err=%q", id, code, errb)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	a, _, errb := testApp(nil)
	for _, args := range [][]string{{"run", "--local", "--remote", "x"}, {"run", "--sh", "a", "b"}, {"status", "--nope"}, {"cancel"}, {"serve"}} {
		errb.Reset()
		if code := a.Execute(context.Background(), args); code != 2 {
			t.Errorf("%v: code %d (%s)", args, code, errb.String())
		}
		if !strings.HasPrefix(errb.String(), "kran: ") {
			t.Errorf("%v: %q", args, errb.String())
		}
	}
}

func TestRunParsingKeepsCommandFlags(t *testing.T) {
	// Flags after the command belong to the command: `kran run go test -v`.
	a, _, _ := testApp(nil)
	a.Env = os.Environ
	cmd := a.runCommand()
	cmd.SetArgs([]string{"-q", "go", "test", "-v", "--", "-x"})
	var got []string
	cmd.RunE = func(c *cobra.Command, args []string) error { got = args; return nil }
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "go test -v -- -x" {
		t.Fatalf("%v", got)
	}
}

func TestUIURL(t *testing.T) {
	tok := func() string { return "sekret" }
	ts := func() string { return "100.64.0.1" }
	for listen, want := range map[string]string{
		"127.0.0.1:7270": "http://127.0.0.1:7270/#token=sekret",
		"localhost:9000": "http://localhost:9000/#token=sekret",
		"tailscale":      "http://100.64.0.1:7270/#token=sekret",
		"0.0.0.0:7270":   "http://0.0.0.0:7270/#token=sekret",
	} {
		got, err := uiURL(listen, tok, ts)
		if err != nil || got != want {
			t.Errorf("%s: %q %v", listen, got, err)
		}
	}
	if _, err := uiURL("", tok, ts); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatal(err)
	}
	if _, err := uiURL("tailscale", tok, func() string { return "" }); err == nil {
		t.Fatal("expected error")
	}
}

func TestTopNeedsHook(t *testing.T) {
	a, _, errb := testApp(&stateClient{})
	if code := a.Execute(context.Background(), []string{"top"}); code != 1 || !strings.Contains(errb.String(), "not available") {
		t.Fatal(code, errb.String())
	}
	called := false
	a.Hooks.Top = func(ctx context.Context, c client.Client) error { called = true; return nil }
	if code := a.Execute(context.Background(), []string{"top"}); code != 0 || !called {
		t.Fatal(code)
	}
	a.Hooks.Top = func(ctx context.Context, c client.Client) error { return errors.New("boom") }
	if code := a.Execute(context.Background(), []string{"top"}); code != 1 {
		t.Fatal(code)
	}
}

func TestColorOnlyOnTTYWithoutNoColor(t *testing.T) {
	if colorAllowed([]string{"NO_COLOR=1"}) || colorAllowed([]string{"TERM=dumb"}) || !colorAllowed([]string{"NO_COLOR="}) {
		t.Fatal("color policy")
	}
	a, _, _ := testApp(nil)
	if a.styleOut().Red("x") != "x" {
		t.Fatal("no color off a tty")
	}
	a.outTTY = true
	a.Env = func() []string { return nil }
	if a.styleOut().Red("x") == "x" {
		t.Fatal("color on a tty")
	}
}

func TestServiceInstallSystemOnLinuxExplains(t *testing.T) {
	if runtimeGOOS() != "linux" {
		t.Skip("linux-only message")
	}
	a, _, errb := testApp(nil)
	if code := a.Execute(context.Background(), []string{"service", "install", "--system"}); code != 2 || !strings.Contains(errb.String(), "enable-linger") {
		t.Fatal(code, errb.String())
	}
}

func TestServiceInstallDryRunChangesNothing(t *testing.T) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("XDG_CONFIG_HOME", d+"/xdg")
	t.Setenv("KRAN_STATE_DIR", d+"/state")
	a, out, _ := testApp(nil)
	if code := a.Execute(context.Background(), []string{"service", "install", "--dry-run"}); code != 0 {
		t.Fatal(code)
	}
	if !strings.Contains(out.String(), "daemon") || !strings.Contains(out.String(), "Dry run: nothing was changed") {
		t.Fatal(out.String())
	}
	if _, err := os.Stat(d + "/xdg"); err == nil {
		t.Fatal("dry run wrote files")
	}
}

func TestNoGUIMessageNamesTheCommand(t *testing.T) {
	for _, want := range []string{"on demand", "kran service install --system", "password"} {
		if !strings.Contains(noGUIMessage, want) {
			t.Errorf("message lacks %q", want)
		}
	}
}

func TestParseKVNames(t *testing.T) {
	if m, err := parseKV([]string{"KRAN_CONFIG_DIR=/a b"}); err != nil || m["KRAN_CONFIG_DIR"] != "/a b" {
		t.Fatal(m, err)
	}
	for _, bad := range []string{"=x", "A;rm -rf ~;B=x", "A B=x", "1A=x"} {
		if _, err := parseKV([]string{bad}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// The token must not travel on the browser's command line (visible to every
// user in ps): kran ui opens a private file that redirects to the URL.
func TestOpenUIKeepsTokenOffTheCommandLine(t *testing.T) {
	url := "http://127.0.0.1:7270/#token=" + strings.Repeat("ab", 32)
	var opened string
	var mode os.FileMode
	var content []byte
	open := func(target string) error {
		opened = target
		st, err := os.Stat(strings.TrimPrefix(target, "file://"))
		if err != nil {
			return err
		}
		mode = st.Mode().Perm()
		content, _ = os.ReadFile(strings.TrimPrefix(target, "file://"))
		return nil
	}
	if err := openUI(url, open, func() {}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(opened, "token") || strings.Contains(opened, "abab") {
		t.Fatalf("token on the command line: %q", opened)
	}
	if mode != 0o600 || !strings.Contains(string(content), url) || !strings.Contains(string(content), "no-referrer") {
		t.Fatalf("mode %v content %s", mode, content)
	}
	if _, err := os.Stat(strings.TrimPrefix(opened, "file://")); !os.IsNotExist(err) {
		t.Fatal("redirect file not removed")
	}
}

// SPEC §9: jobs never run as root, and the daemon runs every job.
func TestDaemonRefusesRoot(t *testing.T) {
	old := getuid
	getuid = func() int { return 0 }
	defer func() { getuid = old }()
	a, _, errb := testApp(nil)
	if code := a.Execute(context.Background(), []string{"daemon"}); code != 1 || !strings.Contains(errb.String(), "--allow-root") {
		t.Fatalf("code %d: %s", code, errb.String())
	}
}

// TestDrainAndResumeSayWhatHappened: `kran drain` / `kran resume` print
// the named machine's state afterwards; a call whose outcome is not what
// was asked (the daemon's 409, or a daemon too old to say) exits 1 with
// the reason, never "accepts jobs again" while it does not (SPEC §6.9).
// kran reserve sends the parts given, says what the machine keeps free,
// refuses a request that says nothing or mixes --clear with a size, and
// exits 1 with the daemon's reason when nothing changed (SPEC §6.13).
func TestReserveCommand(t *testing.T) {
	cl := &stateClient{}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"reserve", "laptop", "--cpus", "4", "--mem", "12G"}); code != 0 || cl.got[len(cl.got)-1] != "reserve:laptop" ||
		!strings.Contains(out.String(), "laptop keeps 4 CPUs and 12.0 GiB free from kran's jobs, for every machine") ||
		!strings.Contains(out.String(), "kran reserve laptop --clear") {
		t.Fatal(code, cl.got, out.String(), errb.String())
	}
	out.Reset()
	if code := a.Execute(context.Background(), []string{"reserve", "laptop", "--clear"}); code != 0 || !strings.Contains(out.String(), "free from kran's jobs again") {
		t.Fatal(code, out.String(), errb.String())
	}
	for _, args := range [][]string{{"reserve", "laptop"}, {"reserve", "laptop", "--clear", "--cpus", "1"}, {"reserve", "laptop", "--mem", "lots"}, {"reserve", "laptop", "--cpus", "-1"}} {
		n := len(cl.got)
		if code := a.Execute(context.Background(), args); code != 2 || len(cl.got) != n {
			t.Errorf("%q: exit %d, sent %v", args, code, cl.got[n:])
		}
	}
	errb.Reset()
	cl.drainErr = &client.APIError{Status: 409, Message: "laptop runs kran 0.1.12, which does not know this yet (…); nothing changed"}
	if code := a.Execute(context.Background(), []string{"reserve", "laptop", "--cpus", "4"}); code != 1 || !strings.Contains(errb.String(), "nothing changed") {
		t.Fatal(code, errb.String())
	}
}

// Trim is the daemon client's trim (an optional part of the interface).
func (c *stateClient) Trim(_ context.Context, node string, req proto.TrimRequest) (proto.TrimResult, error) {
	c.got = append(c.got, fmt.Sprintf("trim:%s:%v", node, req.DryRun))
	if c.drainErr != nil {
		return proto.TrimResult{}, c.drainErr
	}
	return proto.TrimResult{Node: "devmac", DryRun: req.DryRun, JobOuts: 12, JobOutsFreed: 5 << 30, Blobs: 2, BlobsFreed: 3 << 30,
		JobSpoolBound: 5 << 30, SpoolBefore: 19 << 30, SpoolAfter: 5 << 30}, nil
}

// kran trim asks for this machine or --node, passes --dry-run, and says
// what went and how much that freed; a refusal exits 1 with its reason.
func TestTrimCommand(t *testing.T) {
	cl := &stateClient{}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"trim", "--node", "devmac", "--dry-run"}); code != 0 || cl.got[len(cl.got)-1] != "trim:devmac:true" ||
		!strings.Contains(out.String(), "devmac: would remove 0 idle workspaces, 12 job output spools (5.0 GiB)") ||
		!strings.Contains(out.String(), "8.0 GiB freed in all") || !strings.Contains(out.String(), "dry run: nothing was removed") ||
		!strings.Contains(out.String(), "19.0 GiB before, 5.0 GiB after, budget 5.0 GiB") {
		t.Fatal(code, cl.got, out.String(), errb.String())
	}
	out.Reset()
	if code := a.Execute(context.Background(), []string{"trim"}); code != 0 || cl.got[len(cl.got)-1] != "trim::false" || !strings.Contains(out.String(), "devmac: removed ") || strings.Contains(out.String(), "dry run") {
		t.Fatal(code, cl.got, out.String())
	}
	cl.drainErr = &client.APIError{Status: 409, Message: "devmac runs kran 0.1.12, which does not know `kran trim` yet"}
	if code := a.Execute(context.Background(), []string{"trim", "-n", "devmac"}); code != 1 || !strings.Contains(errb.String(), "cannot trim devmac") || !strings.Contains(errb.String(), "does not know") {
		t.Fatal(code, errb.String())
	}
	if code := a.Execute(context.Background(), []string{"trim", "extra"}); code != 2 {
		t.Fatalf("an argument: exit %d", code)
	}
}

func TestDrainAndResumeSayWhatHappened(t *testing.T) {
	cl := &stateClient{}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"drain", "server"}); code != 0 || cl.got[len(cl.got)-1] != "drain:server" ||
		!strings.Contains(out.String(), "server is draining for every machine") || !strings.Contains(out.String(), "kran resume server") {
		t.Fatal(code, cl.got, out.String(), errb.String())
	}
	out.Reset()
	if code := a.Execute(context.Background(), []string{"pause", "--here", "server"}); code != 0 || cl.got[len(cl.got)-1] != "drain-here:server" ||
		!strings.Contains(out.String(), "drained from this machine only") {
		t.Fatal(code, cl.got, out.String())
	}
	out.Reset()
	if code := a.Execute(context.Background(), []string{"resume", "server"}); code != 0 || cl.got[len(cl.got)-1] != "resume:server" ||
		!strings.Contains(out.String(), "server takes jobs again.") {
		t.Fatal(code, cl.got, out.String())
	}

	// The false success is gone: the daemon says it is still draining.
	out.Reset()
	cl.drainErr = &client.APIError{Status: 409, Message: "server could not be asked (server is not connected (gone)); server is still draining itself"}
	if code := a.Execute(context.Background(), []string{"resume", "server"}); code != 1 || out.Len() != 0 ||
		!strings.Contains(errb.String(), "cannot resume server: server could not be asked") || strings.Contains(errb.String(), "takes jobs again") {
		t.Fatal(code, out.String(), errb.String())
	}
	errb.Reset()
	cl.drainErr = &client.APIError{Status: 409, Message: "server runs kran 0.1.12, which does not know this yet (…); drained here only: desktop sends it no new jobs, other machines still do"}
	if code := a.Execute(context.Background(), []string{"drain", "server"}); code != 1 || !strings.Contains(errb.String(), "drained here only") {
		t.Fatal(code, errb.String())
	}

	// A daemon older than the CLI answers without a result.
	errb.Reset()
	cl.drainErr = nil
	cl.drainRes = &proto.DrainResult{Node: "server", Scope: proto.DrainHere, Draining: true, Here: true, Note: client.OlderDaemonDrain}
	if code := a.Execute(context.Background(), []string{"drain", "server"}); code != 1 || !strings.Contains(errb.String(), "from here only") {
		t.Fatal(code, errb.String())
	}
}

// TestStatusMarksMachinesSeenThroughAPeer: a machine this one does not
// link is named with the peer it is seen through (SPEC §6.10).
func TestStatusMarksMachinesSeenThroughAPeer(t *testing.T) {
	st := sampleState()
	st.Nodes = append(st.Nodes,
		proto.NodeState{Info: proto.NodeInfo{Name: "laptop", CPUs: 8, MemTotal: 16 << 30}, Status: proto.NodeOnline, Via: "server",
			Free: proto.Resources{CPUs: 6, Mem: 8 << 30}, Accepts: true, Reason: "seen through server"},
		proto.NodeState{Info: proto.NodeInfo{Name: "spare", CPUs: 8}, Status: proto.NodeOffline, Via: "server", Accepts: true,
			Reason: "not seen: only server links it, and it has not answered since Nov 19 14:03:00"})
	a, out, errb := testApp(&stateClient{st: st})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 {
		t.Fatal(code, errb.String())
	}
	s := out.String()
	for _, want := range []string{"laptop (through server)", "6 of 8 cpus free", "seen through server", "spare (through server)", "not seen: only server links it"} {
		if !strings.Contains(s, want) {
			t.Fatalf("status lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "spare (through server)  offline  0 of") {
		t.Fatalf("a machine not seen shows room:\n%s", s)
	}
}

// TestStatusShowsTheAcceptRule: a machine's accept rule in a few words
// (SPEC §6.11).
func TestStatusShowsTheAcceptRule(t *testing.T) {
	st := sampleState()
	st.Nodes = append(st.Nodes, proto.NodeState{Info: proto.NodeInfo{Name: "laptop", CPUs: 8}, Status: proto.NodeOnline, Accepts: true,
		Link: proto.LinkInfo{Connected: true}, AcceptRule: &proto.AcceptRule{Refuse: []string{"class=ci"}}})
	a, out, errb := testApp(&stateClient{st: st})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 || !strings.Contains(out.String(), "refuses class=ci") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// TestResumeSaysWhoCouldNotTell: a resume names the machines that could
// not say whether they still hold the machine (review A, F3).
func TestResumeSaysWhoCouldNotTell(t *testing.T) {
	cl := &stateClient{drainRes: &proto.DrainResult{Node: "laptop", Scope: proto.DrainMesh, Unknown: []string{"desktop", "server"}}}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"resume", "laptop"}); code != 0 ||
		!strings.Contains(out.String(), "laptop takes jobs again; desktop and server could not say whether they still hold it themselves.") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// TestStatusShowsTheHeldRoom: the room a machine holds back, and what is
// free for other jobs (SPEC §6.12).
func TestStatusShowsTheHeldRoom(t *testing.T) {
	st := sampleState()
	st.Nodes = append(st.Nodes, proto.NodeState{Info: proto.NodeInfo{Name: "server", CPUs: 20, MemTotal: 64 << 30}, Status: proto.NodeOnline, Accepts: true,
		Free: proto.Resources{CPUs: 18, Mem: 40 << 30}, FreeOutsideHold: &proto.Resources{CPUs: 6, Mem: 30 << 30},
		AcceptRule: &proto.AcceptRule{Hold: &proto.AcceptHold{CPUs: 12, Mem: 10 << 30, For: []string{"class=ci"}}}})
	a, out, errb := testApp(&stateClient{st: st})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 || !strings.Contains(out.String(), "12 CPUs, 10.0 GiB held for class=ci (6 cpus, 30.0 GiB free for other jobs)") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// TestStatusShowsBookingsAndReserve: per machine what its jobs booked and
// use, and what it keeps free, with who set it (SPEC §6.3, §6.13).
func TestStatusShowsBookingsAndReserve(t *testing.T) {
	st := sampleState()
	at := time.Date(2026, 11, 19, 14, 3, 0, 0, time.Local)
	st.Nodes = append(st.Nodes, proto.NodeState{Info: proto.NodeInfo{Name: "laptop", CPUs: 12, MemTotal: 48 << 30}, Status: proto.NodeOnline, Accepts: true,
		Free: proto.Resources{CPUs: 4, Mem: 20 << 30}, Allocated: proto.Resources{CPUs: 6, Mem: 12 << 30},
		InUse:   &proto.Resources{CPUs: 1.2, Mem: 3 << 30},
		Reserve: proto.Resources{CPUs: 4, Mem: 12 << 30}, ReserveBy: "desktop", ReserveAt: at})
	a, out, errb := testApp(&stateClient{st: st})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 ||
		!strings.Contains(out.String(), "booked 6 cpus, 12.0 GiB · using 1.2 cpus, 3.0 GiB") ||
		!strings.Contains(out.String(), "keeps 4 cpus, 12.0 GiB free (set from desktop at Nov 19 14:03; kran reserve laptop --clear)") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// TestStatusShowsAskedBookedUsedPerJob: a running job's row says what it
// asked for, what it is booked at and what it uses (SPEC §6.6).
func TestStatusShowsAskedBookedUsedPerJob(t *testing.T) {
	st := sampleState()
	st.Jobs = append(st.Jobs, proto.Job{Spec: proto.JobSpec{ID: "0hpkzzzzzz", Argv: []string{"go", "test", "./..."}, Req: proto.Requirements{Mem: 12 << 30}},
		State: proto.JobRunning, Node: "server", Estimate: proto.Estimate{CPUs: 2, Mem: 3 << 30, Source: "learned, capped by flag"},
		Alloc: proto.Resources{CPUs: 2, Mem: 3 << 30}, Live: &proto.Resources{CPUs: 1, Mem: 1 << 30}})
	a, out, errb := testApp(&stateClient{st: st})
	if code := a.Execute(context.Background(), []string{"status"}); code != 0 || !strings.Contains(out.String(), "asked 2 cpus, 12.0 GiB · booked 2 cpus, 3.0 GiB · using 1 cpus, 1.0 GiB") {
		t.Fatal(code, out.String(), errb.String())
	}
}

// TrimLeft is the daemon client's removal of the containers jobs left.
func (c *stateClient) TrimLeft(_ context.Context, node string, req proto.TrimLeftRequest) (proto.TrimLeftResult, error) {
	c.got = append(c.got, fmt.Sprintf("trim-left:%s:%v:%d", node, req.DryRun, req.OlderThanS))
	if c.drainErr != nil {
		return proto.TrimLeftResult{}, c.drainErr
	}
	r := proto.TrimLeftResult{Node: "lk-land-01", DryRun: req.DryRun, OlderThanS: req.OlderThanS, Containers: []proto.TrimLeftCtr{
		{LeftContainer: proto.LeftContainer{Name: "ooha-api-test-db-test-1", CreatedBy: "0hx8s641dj", EndedS: 388800, Held: 80 << 20}, Removed: true},
		{LeftContainer: proto.LeftContainer{Name: "testpg-dev", CreatedBy: "0hsvwmcsbe", EndedS: 172800}, Why: "kept on purpose (restart policy unless-stopped)"},
	}}
	if c.trimLeftIncomplete {
		r.Incomplete, r.Notes = true, []string{"nothing was removed: what the running jobs' containers use could not be read (deadline)"}
		return r, nil
	}
	if !req.DryRun {
		r.Containers = append(r.Containers, proto.TrimLeftCtr{LeftContainer: proto.LeftContainer{Name: "ooha-net", CreatedBy: "0hxfnb0x7x", EndedS: 371520},
			Refused: true, Why: "the engine could not stop it: permission denied", Manual: "as the account that runs the engine (not root): kill -KILL 61965"})
	}
	return r, nil
}

// kran trim --left-containers asks only for that (never the other trim),
// with --older-than (a day by default) and --dry-run, says per container
// what happened, and exits 1 when the engine refused one; --older-than
// alone is refused; plain kran trim never asks for it.
func TestTrimLeftContainersCommand(t *testing.T) {
	cl := &stateClient{}
	a, out, errb := testApp(cl)
	if code := a.Execute(context.Background(), []string{"trim", "--left-containers", "--dry-run", "-n", "lk-land-01"}); code != 0 || strings.Join(cl.got, ",") != "trim-left:lk-land-01:true:86400" ||
		!strings.Contains(out.String(), "would remove ooha-api-test-db-test-1 (created by job 0hx8s641dj, which ended 4.5 days ago, holds 80.0 MiB)") ||
		!strings.Contains(out.String(), "stays testpg-dev (created by job 0hsvwmcsbe, which ended 2.0 days ago): kept on purpose (restart policy unless-stopped)") ||
		!strings.Contains(out.String(), "lk-land-01: would remove 1 container jobs left whose creator ended over 24 hours ago (80.0 MiB held); 1 stay") ||
		!strings.Contains(out.String(), "dry run: nothing was removed") {
		t.Fatal(code, cl.got, out.String(), errb.String())
	}
	out.Reset()
	cl.got = nil
	if code := a.Execute(context.Background(), []string{"trim", "--left-containers", "--older-than", "72h"}); code != 1 || strings.Join(cl.got, ",") != "trim-left::false:259200" ||
		!strings.Contains(out.String(), "NOT removed ooha-net (created by job 0hxfnb0x7x, which ended 4.3 days ago): the engine could not stop it: permission denied\n    by hand: as the account that runs the engine (not root): kill -KILL 61965") ||
		!strings.Contains(errb.String(), "could not remove 1 container") {
		t.Fatal(code, cl.got, out.String(), errb.String())
	}
	errb.Reset()
	cl.trimLeftIncomplete = true
	if code := a.Execute(context.Background(), []string{"trim", "--left-containers"}); code != 1 || !strings.Contains(errb.String(), "removed nothing: it could not read") {
		t.Fatalf("incomplete: exit %d, %s", code, errb.String())
	}
	cl.trimLeftIncomplete = false
	cl.got = nil
	if code := a.Execute(context.Background(), []string{"trim", "--older-than", "72h"}); code != 2 || len(cl.got) != 0 {
		t.Fatalf("--older-than alone: exit %d, sent %v", code, cl.got)
	}
	if code := a.Execute(context.Background(), []string{"trim"}); code != 0 || strings.Join(cl.got, ",") != "trim::false" {
		t.Fatalf("plain trim: exit %d, sent %v", code, cl.got)
	}
	out.Reset()
	if code := a.Execute(context.Background(), []string{"trim", "--help"}); code != 0 || !strings.Contains(out.String(), proto.LeftUnseen) {
		t.Fatalf("help: %s", out.String())
	}
}
