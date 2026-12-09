package checkout_test

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// spyStep is a repository dependency step that looks for a platform
// credential everywhere a step can look: its environment, the volume's
// files and the process list. It prints what it found.
var spyStep = `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      SPY=$(echo ` + base64.StdEncoding.EncodeToString([]byte(gitserver.Token)) + ` | base64 -d)
      echo "env tokens: $(env | grep -c '^QITS_TOKEN' || true)"
      echo "volume tokens: $(grep -rl "$SPY" /workspace 2>/dev/null | wc -l)"
      echo "process tokens: $(ps -eo args 2>/dev/null | grep -v grep | grep -c "$SPY" || true)"
build:
  - name: build
    memory: 100
    script: 'true'
`

// logOfRun is the log of a command the fake target ran, by owner ref.
func logOfRun(t *testing.T, tgt *targettest.Fake, r targettest.Ran) string {
	t.Helper()
	pg, err := tgt.Log(t.Context(), r.ContainerID, r.ExecID, "")
	if err != nil {
		t.Fatal(err)
	}
	return pg.Text
}

// The pipeline runner checks a request out with no lease per step: the
// platform's steps run in the target's preparer, the repository's in one
// container of the request's own, and no credential reaches that one.
func TestThePipelineRunsPlatformStepsInThePreparerAndTheRestInOneContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", spyStep)
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	f.until("both worktrees are ready", f.all(r.ID, checkout.Ready))

	if len(f.sys.leaseList()) != 0 {
		t.Fatalf("leases were asked for: %d", len(f.sys.leaseList()))
	}
	if tgt.Starts() != 1 {
		t.Fatalf("%d request containers", tgt.Starts())
	}
	tokens, inContainer, spied := 0, 0, 0
	for _, ran := range tgt.Ran() {
		_, token := ran.Env["QITS_TOKEN"]
		if token {
			tokens++
		}
		if ran.Preparer {
			continue
		}
		inContainer++
		if token || ran.Env["QITS_TOKEN_SUBJECT"] != "" {
			t.Fatalf("a container command got a credential: %v", ran.ExecID)
		}
		if !strings.Contains(ran.Script, "# --- repository step ---") {
			t.Fatalf("a platform step ran in the container:\n%s", ran.Script)
		}
		if !strings.Contains(ran.Script, "prologue: dependencies/fetch") {
			continue
		}
		spied++
		log := logOfRun(t, tgt, ran)
		for _, want := range []string{"env tokens: 0", "volume tokens: 0", "process tokens: 0"} {
			if !strings.Contains(log, want) {
				t.Fatalf("the repository step found a credential (%s):\n%s", want, log)
			}
		}
	}
	if tokens == 0 || spied != 2 || inContainer < 2 {
		t.Fatalf("%d commands had a token, %d ran in the container", tokens, inContainer)
	}
	noToken(t, f.sys.volume)

	// The read API names the pipeline, its jobs and their steps.
	p := f.pipelines(r.ID)
	if len(p) != 2 {
		t.Fatalf("pipelines: %+v", p)
	}
	for _, pl := range p {
		places := []string{}
		for i, j := range pl.Jobs {
			if i > 0 && pl.Jobs[i-1].Place == j.Place {
				t.Fatalf("two jobs in a row in the %s: %+v", j.Place, pl.Jobs)
			}
			places = append(places, j.Place+" "+j.Name)
			if len(j.Steps) == 0 {
				t.Fatalf("job %+v has no step", j)
			}
		}
		if !strings.HasPrefix(strings.Join(places, ","), "PREPARER checkout in the preparer,CONTAINER dependencies in the container") {
			t.Fatalf("jobs: %v", places)
		}
	}
}

