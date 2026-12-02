package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hafencity-dev/kran/internal/client"
	"github.com/hafencity-dev/kran/internal/proto"
)

// cancelIfQueuedVia asks the daemon on sock for `kran cancel --if-queued id`.
func cancelIfQueuedVia(t testing.TB, sock, id string) (proto.CancelResult, error) {
	t.Helper()
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, sock)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	return cl.CancelIfQueued(ctx, id)
}

func testSpool(t *testing.T) *spool {
	t.Helper()
	sp, err := openSpool(filepath.Join(t.TempDir(), "spool"))
	if err != nil {
		t.Fatal(err)
	}
	return sp
}

type exitOutcome struct {
	res *cliResult
	err error
}

func runInBackground(sock string, spec proto.JobSpec) <-chan exitOutcome {
	ch := make(chan exitOutcome, 1)
	go func() {
		ctx, cancel := testContext(30 * time.Second)
		defer cancel()
		res, err := runCLI(ctx, sock, spec, cliOpts{})
		ch <- exitOutcome{res, err}
	}()
	return ch
}

func awaitOutcome(t *testing.T, ch <-chan exitOutcome) *cliResult {
	t.Helper()
	select {
	case o := <-ch:
		if o.err != nil {
			t.Fatal(o.err)
		}
		return o.res
	case <-time.After(waitCeiling):
		t.Fatal("the job did not end")
	}
	return nil
}

// A job waiting in the queue is canceled, never placed anywhere, and ends
// canceled.
func TestCancelIfQueuedCancelsAQueuedJob(t *testing.T) {
	c := newCluster(t, "a", "b")
	a := c.nodes["a"]
	a.place = preferRemote("b") // b never starts: the job waits
	a.start()
	ws := workspaceDir(t, map[string]string{"x": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	var got proto.CancelResult
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "true"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameNotice && got.State == "" {
				id := r.jobID
				if id == "" {
					var n proto.Notice
					jsonUnmarshal(p, &n)
					id = n.JobID
				}
				var err error
				if got, err = cancelIfQueuedVia(t, a.sock(), id); err != nil {
					return err
				}
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Canceled || got.State != "queued" {
		t.Fatalf("answer %+v", got)
	}
	if res.exit == nil || res.exit.State != proto.JobCanceled || len(res.decisions) != 0 {
		t.Fatalf("exit %+v decisions %+v", res.exit, res.decisions)
	}
	j := storedJob(t, a, res.jobID)
	if j.State != proto.JobCanceled || !j.PlacedAt.IsZero() {
		t.Fatalf("stored job: state %s placed at %v", j.State, j.PlacedAt)
	}
	if n := len(a.scheduler().Snapshot().Queue); n != 0 {
		t.Fatalf("queue not empty: %d", n)
	}
}

// A running job (on another node) is not touched.
func TestCancelIfQueuedLeavesARunningJobAlone(t *testing.T) {
	c := newCluster(t, "a", "b")
	a, b := c.nodes["a"], c.nodes["b"]
	a.place = preferRemote("b")
	b.start()
	a.start()
	c.waitOnline("a", "b")
	ws := workspaceDir(t, map[string]string{"x": "x"})
	ctx, cancel := testContext(20 * time.Second)
	defer cancel()
	var got proto.CancelResult
	var requested bool
	res, err := runCLI(ctx, a.sock(), shSpec(ws, "echo ready; sleep 0.3"), cliOpts{
		hook: func(rs client.RunSession, ft proto.FrameType, p []byte, r *cliResult) error {
			if ft == proto.FrameStdout && got.State == "" {
				waitFor(t, 3*time.Second, "the job runs", func() bool { return a.daemon().jobs.get(r.jobID).snapshot().State == proto.JobRunning })
				var err error
				if got, err = cancelIfQueuedVia(t, a.sock(), r.jobID); err != nil {
					return err
				}
				requested, _, _ = a.daemon().jobs.get(r.jobID).canceled()
			}
			return nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Canceled || got.State != string(proto.JobRunning) || requested {
		t.Fatalf("answer %+v, cancel requested: %v", got, requested)
	}
	if res.exit == nil || res.exit.Code != 0 || res.exit.State != proto.JobSucceeded {
		t.Fatalf("the job did not run to its end: %+v", res.exit)
	}
}

// Each state a job is in once a node was chosen for it, and the ended states,
// leave it untouched; the answer names the state; an unknown job is a 404.
func TestCancelIfQueuedLeavesEveryStartedStateAlone(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	type tc struct {
		name  string
		job   proto.Job
		mark  func(e *jobEntry)
		state string
	}
	cases := []tc{
		{name: "placed", job: proto.Job{State: proto.JobQueued}, mark: func(e *jobEntry) { e.placed = true }, state: proto.CancelStatePlaced},
		{name: "accepted", job: proto.Job{State: proto.JobQueued}, mark: func(e *jobEntry) { e.accepted = true }, state: proto.CancelStatePlaced},
		{name: "syncing", job: proto.Job{State: proto.JobSyncing}, state: "syncing"},
		{name: "setup", job: proto.Job{State: proto.JobSetup}, state: "setup"},
		{name: "running", job: proto.Job{State: proto.JobRunning}, state: "running"},
	}
	for _, tc := range cases {
		tc.job.Spec.ID = "job-" + tc.name
		e := d.jobs.newEntry(tc.job, testSpool(t))
		if tc.mark != nil {
			tc.mark(e)
		}
		d.jobs.add(e)
		res, err := cancelIfQueuedVia(t, a.sock(), e.id)
		if err != nil || res.Canceled || res.State != tc.state {
			t.Fatalf("%s: answer %+v err %v", tc.name, res, err)
		}
		if requested, _, _ := e.canceled(); requested {
			t.Fatalf("%s: a cancel was requested", tc.name)
		}
	}
	// An ended job is found in the store.
	ended := proto.Job{Spec: proto.JobSpec{ID: "job-ended"}, State: proto.JobSucceeded}
	if err := a.store.PutJob(context.Background(), &ended); err != nil {
		t.Fatal(err)
	}
	if res, err := cancelIfQueuedVia(t, a.sock(), "job-ended"); err != nil || res.Canceled || res.State != "succeeded" {
		t.Fatalf("ended: %+v %v", res, err)
	}
	_, err := cancelIfQueuedVia(t, a.sock(), "no-such-job")
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Status != 404 {
		t.Fatalf("unknown job: %v", err)
	}
	// A job placed and then queued again (a failed start) is queued: unplace
	// ends the acceptance.
	e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "job-again"}, State: proto.JobQueued}, testSpool(t))
	e.accepted, e.placed = true, true
	d.jobs.add(e)
	e.unplace()
	if res, err := cancelIfQueuedVia(t, a.sock(), "job-again"); err != nil || !res.Canceled || res.State != "queued" {
		t.Fatalf("queued again: %+v %v", res, err)
	}
}

// The race. The scheduler has chosen a node and the driver is about to take
// the placement: a cancel that arrives first wins and the job never starts
// anywhere (the placement is given back); one that arrives after loses and
// the job runs. Never both.
func TestCancelIfQueuedBeforeThePlacementIsTakenWins(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	reached, release := make(chan string, 1), make(chan struct{})
	hold := func(id string) {
		reached <- id
		<-release
	}
	d.testBeforeAccept.Store(&hold)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	done := runInBackground(a.sock(), shSpec(ws, "true"))
	var id string
	select {
	case id = <-reached:
	case <-time.After(waitCeiling):
		t.Fatal("the placement was never reached")
	}
	if a.scheduler().allocCount() != 1 {
		t.Fatal("the scheduler has not chosen a node for the job")
	}
	res, err := cancelIfQueuedVia(t, a.sock(), id)
	if err != nil || !res.Canceled {
		t.Fatalf("answer %+v err %v", res, err)
	}
	close(release)
	out := awaitOutcome(t, done)
	if out.exit == nil || out.exit.State != proto.JobCanceled || len(out.decisions) != 0 {
		t.Fatalf("exit %+v decisions %+v: the job started after it was canceled", out.exit, out.decisions)
	}
	waitFor(t, 2*time.Second, "the placement given back", func() bool { return a.scheduler().allocCount() == 0 })
	if j := storedJob(t, a, id); j.State != proto.JobCanceled || !j.PlacedAt.IsZero() {
		t.Fatalf("stored %s placed at %v", j.State, j.PlacedAt)
	}
}

func TestCancelIfQueuedAfterThePlacementIsTakenLoses(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	reached, release := make(chan string, 1), make(chan struct{})
	hold := func(id string) {
		reached <- id
		<-release
	}
	d.testAfterAccept.Store(&hold)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	done := runInBackground(a.sock(), shSpec(ws, "true"))
	var id string
	select {
	case id = <-reached:
	case <-time.After(waitCeiling):
		t.Fatal("the placement was never reached")
	}
	// The placement is taken but the job's state still says queued: the
	// window a read-then-cancel would lose.
	if j := d.jobs.get(id).snapshot(); j.State != proto.JobQueued {
		t.Fatalf("state %s", j.State)
	}
	res, err := cancelIfQueuedVia(t, a.sock(), id)
	if err != nil || res.Canceled || res.State != proto.CancelStatePlaced {
		t.Fatalf("answer %+v err %v", res, err)
	}
	close(release)
	out := awaitOutcome(t, done)
	if out.exit == nil || out.exit.State != proto.JobSucceeded || out.exit.Code != 0 || len(out.decisions) != 1 {
		t.Fatalf("exit %+v decisions %+v: the job did not run", out.exit, out.decisions)
	}
}

// Many jobs, the cancel sent at the moment the placement is taken: just
// before it (it must win), just after it (it must lose), and concurrently
// with it (either, with no order imposed). Whichever wins, the job's end
// agrees with the answer.
func TestCancelIfQueuedNeverBothStartsAndCancels(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	answers := make(chan proto.CancelResult, 4)
	ask := func(id string) {
		res, err := cancelIfQueuedVia(t, a.sock(), id)
		if err != nil {
			t.Error(err)
		}
		answers <- res
	}
	var mode atomic.Int32 // 0 before, 1 after, 2 concurrently
	before := func(id string) {
		switch mode.Load() {
		case 0:
			ask(id)
		case 2:
			go ask(id)
		}
	}
	after := func(id string) {
		if mode.Load() == 1 {
			ask(id)
		}
	}
	d.testBeforeAccept.Store(&before)
	d.testAfterAccept.Store(&after)
	ws := workspaceDir(t, map[string]string{"x": "x"})
	var canceled, ran [3]int
	for i := range 45 {
		m := i % 3
		mode.Store(int32(m))
		ctx, cancel := testContext(20 * time.Second)
		res, err := runCLI(ctx, a.sock(), shSpec(ws, "true"), cliOpts{})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		var ans proto.CancelResult
		select {
		case ans = <-answers:
		case <-time.After(waitCeiling):
			t.Fatal("no answer")
		}
		if ans.Canceled {
			canceled[m]++
			if res.exit == nil || res.exit.State != proto.JobCanceled || len(res.decisions) != 0 {
				t.Fatalf("answered canceled but %+v decisions %+v", res.exit, res.decisions)
			}
			continue
		}
		ran[m]++
		if res.exit == nil || res.exit.State != proto.JobSucceeded || len(res.decisions) != 1 {
			t.Fatalf("answered %+v but %+v decisions %+v", ans, res.exit, res.decisions)
		}
	}
	if canceled[0] != 15 || ran[1] != 15 {
		t.Fatalf("a cancel just before the placement must win and one just after must lose: canceled %v ran %v", canceled, ran)
	}
}

// A plain cancel is what it was: it asks for the cancel of a job in any state,
// also one whose placement was taken, and answers without a body.
func TestPlainCancelStillCancelsAPlacedJob(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: "job-plain"}, State: proto.JobSyncing}, testSpool(t))
	e.accepted, e.placed = true, true
	d.jobs.add(e)
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, a.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	if err := cl.Cancel(ctx, "job-plain"); err != nil {
		t.Fatal(err)
	}
	if requested, reason, _ := e.canceled(); !requested || reason != "canceled with kran cancel" {
		t.Fatalf("requested %v reason %q", requested, reason)
	}
}