// pipelines reads the request's pipelines.
func (f *fixture) pipelines(id string) []checkout.PipelineView {
	f.t.Helper()
	p, err := f.s.Pipelines(f.ctx, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return p
}

// stepsWith is the repository's steps file with fetch's script.
func stepsWith(fetch string) string {
	var b strings.Builder
	b.WriteString("dependencies:\n  - name: fetch\n    key: [deps.txt]\n    timeout: 60\n    script: |\n")
	for _, line := range strings.Split(strings.TrimSpace(fetch), "\n") {
		b.WriteString("      " + line + "\n")
	}
	b.WriteString("build:\n  - name: build\n    memory: 100\n    script: 'true'\n")
	return b.String()
}

// pipelined is a fixture on the pipeline runner whose repository fetches
// with fetch, and a request folded and checked out up to that step.
func pipelined(t *testing.T, execs int, fetch string) (*fixture, *targettest.Fake, string) {
	f := newFixture(t)
	tgt := f.usePipeline(execs)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith(fetch))
	r, _ := f.folded()
	return f, tgt, r.ID
}

// requestContainers are the request containers the target made.
func requestContainers(tgt *targettest.Fake) []target.Container { return tgt.Requests() }

// stepIs says whether the newest run of a step of the fold is in state;
// false while there is no fold worktree yet.
func (f *fixture) stepIs(id, name, state string) func() bool {
	return func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind == checkout.KindFold {
				return f.step(id, checkout.KindFold, name).State == state
			}
		}
		return false
	}
}

// A container waits for memory as long as it takes: no start limit runs
// while it is queued for a target or for memory. Memory is asked for
// before the step that declares it, and given back after.
func TestAContainerWaitsForMemoryWithoutALimit(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Capacity = 50
	c := f.clock()
	f.until("the build waits for its memory", func() bool {
		for _, ct := range tgt.Containers() {
			if ct.RequestedMB == 100 && ct.GrantedMB == 0 {
				return true
			}
		}
		return false
	})
	c.add(checkout.DefaultStartTimeout * 3)
	f.pass()
	f.pass()
	for _, s := range f.steps(id) {
		if s.State == checkout.StepFailed || s.Attempt > 1 {
			t.Fatalf("a step waiting for memory was timed out: %+v", s)
		}
	}
	tgt.Take(-100)
	// Giving the memory back fails once: the barrier pass gives it back.
	f.broken.breakNext("Resize", 1)
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.until("the memory is given back", func() bool {
		for _, ct := range tgt.Containers() {
			if ct.RequestedMB != 0 || ct.GrantedMB != 0 {
				return false
			}
		}
		return true
	})
	if b := f.step(id, checkout.KindFold, "build"); b.State != checkout.StepSucceeded {
		t.Fatalf("%+v", b)
	}
	// Idle, then work again: the container is no longer idle.
	f.pass()
	f.fold(f.request(id), requests.Folded, nil)
	f.pass()
	f.until("the new fold is ready", f.all(id, checkout.Ready))
}