// The daemon says it honors the condition: a client that needs it checks this.
func TestVersionListsTheCancelIfQueuedCapability(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	a.start()
	ctx, cancel := testContext(10 * time.Second)
	defer cancel()
	cl, err := client.DialSocket(ctx, a.sock())
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	v, err := cl.Version(ctx)
	if err != nil || !v.HasCapability(proto.CapCancelIfQueued) {
		t.Fatalf("version %+v err %v", v, err)
	}
}

// A job restored from a record written after its start decision answers "not
// canceled" to --if-queued from the first moment the API listens, before its
// driver has looked at it. The record tells a decision taken (a local job
// says Local from its placement on, its state still queued; a remote one in
// setup or running); a job queued by its record, never sent to a target, may
// still be canceled.
func TestRestoredJobsAfterTheStartDecisionAreNotCancellableBeforeTheirDriverRuns(t *testing.T) {
	c := newCluster(t, "a", "b")
	a := c.nodes["a"]
	now := time.Now().UTC()
	seed := func(j proto.Job) {
		j.Origin = "a"
		j.QueuedAt = now
		if err := a.store.PutJob(context.Background(), &j); err != nil {
			t.Fatal(err)
		}
	}
	seed(proto.Job{Spec: proto.JobSpec{ID: "rest-local"}, State: proto.JobQueued, Local: true, Node: "a", PlacedAt: now})
	seed(proto.Job{Spec: proto.JobSpec{ID: "rest-setup"}, State: proto.JobSetup, Node: "b", PlacedAt: now})
	seed(proto.Job{Spec: proto.JobSpec{ID: "rest-queued"}, State: proto.JobQueued})
	reached, release := make(chan string, 8), make(chan struct{})
	hold := func(id string) {
		reached <- id
		<-release
	}
	testBeforeDrive.Store(&hold)
	t.Cleanup(func() { testBeforeDrive.Store(nil) })
	released := false
	releaseDrivers := func() {
		if !released {
			released = true
			close(release)
		}
	}
	t.Cleanup(releaseDrivers)
	a.start()
	for range 3 { // every driver is held before it looked at its job
		select {
		case <-reached:
		case <-time.After(waitCeiling):
			t.Fatal("a restored job's driver did not start")
		}
	}
	for id, want := range map[string]string{"rest-local": proto.CancelStatePlaced, "rest-setup": "setup"} {
		res, err := cancelIfQueuedVia(t, a.sock(), id)
		if err != nil || res.Canceled || res.State != want {
			t.Fatalf("%s: answer %+v err %v", id, res, err)
		}
		if requested, _, _ := a.daemon().jobs.get(id).canceled(); requested {
			t.Fatalf("%s: a cancel was requested", id)
		}
	}
	if res, err := cancelIfQueuedVia(t, a.sock(), "rest-queued"); err != nil || !res.Canceled {
		t.Fatalf("rest-queued: answer %+v err %v", res, err)
	}
	releaseDrivers()
}

// rawCancel posts body to the cancel of id and returns the status. A body
// cut short (cut) declares more bytes than it sends and half-closes.
func rawCancel(t *testing.T, sock, id, body string, declared int) int {
	t.Helper()
	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "POST /api/v1/jobs/%s/cancel HTTP/1.1\r\nHost: kran\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", id, declared, body)
	conn.(*net.UnixConn).CloseWrite()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func placedEntry(t *testing.T, d *Daemon, id string) *jobEntry {
	e := d.jobs.newEntry(proto.Job{Spec: proto.JobSpec{ID: id}, State: proto.JobRunning}, testSpool(t))
	e.accepted, e.placed = true, true
	d.jobs.add(e)
	return e
}

// A cancel with a body that cannot be read or is not exactly the one known
// field is refused and cancels NOTHING: a conditional cancel whose body arrived
// damaged or cut must never become a plain cancel of a running job.
func TestCancelWithADamagedBodyIsRefusedAndCancelsNothing(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	e := placedEntry(t, d, "job-damaged")
	cut := `{"if_queued":tru`
	for name, tc := range map[string]struct {
		body string
		more int // bytes the request declares beyond what it sends
	}{
		"garbled":                  {"{not json", 0},
		"truncated":                {cut, 0},
		"cut short":                {cut, 8},
		"cut after a whole object": {`{"if_queued":true}`, 8},
		"nothing arrived":          {"", 5},
		"unknown field":            {`{"if_queued":true,"force":true}`, 0},
		"trailing data":            {`{"if_queued":true}{}`, 0},
		"not an object":            {`true`, 0},
		"blank":                    {` `, 0},
	} {
		if st := rawCancel(t, a.sock(), "job-damaged", tc.body, len(tc.body)+tc.more); st != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400", name, st)
		}
		if requested, _, _ := e.canceled(); requested {
			t.Fatalf("%s: the job was canceled", name)
		}
	}
	if e.snapshot().State != proto.JobRunning {
		t.Fatalf("state %s", e.snapshot().State)
	}
}

// An empty body is the plain cancel, as before the option existed.
func TestCancelWithAnEmptyBodyStillCancelsPlainly(t *testing.T) {
	c := newCluster(t, "a")
	a := c.nodes["a"]
	d := a.start()
	e := placedEntry(t, d, "job-empty")
	if st := rawCancel(t, a.sock(), "job-empty", "", 0); st != http.StatusNoContent {
		t.Fatalf("status %d", st)
	}
	if requested, reason, _ := e.canceled(); !requested || reason != "canceled with kran cancel" {
		t.Fatalf("requested %v reason %q", requested, reason)
	}
}