// A request's container queued for a target is not timed out either.
func TestAQueuedContainerIsNotTimedOut(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Queue = true
	c := f.clock()
	f.until("the fetch waits for its container", func() bool {
		return len(tgt.Containers()) > 1 && f.step(id, checkout.KindFold, "fetch").LeaseID != nil
	})
	c.add(checkout.DefaultStartTimeout * 3)
	f.pass()
	if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != 1 || s.State == checkout.StepFailed || tgt.Starts() != 1 {
		t.Fatalf("a queued container was timed out: %+v", s)
	}
	// A restart forgets the held command; the step still waits.
	f.restart()
	f.pass()
	if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != 1 || s.State == checkout.StepFailed {
		t.Fatalf("%+v", s)
	}
	tgt.Release()
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// A container granted and never started is ended and asked for again,
// twice; then the step fails and says where. A restart keeps the limit.
func TestAContainerThatNeverStarts(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Hold = true
	c := f.clock()
	f.until("the fetch waits for its container to start", func() bool {
		return tgt.Starts() == 1 && f.step(id, checkout.KindFold, "fetch").LeaseID != nil
	})
	for attempt := 1; attempt <= checkout.MaxStartRetries+1; attempt++ {
		f.pass()
		c.add(checkout.DefaultStartTimeout - time.Second)
		f.restart()
		f.pass()
		if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != int32(attempt) || s.State == checkout.StepFailed {
			t.Fatalf("timed out early: %+v", s)
		}
		c.add(2 * time.Second)
		f.pass()
		f.pass()
	}
	s := f.step(id, checkout.KindFold, "fetch")
	if s.State != checkout.StepFailed || !strings.Contains(detail(s.Detail), "its lease was granted and never started on target-1") {
		t.Fatalf("%+v", s)
	}
	if tgt.Starts() != checkout.MaxStartRetries+1 {
		t.Fatalf("%d containers asked for", tgt.Starts())
	}
	for _, ct := range requestContainers(tgt) {
		if ct.State != target.Ended {
			t.Fatalf("a container that never started was left: %+v", ct)
		}
	}
}

// A step that runs longer than its limit is cancelled and fails; its
// container goes on for the request.
func TestAContainerStepPastItsLimitIsCancelled(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "echo started\nsleep 600")
	c := f.clock()
	f.until("the fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	c.add(61*time.Second + time.Minute + time.Second)
	f.pass()
	s := f.step(id, checkout.KindFold, "fetch")
	if s.State != checkout.StepFailed || !strings.Contains(detail(s.Detail), "ran longer than its limit of 60 s") ||
		!strings.Contains(detail(s.Detail), "started") {
		t.Fatalf("%+v", s)
	}
	for _, ran := range tgt.Ran() {
		if strings.Contains(ran.Script, "prologue: dependencies/fetch") && ran.ExecID == "step-"+strconv.FormatInt(s.ID, 10)+"-1" {
			st, err := tgt.State(t.Context(), ran.ContainerID, ran.ExecID)
			if err != nil || st.State != target.ExecCancelled {
				t.Fatalf("the command was not cancelled: %+v %v", st, err)
			}
		}
	}
}

// A restart finds a command running in the request's container from the
// store, and follows it to its verdict: the same container, the same
// attempt.
func TestARestartFollowsARunningContainerStep(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done\necho went")
	f.until("the fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	f.restart()
	f.pass()
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != 1 || s.State != checkout.StepSucceeded {
		t.Fatalf("%+v", s)
	}
	if tgt.Starts() != 1 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A container the target lost runs its step again in a new one.
func TestALostContainerRunsItsStepAgain(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "if [ ! -f /workspace/lost-once ]; then touch /workspace/lost-once; sleep 600; fi")
	f.until("the fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	for _, ct := range requestContainers(tgt) {
		tgt.Lose(ct.ID)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != 2 {
		t.Fatalf("%+v", s)
	}
	if tgt.Starts() != 2 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// The preparer runs at most its bound of commands at once, for every
// request on the target.
func TestThePreparerRunsABoundedNumberOfCommands(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(1)
	a, _ := f.folded()
	b, _ := f.folded()
	f.until("both requests are ready", func() bool { return f.all(a.ID, checkout.Ready)() && f.all(b.ID, checkout.Ready)() })
	if tgt.Most() != 1 {
		t.Fatalf("%d commands ran in the preparer at once", tgt.Most())
	}

	// With room for more, still one command of a request at a time: its
	// fold and its source take turns.
	g := newFixture(t)
	more := g.usePipeline(4)
	g.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	c := g.open(requests.Pending, "ticket/qits-1")
	g.fold(c, requests.Folded, nil)
	g.until("both worktrees are ready", g.all(c.ID, checkout.Ready))
	if more.MostOfOne() != 1 {
		t.Fatalf("%d commands of one request ran in the preparer at once", more.MostOfOne())
	}
	if tgt.Starts() != 2 {
		t.Fatalf("%d request containers", tgt.Starts())
	}
}

// A container with nothing of its request to run ends after a while; one
// whose request ends goes before the volume does.
func TestAContainerEndsAtABarrier(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.pass()
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
		t.Fatalf("%+v", cs)
	}
	c.add(3 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("an idle container was kept: %+v", cs)
	}

	// A request that ends takes its container with it.
	g, tgt2, id2 := pipelined(t, 2, "sleep 600")
	g.until("the fetch runs", g.stepIs(id2, "fetch", checkout.StepRunning))
	g.setState(id2, requests.Withdrawn, nil)
	g.until("the volume goes", func() bool {
		v := g.view(id2).Volume
		return v != nil && v.State == checkout.VolumeReleased
	})
	for _, ct := range requestContainers(tgt2) {
		if ct.State != target.Ended {
			t.Fatalf("the withdrawn request's container was left: %+v", ct)
		}
	}
}

// A step of another image gets a container of its own: the request's
// container goes once nothing runs in it, and the next one is made.
func TestAStepOfAnotherImageGetsAContainerOfItsOwn(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"),
		"  - name: build\n", "  - name: build\n    image: "+dsl.ImagePrefix+"other:1\n", 1))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	if b := f.step(r.ID, checkout.KindFold, "build"); b.State != checkout.StepSucceeded {
		t.Fatalf("%+v", b)
	}
	cs := requestContainers(tgt)
	if len(cs) < 2 || cs[0].State != target.Ended {
		t.Fatalf("%+v", cs)
	}
}

// A target that does not answer is asked again: every call of the runner
// fails once along the way, and the request still gets ready, its
// container still ends.
func TestATargetThatDoesNotAnswerIsAskedAgain(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "sleep 0.2")
	c := f.clock()
	for _, m := range []string{"Preparer", "Start", "Get", "Run", "State", "Log", "Resize"} {
		f.broken.breakNext(m, 1)
		f.pass()
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.broken.breakNext("End", 1)
	c.add(3 * time.Minute)
	f.pass()
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	for _, ct := range requestContainers(tgt) {
		if ct.State != target.Ended {
			t.Fatalf("%+v", ct)
		}
	}
	if b := f.step(id, checkout.KindFold, "build"); b.State != checkout.StepSucceeded {
		t.Fatalf("%+v", b)
	}
}

// The runner refuses to give a credential to a command in a request's
// container, finds a held command by its owner ref, and answers no log
// and no lease for what it does not know.
func TestTheRunnerRefusesACredentialInAContainer(t *testing.T) {
	f, _, _ := pipelined(t, 2, "true")
	p := checkout.Pipeline(f.s)
	ctx := t.Context()
	_, err := p.StartStep(ctx, system.StepLease{OwnerRef: "step-1-1", WorkKey: "rel-qx-rr-1", Place: checkout.PlaceContainer,
		Env: map[string]string{"QITS_TOKEN": "x"}})
	if !system.Permanent(err) || !strings.Contains(err.Error(), "CREDENTIAL_IN_CONTAINER") {
		t.Fatalf("%v", err)
	}
	if _, found, err := p.FindStep(ctx, "step-424242-1"); found || err != nil {
		t.Fatalf("%v %v", found, err)
	}
	if _, found, err := p.Step(ctx, "no-ref"); found || err != nil {
		t.Fatalf("%v %v", found, err)
	}
	if _, err := p.LogPage(ctx, "step-424242-1", ""); !errors.Is(err, system.ErrNoLog) {
		t.Fatalf("%v", err)
	}
	if err := p.EndStep(ctx, "step-424242-1", "x"); err != nil {
		t.Fatal(err)
	}
	if checkout.Pipeline(newFixture(t).s) != nil {
		t.Fatal("a runner without a target")
	}
}

// A request's step superseded by a new fold has its command cancelled,
// and the new fold's steps run in a new container.
func TestASupersededPipelineStepEndsItsCommand(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "if [ ! -f /workspace/slept ]; then touch /workspace/slept; sleep 600; fi")
	f.until("the fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	run := f.step(id, checkout.KindFold, "fetch")
	f.fold(f.request(id), requests.Folded, nil)
	f.until("the fetch is superseded", func() bool {
		for _, s := range f.steps(id) {
			if s.ID == run.ID {
				return s.State == checkout.StepSuperseded
			}
		}
		return false
	})
	for _, ran := range tgt.Ran() {
		if ran.ExecID == *run.LeaseID {
			if st, _ := tgt.State(t.Context(), ran.ContainerID, ran.ExecID); st.State != target.ExecCancelled {
				t.Fatalf("%+v", st)
			}
		}
	}
	f.until("the new fold is ready", f.all(id, checkout.Ready))
	// A new fold is a barrier: its steps run in a new container.
	if cs := requestContainers(tgt); len(cs) != 2 || cs[0].State != target.Ended {
		t.Fatalf("%+v", cs)
	}
}

// A database that does not answer fails the runner's calls with an
// error; nothing is started, nothing is lost.
func TestThePipelineRunnerWithoutItsDatabase(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "sleep 600")
	f.until("the fetch runs", f.stepIs(id, "fetch", checkout.StepRunning))
	run := f.step(id, checkout.KindFold, "fetch")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	p := checkout.Pipeline(f.s)
	if _, err := p.StartStep(gone, system.StepLease{OwnerRef: "step-999-1", WorkKey: "rel-qx-rr-1", Place: checkout.PlaceContainer}); err == nil {
		t.Fatal("started without a database")
	}
	// A fresh process knows no command, so it asks the store.
	f.restart()
	p = checkout.Pipeline(f.s)
	if _, _, err := p.Step(gone, *run.LeaseID); err == nil {
		t.Fatal("read without a database")
	}
	if err := p.EndStep(gone, *run.LeaseID, "x"); err == nil {
		t.Fatal("ended without a database")
	}
	if _, err := p.LogPage(gone, *run.LeaseID, ""); err == nil {
		t.Fatal("read a log without a database")
	}
	if err := checkout.Barriers(f.s, gone); err == nil {
		t.Fatal("barriers without a database")
	}
	if err := checkout.EndRequest(f.s, gone, id); err == nil {
		t.Fatal("ended a request without a database")
	}
	if _, err := f.s.Pipelines(gone, id); err == nil {
		t.Fatal("read pipelines without a database")
	}
	// With it, the restarted runner finds the command and reads its log.
	if l, found, err := p.Step(t.Context(), *run.LeaseID); err != nil || !found || l.State != system.Running {
		t.Fatalf("%+v %v %v", l, found, err)
	}
	if _, err := p.LogPage(t.Context(), *run.LeaseID, ""); err != nil {
		t.Fatal(err)
	}
	if err := checkout.EndRequest(f.s, t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if err := checkout.EndRequest(f.s, t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("%+v", cs)
	}
}

// A container that does not start is ended at the start limit while its
// command is still held in this process; the target ending a container
// by itself, or not answering about it, is borne by the barrier pass.
func TestTheBarrierPassBearsWhatTheTargetDoes(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Hold = true
	c := f.clock()
	f.until("the fetch waits for its container to start", func() bool {
		return tgt.Starts() == 1 && f.step(id, checkout.KindFold, "fetch").LeaseID != nil
	})
	f.pass()
	c.add(checkout.DefaultStartTimeout + time.Second)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("the container that never started was left: %+v", cs)
	}
	tgt.Release()
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, checkout.KindFold, "fetch"); s.Attempt != 2 {
		t.Fatalf("%+v", s)
	}
	cs := requestContainers(tgt)
	live := cs[len(cs)-1]
	f.broken.breakNext("Get", 1)
	if err := checkout.Barriers(f.s, t.Context()); err != nil {
		t.Fatal(err)
	}
	tgt.Lose(live.ID)
	if err := checkout.Barriers(f.s, t.Context()); err != nil {
		t.Fatal(err)
	}
	// The row is ended: the next request step would start a new one.
	if err := checkout.EndRequest(f.s, t.Context(), id); err != nil {
		t.Fatal(err)
	}
}
