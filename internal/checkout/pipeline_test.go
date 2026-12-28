package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/target/targettest"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// spyStep is a repository dependency step, run in the request's container, that
// declares memory and prints the root it was told, and a build step.
var spyStep = `dependencies:
  - name: fetch
    key: [deps.txt]
    memory: 700
    script: |
      echo "root: $QITS_RELEASE_ROOT pwd: $PWD"
build:
  - name: build
    memory: 100
    script: 'echo "root: $QITS_RELEASE_ROOT"'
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
// platform's preparation (checkout, its checks and fetches) runs in the
// target's preparer, the repository's dependency steps and the rest in one
// container of the request's own, which mounts the git store read-only
// (qits-3510). Each command is told the root of its volume where it runs,
// and only a command with a token takes it as files.
func TestThePipelineRunsPlatformStepsInThePreparerAndTheRestInOneContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", spyStep)
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	f.automate(r.ID, "openapi-doc", "")
	f.until("both worktrees are ready", f.all(r.ID, checkout.Ready))

	if len(f.sys.leaseList()) != 0 {
		t.Fatalf("leases were asked for: %d", len(f.sys.leaseList()))
	}
	if tgt.Starts() != 1 {
		t.Fatalf("%d request containers", tgt.Starts())
	}
	tokens, inContainer, fetched := 0, 0, 0
	for _, ran := range tgt.Ran() {
		_, token := ran.Env["QITS_TOKEN"]
		if token {
			tokens++
		}
		root := ran.Env[dsl.RootEnv]
		if ran.Workdir != root || !strings.HasPrefix(ran.Env["QITS_WORKTREE"], root+"/") {
			t.Fatalf("%s: root %q, workdir %q, worktree %q", ran.ExecID, root, ran.Workdir, ran.Env["QITS_WORKTREE"])
		}
		if ran.SecretFiles != token {
			t.Fatalf("%s: a token %v, its secrets as files %v", ran.ExecID, token, ran.SecretFiles)
		}
		if strings.Contains(ran.Script, "prologue: dependencies/fetch") {
			fetched++
			// The repository's own dependency step runs its code: in the
			// request's container, never in the preparer (qits-3510).
			if ran.Preparer || token || root != "/work/"+ran.WorkKey {
				t.Fatalf("the dependency step: %+v", ran)
			}
			// The fake shows the volume at a directory of its own.
			if log := logOfRun(t, tgt, ran); !strings.Contains(log, "root: /") || !strings.Contains(log, " pwd: /") {
				t.Fatalf("the dependency step's log:\n%s", log)
			}
		}
		if ran.Preparer {
			continue
		}
		inContainer++
		if token || root != "/work/"+ran.WorkKey {
			t.Fatalf("a container command: %+v", ran)
		}
		if !strings.Contains(ran.Script, "prologue: build/") && !strings.Contains(ran.Script, "prologue: dependencies/fetch") ||
			strings.Contains(ran.Script, "# --- platform step ---") && strings.Contains(ran.Script, "prologue: dependencies/") {
			t.Fatalf("a platform preparation step ran in the container:\n%s", ran.Script)
		}
	}
	// Every request container mounts its git store read-only (qits-3510).
	for _, spec := range tgt.Specs() {
		if !spec.GitReadOnly {
			t.Fatalf("a request container's spec: %+v", spec)
		}
	}
	// Only the fold builds; the automation's worktree is prepared alone.
	if tokens == 0 || fetched != 2 || inContainer == 0 {
		t.Fatalf("%d commands had a token, %d fetched, %d ran in the container", tokens, fetched, inContainer)
	}
	noToken(t, f.sys.volume)
	// Every container step names no image: they all run in the tools image.
	if imgs := tgt.Images(); len(imgs) != 1 || !strings.Contains(imgs[0], "/qits/build-images/release-tools") {
		t.Fatalf("container images: %v", imgs)
	}

	// The read API names the pipeline, its jobs and their steps: the
	// fold's one pipeline (qits-4251), the automation's move and the fold's
	// each adding their jobs to it.
	p := f.pipelines(r.ID)
	if len(p) != 1 || f.request(r.ID).MergedSha == nil || p[0].FoldSha != *f.request(r.ID).MergedSha {
		t.Fatalf("pipelines: %+v", p)
	}
	kinds := []string{}
	for _, pl := range p[0].Attempts() {
		// Each names its worktree (qits-4009): an automation's or the fold's,
		// called by its name.
		if pl.WorktreeName == "" || pl.WorktreeLabel != pl.WorktreeName {
			t.Fatalf("the worktree of %+v", pl)
		}
		kinds = append(kinds, pl.WorktreeKind.String())
		places := []string{}
		for i, j := range pl.Jobs {
			if i > 0 && pl.Jobs[i-1].Place == j.Place {
				t.Fatalf("two jobs in a row in the %s: %+v", j.Place, pl.Jobs)
			}
			if j.WorktreeID != pl.WorktreeID || j.Generation != pl.Generation || j.Kind != pl.WorktreeKind || j.Sha != pl.Sha {
				t.Fatalf("job %+v of move %+v", j, pl)
			}
			places = append(places, j.Place.String()+" "+j.Name)
			if len(j.Steps) == 0 {
				t.Fatalf("job %+v has no step", j)
			}
		}
		want := "PREPARER checkout in the preparer,CONTAINER dependencies in the container"
		if pl.WorktreeKind.String() == apigen.ReleaseWorktreeKindFold.String() {
			// Only the fold builds: its two checks in the preparer (qits-4252),
			// then the rest.
			want += ",PREPARER build in the preparer,CONTAINER build in the container"
		}
		if got := strings.Join(places, ","); got != want {
			t.Fatalf("jobs: %v", places)
		}
	}
	if slices.Sort(kinds); strings.Join(kinds, ",") != apigen.ReleaseWorktreeKindAutomation.String()+","+apigen.ReleaseWorktreeKindFold.String() {
		t.Fatalf("worktree kinds: %v", kinds)
	}
	for i, j := range p[0].Jobs {
		if j.Position != int32(i+1) {
			t.Fatalf("job positions: %+v", p[0].Jobs)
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

// firstOfBuild is the first step of a fold's build phase, which waits at the
// gates; it runs in the preparer (qits-4252).
const firstOfBuild = dsl.ConsistencyStep

// firstInContainer is the first step a fold of stepsWith runs in its
// container.
const firstInContainer = "fetch"

// stepsWith is the repository's steps file with fetch's script.
func stepsWith(fetch string) string {
	var b strings.Builder
	// fetch is the request container's first step: what comes before it is
	// the platform's, in the preparer.
	b.WriteString("build:\n  - name: fetch\n    memory: 1\n    timeout: 60\n    script: |\n")
	for _, line := range strings.Split(strings.TrimSpace(fetch), "\n") {
		b.WriteString("      " + line + "\n")
	}
	b.WriteString("  - name: build\n    memory: 100\n    script: 'true'\n")
	return b.String()
}

// pipelined is a fixture on the pipeline runner whose repository fetches
// with fetch, and a request folded and checked out up to that step.
func pipelined(t *testing.T, execs int, fetch string) (*fixture, *targettest.Fake, string) {
	return pipelinedOf(t, execs, stepsWith(fetch))
}

// pipelinedAfter is pipelined with a step of 1000 MB before fetch, whose
// memory the request's container keeps.
func pipelinedAfter(t *testing.T, execs int, fetch string) (*fixture, *targettest.Fake, string) {
	return pipelinedOf(t, execs, strings.Replace(stepsWith(fetch), "build:\n",
		"build:\n  - name: before\n    memory: 1000\n    script: 'true'\n", 1))
}

func pipelinedOf(t *testing.T, execs int, steps string) (*fixture, *targettest.Fake, string) {
	f := newFixture(t)
	tgt := f.usePipeline(execs)
	f.repo.Commit("main", ".config/qits/release-steps.yml", steps)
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
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				return f.step(id, apigen.ReleaseWorktreeKindFold.String(), name).State.String() == state
			}
		}
		return false
	}
}

// printed says whether the first command of a step of the fold wrote line
// to its log.
func (f *fixture) printed(id, name, line string) func() bool {
	return func() bool {
		exec := "step-" + strconv.FormatInt(f.step(id, apigen.ReleaseWorktreeKindFold.String(), name).ID, 10) + "-1"
		for _, ran := range f.tgt.Ran() {
			if ran.ExecID == exec {
				page, err := f.tgt.Log(f.ctx, ran.ContainerID, exec, "")
				return err == nil && slices.Contains(strings.Split(page.Text, "\n"), line)
			}
		}
		return false
	}
}

// A container waits for memory as long as it takes: no start limit runs
// while it is queued for a target or for memory. Memory is asked for
// before the step that declares it, and given back after.
func TestAContainerWaitsForMemoryWithoutALimit(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml",
		strings.Replace(stepsWith("while [ ! -f /workspace/go ]; do sleep 0.05; done"), "memory: 100", "memory: 1500", 1))
	r, _ := f.folded()
	id := r.ID
	// While fetch runs, something else takes 1100 MB of the 2500, so
	// build's 1500 MB wait.
	tgt.Capacity = 2500
	f.until("fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	tgt.Take(1100)
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := f.clock()
	f.until("the build waits for its memory", func() bool {
		for _, ct := range tgt.Containers() {
			if ct.RequestedMB == 1500 && ct.GrantedMB < 1500 {
				return true
			}
		}
		return false
	})
	c.add(checkout.DefaultStartTimeout * 3)
	f.pass()
	f.pass()
	for _, s := range f.steps(id) {
		if s.State.String() == apigen.ReleaseStepStateFailed.String() || s.Attempt > 1 {
			t.Fatalf("a step waiting for memory was timed out: %+v", s)
		}
	}
	// No gate holds it: the container is kept past its idle time.
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
		t.Fatalf("a container waiting for memory was ended: %+v", cs)
	}
	// A restart forgets the held command, which never ran: it is asked
	// again, and costs no attempt.
	f.restart()
	f.pass()
	f.pass()
	tgt.Take(-1100)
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
	if b := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSucceeded.String() || b.Attempt != 1 {
		t.Fatalf("%+v", b)
	}
	// Idle, then work again: the container is no longer idle.
	f.pass()
	f.fold(f.request(id), requests.Folded, nil)
	f.pass()
	f.until("the new fold is ready", f.all(id, checkout.Ready))
}

// A request's container holds a step's memory while that step runs: also
// the container made again for a newer fold (-c2), after the first one
// already ran steps (qits-3945: rel-qargs-rr-19-c2 ran entity-exposure,
// 3000 MB, at 0 MB under the checkout's 1 GiB). The step grows it by a
// resize.
func TestARequestContainerHoldsItsStepsMemoryWhileItRuns(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "build:\n"+
		"  - name: entity-exposure\n    memory: 3000\n    timeout: 60\n    script: |\n"+
		"      while [ ! -f /workspace/go ]; do sleep 0.05; done\n")
	r, _ := f.folded()
	gate := filepath.Join(f.sys.volume, "go")
	holds := func(ref string) {
		t.Helper()
		f.until("entity-exposure runs in "+ref, func() bool {
			cs := requestContainers(tgt)
			return f.stepIs(r.ID, "entity-exposure", apigen.ReleaseStepStateRunning.String())() && len(cs) > 0 &&
				cs[len(cs)-1].State == target.Running
		})
		specs := tgt.Specs()
		if last := specs[len(specs)-1]; !strings.HasSuffix(last.OwnerRef, ref) {
			t.Fatalf("entity-exposure runs in %s, not %s", last.OwnerRef, ref)
		}
		cs := requestContainers(tgt)
		if c := cs[len(cs)-1]; c.RequestedMB < 3000 || c.GrantedMB < 3000 {
			t.Fatalf("%s runs entity-exposure holding %d MB (asked %d)", ref, c.GrantedMB, c.RequestedMB)
		}
		if err := os.WriteFile(gate, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.until("the request is ready", f.all(r.ID, checkout.Ready))
		if err := os.Remove(gate); err != nil {
			t.Fatal(err)
		}
	}
	holds("-c1")
	f.pass()
	f.fold(f.request(r.ID), requests.Folded, nil)
	f.pass()
	holds("-c2")
}

// A container made for a checkout (0 MB) asks for no memory, even while a
// 6000 MB step of its worktree waits behind it, and the checkout runs while
// that step waits for its memory (qits-3945: qrels-rr-109's checkout, step
// 65709, waited forever on a container made asking 6g, holding the
// object-store lock).
func TestACheckoutsContainerAsksForNoMemoryOfTheStepsBehindIt(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	f.until("the request is ready", f.all(id, checkout.Ready))
	// Its container is gone: the next step makes the request's one again.
	specs, cs := tgt.Specs(), requestContainers(tgt)
	spec := specs[len(specs)-1]
	if len(cs) != 1 {
		t.Fatalf("%d containers", len(cs))
	}
	if err := tgt.End(f.ctx, cs[0].ID, "gone"); err != nil {
		t.Fatal(err)
	}
	lease := func(ref string, mb int) system.StepLease {
		return system.StepLease{OwnerRef: ref, WorkKey: spec.WorkKey, ProjectID: spec.ProjectID, Image: spec.Image,
			User: spec.User, Env: map[string]string{"QITS_RELEASE_STEP": "true"}, MemoryMB: mb,
			Place: apigen.ReleaseStepPlaceContainer.String(), TimeoutSeconds: 60}
	}
	p := checkout.Pipeline(f.s)
	// The 6000 MB step is asked for first and waits: its container is not made.
	big := lease("step-999998-1", 6000)
	f.broken.breakNext("Start", 1)
	if _, err := p.StartStep(f.ctx, big); err == nil {
		t.Fatal("the broken start made a container")
	}
	// The checkout's 1000 MB fit; the 6000 MB step beside it does not.
	tgt.Capacity = 8000
	tgt.Take(2000)
	tgt.Hold = true
	co := lease("step-999999-1", 0)
	if _, err := p.StartStep(f.ctx, co); err != nil {
		t.Fatal(err)
	}
	cs = requestContainers(tgt)
	if c := cs[len(cs)-1]; len(cs) != 2 || c.State != target.Starting || c.RequestedMB != 0 {
		t.Fatalf("the checkout's container was made asking for %d MB: %+v", c.RequestedMB, cs)
	}
	tgt.Release()
	if l, err := p.StartStep(f.ctx, co); err != nil || l.State == system.Queued {
		t.Fatalf("the checkout waits: %+v %v", l, err)
	}
	if l, err := p.StartStep(f.ctx, big); err != nil || l.State != system.Queued ||
		!strings.Contains(l.Detail, "waits for 7000 MB") {
		t.Fatalf("the 6000 MB step does not wait for its memory: %+v %v", l, err)
	}
}

// A step whose container's node downloads the image says so, and never that it
// waits for release memory (qits-4735).
func TestAStepSaysThatItsNodeDownloadsTheImage(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Hold = true
	f.until("the first step waits for its container", func() bool {
		return len(tgt.Containers()) > 1 && f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).State.String() == apigen.ReleaseStepStateLeased.String()
	})
	tgt.Says("pulling registry.x/qits/build-images/release-tools@sha256:51 since 2026-12-22T15:30:13Z")
	want := "Waiting: its node downloads the image release-tools since 2026-12-22T15:30:13Z"
	f.until("the step names the download", func() bool {
		return detail(f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).Detail) == want
	})
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	tgt.Says("")
	tgt.Release()
	f.until("the step runs", func() bool {
		s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer)
		return s.StartedAt != nil && !strings.Contains(detail(s.Detail), "downloads")
	})
}

func TestWhatADownloadIsCalled(t *testing.T) {
	for in, want := range map[string]string{
		"pulling registry.x/qits/workspace:1.2 since 2026-10-27T19:55:49Z": "its node downloads the image workspace:1.2 since 2026-10-27T19:55:49Z",
		"pulling registry.x:5000/a/release-tools@sha256:51":                "its node downloads the image release-tools",
		"waits to grow to 320 MB of release memory: target x is busy":      "",
		"": "",
	} {
		if got := checkout.Downloads(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// A request's container queued for a target is not timed out either.
func TestAQueuedContainerIsNotTimedOut(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Queue = true
	c := f.clock()
	f.until("the fetch waits for its container", func() bool {
		return len(tgt.Containers()) > 1 && f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).LeaseID != nil
	})
	c.add(checkout.DefaultStartTimeout * 3)
	f.pass()
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer); s.Attempt != 1 || s.State.String() == apigen.ReleaseStepStateFailed.String() || tgt.Starts() != 1 {
		t.Fatalf("a queued container was timed out: %+v", s)
	}
	// A restart forgets the held command; the step still waits.
	f.restart()
	f.pass()
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer); s.Attempt != 1 || s.State.String() == apigen.ReleaseStepStateFailed.String() {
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
		return tgt.Starts() == 1 && f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).LeaseID != nil
	})
	for attempt := 1; attempt <= checkout.MaxStartRetries+1; attempt++ {
		f.pass()
		c.add(checkout.DefaultStartTimeout - time.Second)
		f.restart()
		f.pass()
		if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer); s.Attempt != int32(attempt) || s.State.String() == apigen.ReleaseStepStateFailed.String() {
			t.Fatalf("timed out early: %+v", s)
		}
		c.add(2 * time.Second)
		f.pass()
		f.pass()
	}
	s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer)
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "its lease was granted and never started on target-1") {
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
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// RUNNING says that the command was started, not that it printed yet.
	// The clock stands still until it did (qits-4379): it never ends, so
	// goOn cannot tell.
	f.until("the fetch printed its line", f.printed(id, "fetch", "started"))
	c.add(61*time.Second + time.Minute + time.Second)
	f.pass()
	s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "ran longer than its limit of 60 s") ||
		!strings.Contains(detail(s.Detail), "started") {
		t.Fatalf("%s: %+v", detail(s.Detail), s)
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
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	f.restart()
	f.pass()
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.Attempt != 1 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if tgt.Starts() != 1 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A restart reads back the memory of the command running in a request's
// container: the next command asks for it on top of its own, so the
// container is never resized down under the running one (qits-3717).
func TestARestartKeepsTheMemoryOfARunningContainerStep(t *testing.T) {
	f, tgt, id := pipelinedAfter(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	f.restart()
	specs := tgt.Specs()
	spec := specs[len(specs)-1]
	other := system.StepLease{OwnerRef: "step-999999-1", WorkKey: spec.WorkKey, ProjectID: spec.ProjectID,
		Image: spec.Image, User: spec.User, Env: map[string]string{"QITS_RELEASE_STEP": "true"}, MemoryMB: 10,
		Place: apigen.ReleaseStepPlaceContainer.String(), TimeoutSeconds: 60}
	if _, err := checkout.Pipeline(f.s).StartStep(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	// fetch declares 1 MB; the other command 10. The container keeps the
	// 1000 MB of the step before fetch (keep, qits-4219), which holds both.
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].RequestedMB < 11 || cs[0].GrantedMB < 11 {
		t.Fatalf("the container was not asked for both commands' memory: %+v", cs)
	}
	for _, r := range f.broken.resizes() {
		if r.mb < 11 && r.mb > 0 {
			t.Fatalf("the container was resized under both commands: %+v", f.broken.resizes())
		}
	}
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// A restart reads back the memory of the command running in a request's
// container before the barrier pass gives any back: the pass never
// resizes the container down under it (qits-3738).
func TestARestartKeepsTheMemoryOfARunningContainerStepFromTheBarrierPass(t *testing.T) {
	f, tgt, id := pipelinedAfter(t, 2, "while [ ! -f /workspace/go ]; do sleep 0.05; done")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	f.restart()
	// The preparer waits for memory, so the container gives back what it
	// keeps (qits-4219), but never what fetch runs under.
	tgt.Capacity = 1500
	if c, err := tgt.Resize(f.ctx, preparerOf(t, tgt).ID, 1000); err != nil || c.GrantedMB != 0 {
		t.Fatalf("the preparer does not wait: %+v %v", c, err)
	}
	if err := checkout.Barriers(f.s, f.ctx); err != nil {
		t.Fatal(err)
	}
	// fetch declares 1 MB.
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].RequestedMB != 1 {
		t.Fatalf("the barrier pass gave back the memory of a running command: %+v", cs)
	}
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// A container the target lost runs its step again in a new one.
func TestALostContainerRunsItsStepAgain(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "if [ ! -f /workspace/lost-once ]; then touch /workspace/lost-once; sleep 600; fi")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// RUNNING is the command started, not its script past its first line:
	// lost before it made the mark, the second attempt made it and slept
	// out the test (qits-3976).
	f.until("the fetch made its mark", func() bool {
		_, err := os.Stat(filepath.Join(f.sys.volume, "lost-once"))
		return err == nil
	})
	for _, ct := range requestContainers(tgt) {
		tgt.Lose(ct.ID)
	}
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.Attempt != 2 {
		t.Fatalf("%+v", s)
	}
	if tgt.Starts() != 2 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A command that is lost while its container runs on, as the step daemon says
// of one the node mirror was stopped under (qits-5518), runs again there and
// rejects nothing.
func TestACommandLostInALiveContainerRunsAgain(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.broken.mu.Lock()
	f.broken.lost = map[int]string{77: "the node mirror was replaced while it ran"}
	f.broken.mu.Unlock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("if [ ! -f /workspace/lost-once ]; then touch /workspace/lost-once; exit 77; fi"))
	r, _ := f.folded()
	saw := false
	f.until("the request is ready", func() bool {
		if !f.all(r.ID, checkout.Ready)() {
			for _, s := range f.steps(r.ID) {
				if s.State.String() == apigen.ReleaseStepStateFailed.String() {
					t.Fatalf("a step failed: %+v: %s", s, detail(s.Detail))
				}
				saw = saw || strings.Contains(detail(s.Detail), "the node mirror was replaced while it ran); it runs again")
			}
			return false
		}
		return true
	})
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.Attempt != 2 || tgt.Starts() != 1 || !saw {
		t.Fatalf("%+v, %d containers, said why: %v", s, tgt.Starts(), saw)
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

// containerEnds are the details of the request's containers that ended,
// oldest first.
func (f *fixture) containerEnds(id string) []string {
	f.t.Helper()
	rows, err := f.s.DB.Query(f.ctx, "select coalesce(detail, '') from release_container where request_id = $1 and state <> 'LIVE' order by id", id)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// waitsAt says whether the fold's first build step waits at a gate
// saying hold; false while there is no fold worktree yet.
func (f *fixture) waitsAt(id, hold string) func() bool {
	return func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				return strings.Contains(detail(f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstOfBuild).Detail), hold)
			}
		}
		return false
	}
}

// kept fails unless the request's one container is live at the memory
// floor: it asks for no release memory.
func kept(t *testing.T, tgt *targettest.Fake, why string) {
	t.Helper()
	cs := requestContainers(tgt)
	if len(cs) != 1 || cs[0].State == target.Ended || cs[0].RequestedMB != 0 {
		t.Fatalf("%s: %+v", why, cs)
	}
}

// A green fold waiting for an approval not given yet ends its container
// after its idle time (qits-4250); one whose request ends goes before the
// volume does.
func TestAContainerEndsForAnApprovalNotGivenYet(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.approval = true
	g.mu.Unlock()
	f.pass()
	kept(t, tgt, "ended before its idle time")
	c.add(3 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("a container waiting for an approval was kept: %+v", cs)
	}
	if ends := f.containerEnds(id); len(ends) != 1 || ends[0] != "its fold waits for an approval not given yet" {
		t.Fatalf("ends: %q", ends)
	}

	// A request that ends takes its container with it.
	g2, tgt2, id2 := pipelined(t, 2, "sleep 600")
	g2.until("the fetch runs", g2.stepIs(id2, "fetch", apigen.ReleaseStepStateRunning.String()))
	g2.setState(id2, requests.Withdrawn, nil)
	g2.until("the volume goes", func() bool {
		v := g2.view(id2).Volume
		return v != nil && v.State.String() == apigen.ReleaseVolumeStateReleased.String()
	})
	for _, ct := range requestContainers(tgt2) {
		if ct.State != target.Ended {
			t.Fatalf("the withdrawn request's container was left: %+v", ct)
		}
	}
	if ends := g2.containerEnds(id2); len(ends) != 1 || ends[0] != "the request ended" {
		t.Fatalf("ends: %q", ends)
	}
}

// The automations gate and the upstream gate keep the request's container
// at the memory floor, past the old idle end (qits-4250): the build runs
// in it once the gate opens, with no new container.
func TestAGateKeepsTheContainerAtTheFloor(t *testing.T) {
	parallel(t)
	for _, hold := range []string{"the automations gate: lint runs", "the upstream-in-flight gate: qits-x-rr-3 releases"} {
		t.Run(hold, func(t *testing.T) {
			f := newFixture(t)
			tgt := f.usePipeline(2)
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			c := f.clock()
			g := f.s.Gates.(*gates)
			g.mu.Lock()
			g.hold = hold
			g.mu.Unlock()
			r, _ := f.folded()
			id := r.ID
			f.until("the build waits at the gate", f.waitsAt(id, hold))
			f.pass()
			kept(t, tgt, "at the gate")
			for range 3 {
				c.add(15 * time.Minute)
				f.pass()
				kept(t, tgt, "idle at the gate")
			}
			g.mu.Lock()
			g.hold = ""
			g.mu.Unlock()
			f.until("the request is ready", f.all(id, checkout.Ready))
			if tgt.Starts() != 1 {
				t.Fatalf("%d containers: %+v", tgt.Starts(), requestContainers(tgt))
			}
			if ends := f.containerEnds(id); len(ends) != 0 {
				t.Fatalf("ends: %q", ends)
			}
		})
	}
}

// A container that idles longer than the idle cap ends, whatever it waits
// for; the request gets a new one when it can run (qits-4250). The cap is
// a setting (QITS_RELEASE_CONTAINER_IDLE_CAP).
func TestAnIdleContainerEndsAtTheIdleCap(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.s.IdleCap = 20 * time.Minute
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	c := f.clock()
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.hold = "the automations gate: lint runs"
	g.mu.Unlock()
	r, _ := f.folded()
	id := r.ID
	f.until("the build waits at the gate", f.waitsAt(id, "lint runs"))
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	kept(t, tgt, "ended before the cap")
	c.add(18 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("a container idle past the cap was kept: %+v", cs)
	}
	if ends := f.containerEnds(id); len(ends) != 1 || ends[0] != "it idled at the memory floor for the idle cap" {
		t.Fatalf("ends: %q", ends)
	}
	g.mu.Lock()
	g.hold = ""
	g.mu.Unlock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	if tgt.Starts() != 2 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A request with nothing left to run and no approval pending keeps its
// container at the floor (qits-4250): it ends with the request, or at the
// idle cap, never after the old 2 minutes.
func TestADoneRequestKeepsItsContainerUntilItEnds(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.pass()
	for range 3 {
		c.add(15 * time.Minute)
		f.pass()
		kept(t, tgt, "a done request's container")
	}
	f.setState(id, requests.Withdrawn, nil)
	f.until("the volume goes", func() bool {
		v := f.view(id).Volume
		return v != nil && v.State.String() == apigen.ReleaseVolumeStateReleased.String()
	})
	if ends := f.containerEnds(id); len(ends) != 1 || ends[0] != "the request ended" {
		t.Fatalf("ends: %q", ends)
	}
}

// A new fold that waits at a gate ends the old fold's container after its
// idle time: the new fold gets a new one (qits-4250).
func TestANewFoldAtAGateEndsTheOldFoldsContainer(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	c := f.clock()
	f.until("the request is ready", f.all(id, checkout.Ready))
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.hold = "the automations gate: lint runs"
	g.mu.Unlock()
	f.fold(f.request(id), requests.Folded, nil)
	f.until("the new build waits at the gate", func() bool {
		s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstOfBuild)
		return s.Generation == 2 && strings.Contains(detail(s.Detail), "lint runs")
	})
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State != target.Ended {
		t.Fatalf("the old fold's container was kept: %+v", cs)
	}
	if ends := f.containerEnds(id); len(ends) != 1 || ends[0] != "a newer fold replaced the one it built" {
		t.Fatalf("ends: %q", ends)
	}
	g.mu.Lock()
	g.hold = ""
	g.mu.Unlock()
	f.until("the new fold is ready", f.all(id, checkout.Ready))
	if tgt.Starts() != 2 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A request that cannot run (CONFLICTED: its next steps are queued and the
// step pass starts none of them) gives its container back after its idle
// time, and keeps its volume: its fold is gone (qits-4250). A running step
// is never cut for it, and the next fold takes a new container (qits-3740).
func TestAConflictedRequestGivesItsContainerBack(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	// fetch runs past the idle time, within its own limit.
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(
		stepsWith("while [ ! -f /workspace/go ]; do sleep 0.05; done"), "timeout: 60", "timeout: 3600", 1))
	r, _ := f.folded()
	id := r.ID
	c := f.clock()
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	f.setState(id, requests.Conflicted, nil)

	// A running step keeps the container, however long the request has
	// been conflicted.
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	c.add(3 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
		t.Fatalf("a container with a running step was ended: %+v", cs)
	}
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.State.String() != apigen.ReleaseStepStateRunning.String() || s.Attempt != 1 {
		t.Fatalf("the running step was cut: %+v", s)
	}
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.until("the fetch is done", f.stepIs(id, "fetch", apigen.ReleaseStepStateSucceeded.String()))
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build"); s.State.String() != apigen.ReleaseStepStateQueued.String() {
		t.Fatalf("a conflicted request started a step: %+v", s)
	}

	// Nothing of it can start now: the container goes after its idle time.
	f.pass()
	if cs := requestContainers(tgt); len(cs) != 1 || cs[0].State == target.Ended {
		t.Fatalf("ended before its idle time: %+v", cs)
	}
	c.add(3 * time.Minute)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("a conflicted request kept its container: %+v", cs)
	}
	if ends := f.containerEnds(id); len(ends) != 1 || ends[0] != "its fold can no longer be built" {
		t.Fatalf("ends: %q", ends)
	}
	if v := f.view(id).Volume; v == nil || v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("the volume went with the container: %+v", v)
	}

	// It folds again: a new container runs the new fold.
	f.fold(f.request(id), requests.Folded, nil)
	f.until("the new fold is ready", f.all(id, checkout.Ready))
	if tgt.Starts() != 2 {
		t.Fatalf("%d containers", tgt.Starts())
	}
}

// A target that runs as many commands as it may keeps the command waiting; it
// runs later, in the same attempt.
func TestABusyTargetKeepsTheCommandWaiting(t *testing.T) {
	f, _, id := pipelined(t, 2, "true")
	f.broken.breakNext("RunBusy", 3)
	f.until("the request is ready", f.all(id, checkout.Ready))
	for _, s := range f.steps(id) {
		if s.Attempt != 1 {
			t.Fatalf("%+v", s)
		}
	}
}

// A target that refuses a command for now (qits-3601: the runner has not
// made the request's directory yet) keeps it waiting, in the same attempt:
// it is never read as lost.
func TestATargetNotReadyKeepsTheCommandWaiting(t *testing.T) {
	f, _, id := pipelined(t, 2, "true")
	f.broken.breakNext("RunNotReady", 3)
	f.until("the request is ready", f.all(id, checkout.Ready))
	for _, s := range f.steps(id) {
		if s.Attempt != 1 {
			t.Fatalf("%+v", s)
		}
	}
}

// A step of another tag of the tools image gets a container of its own: the
// request's container goes once nothing runs in it, and the next one is made.
func TestAStepOfAnotherToolsImageGetsAContainerOfItsOwn(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"),
		"  - name: build\n", "  - name: build\n    image: "+dsl.ImagePrefix+"release-tools:other\n", 1))
	r, _ := f.folded()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", b)
	}
	cs := requestContainers(tgt)
	if len(cs) < 2 || cs[0].State != target.Ended {
		t.Fatalf("%+v", cs)
	}
	if ends := f.containerEnds(r.ID); len(ends) == 0 || ends[0] != "a step of another image is next" {
		t.Fatalf("ends: %q", ends)
	}
}

// A step of any image but the tools image fails when it is planned
// (qits-5338): a request's container runs its steps through the step daemon,
// which only the tools image carries. No container of that image is asked
// for, and the message names the image.
func TestAStepOfAnotherImageFailsWhenPlanned(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", strings.Replace(stepsWith("true"),
		"  - name: build\n", "  - name: build\n    image: "+dsl.ImagePrefix+"other:1\n", 1))
	r, _ := f.folded()
	f.until("the build fails", f.stepIs(r.ID, "build", apigen.ReleaseStepStateFailed.String()))
	b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if !strings.Contains(detail(b.Detail), "the step names the image "+dsl.ImagePrefix+"other:1") ||
		!strings.Contains(detail(b.Detail), "tools image "+f.s.ToolsImage+" alone") || b.LeaseID != nil {
		t.Fatalf("%+v: %s", b, detail(b.Detail))
	}
	for _, sp := range tgt.Specs() {
		if !target.SameImage(sp.Image, f.s.ToolsImage) {
			t.Fatalf("a container of %s was asked for", sp.Image)
		}
	}
}

// A target that does not answer is asked again: every call of the runner
// fails once along the way, and the request still gets ready, its
// container still ends (here for an approval not given yet).
func TestATargetThatDoesNotAnswerIsAskedAgain(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "sleep 0.2")
	c := f.clock()
	g := f.s.Gates.(*gates)
	g.mu.Lock()
	g.approval = true
	g.mu.Unlock()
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
	if b := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", b)
	}
}

// The runner answers no log and no lease for what it does not know.
func TestTheRunnerAnswersNothingForWhatItDoesNotKnow(t *testing.T) {
	f, _, _ := pipelined(t, 2, "true")
	p := checkout.Pipeline(f.s)
	ctx := t.Context()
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
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	// Cancelled before it left its mark, the new fold's fetch would sleep.
	f.until("the fetch sleeps", func() bool {
		_, err := os.Stat(filepath.Join(f.sys.volume, "slept"))
		return err == nil
	})
	run := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	f.fold(f.request(id), requests.Folded, nil)
	f.until("the fetch is superseded", func() bool {
		for _, s := range f.steps(id) {
			if s.ID == run.ID {
				return s.State.String() == apigen.ReleaseStepStateSuperseded.String()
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
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	run := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "fetch")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	p := checkout.Pipeline(f.s)
	if _, err := p.StartStep(gone, system.StepLease{OwnerRef: "step-999-1", WorkKey: "rel-qx-rr-1", Place: apigen.ReleaseStepPlaceContainer.String()}); err == nil {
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
		return tgt.Starts() == 1 && f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).LeaseID != nil
	})
	f.pass()
	c.add(checkout.DefaultStartTimeout + time.Second)
	f.pass()
	if cs := requestContainers(tgt); cs[0].State != target.Ended {
		t.Fatalf("the container that never started was left: %+v", cs)
	}
	tgt.Release()
	f.until("the request is ready", f.all(id, checkout.Ready))
	if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer); s.Attempt != 2 {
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

// The registries' addresses are a container's own, never a command's: the
// runner puts its node's in place of a spec's (which add the node's
// bearer), and a command that named the public ones overrode them and got
// 401, as a step has no token for them (qits-3601).
func TestTheRegistriesAreTheContainersOwn(t *testing.T) {
	f := newFixture(t)
	// The lockfile check runs in the preparer: it says what it reads there.
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\necho \"goproxy: $GOPROXY central: $QITS_MAVEN_CENTRAL_URL\"\n" +
		"exec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt := f.usePipeline(2)
	node := map[string]string{"GOPROXY": "http://node.test/go", "QITS_MAVEN_CENTRAL_URL": "http://node.test/central"}
	tgt.PreparerEnv = node
	f.repo.Commit("main", ".config/qits/release-steps.yml", `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      echo "goproxy: $GOPROXY"
build:
  - name: build
    memory: 100
    script: 'echo "goproxy: $GOPROXY"'
`)
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))

	registries := f.s.Platform.Registries()
	fetched, built := 0, 0
	for _, ran := range tgt.Ran() {
		for k := range registries {
			if _, ok := ran.Env[k]; ok {
				t.Fatalf("%s names %s itself", ran.ExecID, k)
			}
		}
		switch log := logOfRun(t, tgt, ran); {
		case strings.Contains(ran.Script, "prologue: checkout/check lockfile origins"):
			fetched++
			if !ran.Preparer || !strings.Contains(log, "goproxy: http://node.test/go central: http://node.test/central") {
				t.Fatalf("the preparer's command did not read its container's addresses:\n%s", log)
			}
		case strings.Contains(ran.Script, "prologue: build/build"), strings.Contains(ran.Script, "prologue: dependencies/fetch"):
			built++
			if !strings.Contains(log, "goproxy: "+registries["GOPROXY"]) {
				t.Fatalf("the container's command did not read its container's addresses:\n%s", log)
			}
			// the registries, and the ask for its own image builder (qits-4015)
			got := tgt.EnvOf(ran.ContainerID)
			if len(got) != len(registries)+1 || got["GOPROXY"] != registries["GOPROXY"] || got[checkout.ImageBuilderEnv] != checkout.ImageBuilderRootless {
				t.Fatalf("the request container's spec: %v", got)
			}
		}
	}
	if fetched == 0 || built == 0 {
		t.Fatalf("%d fetched, %d built", fetched, built)
	}
	// The request's container names its repository, so the target mounts
	// the node git mirror's objects of it (qits-3545).
	for _, s := range tgt.Specs() {
		if s.ProjectID != "project-1" || s.Repository != "qits-x" {
			t.Fatalf("the request container's spec names %q/%q", s.ProjectID, s.Repository)
		}
	}
}

// A checkout step of the repository's own would run in the preparer, as the
// user of every request's platform steps: its fold is refused, saying where
// the step belongs, and nothing of it runs (qits-4387).
func TestARepositorysCheckoutStepIsRefusedBeforeAnythingRuns(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", "checkout:\n  - name: probe\n    script: 'true'\n"+spyStep)
	r, sha := f.folded()
	f.until("the fold is refused", f.all(r.ID, checkout.Failed))
	f.pass()
	want := `.config/qits/release-steps.yml:2: checkout step "probe": the checkout phase is the platform's; a repository's own steps belong in the dependencies phase`
	v := f.verdictOf(r.ID, sha)
	if v.State != requests.VerdictRed || detail(v.Reason) != checkout.FailPlan || detail(v.Detail) != want {
		t.Fatalf("the verdict: %s %s %q", v.State, detail(v.Reason), detail(v.Detail))
	}
	if len(tgt.Ran()) != 0 {
		t.Fatalf("%d commands ran", len(tgt.Ran()))
	}
}

// A request in SOURCE_MISSING (or CONFLICTED) holds no valid fold: even
// when a previous fold left a merged_sha on the row, the standing checkout
// neither syncs worktrees nor runs checkouts or automations for it until a
// new fold lands cleanly.
func TestSourceMissingDoesNotSyncOrRunCheckout(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", spyStep)
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	// Transition to SOURCE_MISSING while merged_sha is still populated from
	// the earlier fold, before sync has run.
	if _, err := f.s.DB.Exec(f.ctx, `update release_request set state = $1 where id = $2`, requests.SourceMissing, r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.pass()
	if got := len(f.view(r.ID).Worktrees); got != 0 {
		t.Fatalf("SOURCE_MISSING synced %d worktrees", got)
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "cli-tapes", f.mergedSha(r.ID)); err == nil {
		t.Fatal("RunAutomation accepted a SOURCE_MISSING request")
	}
	if len(tgt.Ran()) != 0 {
		t.Fatalf("SOURCE_MISSING ran %d commands", len(tgt.Ran()))
	}
	// If a fold was already synced and queued before transitioning to
	// SOURCE_MISSING, queued steps stop starting once it becomes SOURCE_MISSING.
	if _, err := f.s.DB.Exec(f.ctx, `update release_request set state = $1 where id = $2`, requests.Folded, r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if _, err := f.s.DB.Exec(f.ctx, `update release_request set state = $1 where id = $2`, requests.SourceMissing, r.ID); err != nil {
		t.Fatal(err)
	}
	ranBefore := len(tgt.Ran())
	f.pass()
	f.pass()
	if len(tgt.Ran()) != ranBefore {
		t.Fatalf("SOURCE_MISSING started new commands (%d -> %d)", ranBefore, len(tgt.Ran()))
	}
}

// Concurrent container steps of one request that name different images (two
// tags of the tools image) do not kill each other's STARTING container before
// either can run.
func TestConcurrentDifferentImagesDoNotThrashStartingContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	// No dependency step: it would run in the request's container
	// (qits-3510), which this test holds STARTING.
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	f.repo.Commit("ticket/qits-1", "a.go", "package a\n")
	f.s.AutomationSteps = func(kind string) ([]dsl.PlanStep, bool) {
		img := dsl.DefaultImage
		if kind == "alt-img" {
			img = dsl.ImagePrefix + "release-tools:alt"
		}
		return []dsl.PlanStep{{
			Phase: dsl.Automation, Name: "run " + kind, Owner: dsl.OwnerPlatform,
			Image: img, User: dsl.DefaultUser, MemoryMB: 100, LimitMB: 100, TimeoutSeconds: 60,
			Script: "echo ok",
		}}, true
	}
	r := f.open(requests.Pending, "ticket/qits-1")
	f.fold(r, requests.Folded, nil)
	sha := f.mergedSha(r.ID)
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "default-img", sha); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "alt-img", sha); err != nil {
		t.Fatal(err)
	}
	tgt.Hold = true
	leased := func(name string) bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == name && s.LeaseID != nil {
				return true
			}
		}
		return false
	}
	f.until("both automation run steps wait for a request container", func() bool {
		return tgt.Starts() >= 1 && leased("run default-img") && leased("run alt-img")
	})
	startsBefore := tgt.Starts()
	// Several passes while the first container is still STARTING must not
	// end and recreate containers back and forth.
	for range 5 {
		f.pass()
	}
	if tgt.Starts() != startsBefore {
		t.Fatalf("starting container thrashed across passes: %d -> %d starts", startsBefore, tgt.Starts())
	}
	// Releasing the container lets every worktree complete without thrashing
	// (default-img -> alt-img -> fold's build in default-img: at most 3 starts).
	tgt.Release()
	f.until("all worktrees ready", f.all(r.ID, checkout.Ready))
	if tgt.Starts() > 3 {
		t.Fatalf("expected at most 3 containers, got %d", tgt.Starts())
	}
}

// A buildkit "build image" step runs as a command in the request's own
// container, with BuildKit of its own, never as an IMAGE_BUILD lease on the
// node's shared builder (qits-4015; qits-3379 ran it there). It carries the
// build args the shared builder had.
func TestImageBuildRunsInTheRequestContainerNotOnTheSharedBuilder(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", `build:
  - name: compile
    memory: 100
    script: 'echo compiled'
  - name: build image
    memory: 4000
    buildkit: true
    script: 'echo unused'
`)
	f.repo.Commit("main", "Dockerfile", "FROM scratch\n")
	r, sha := f.folded()
	f.until("the fold completes", f.all(r.ID, checkout.Ready))
	if n := len(f.imageLeases()); n != 0 {
		t.Fatalf("%d IMAGE_BUILD leases on the shared builder, want none", n)
	}
	own := 0
	for _, ran := range tgt.Ran() {
		if strings.Contains(ran.Script, checkout.OwnBuildScript) {
			own++
			if ran.Preparer {
				t.Fatalf("the image build ran in the preparer: %+v", ran)
			}
		}
	}
	if own != 1 {
		t.Fatalf("%d image builds ran in the request's container, want 1", own)
	}
	args := builds(t, dir, "args")
	if len(args) != 1 || !strings.Contains(args[0], "build-arg:QITS_DOMAIN="+f.s.Platform.Domain) {
		t.Fatalf("the build was not given QITS_DOMAIN: %v", args)
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("expected GREEN verdict, got %+v", v)
	}
}

// A superseded/ending step whose container was still QUEUED across a service
// restart never started on the target; Step must report it gone rather than
// returning QUEUED forever and deadlocking the next move.
func TestAnEndingStepOnAQueuedContainerFinishesAfterRestart(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "true")
	tgt.Queue = true
	f.until("the step waits for its queued container", func() bool {
		return len(tgt.Containers()) > 1 && f.step(id, apigen.ReleaseWorktreeKindFold.String(), firstInContainer).LeaseID != nil
	})
	// Restart forgets the in-memory pending map while the container is still QUEUED.
	f.restart()
	// Superseding the fold moves the worktree to generation 2 while step 1 is ENDING.
	f.repo.Commit("ticket/qits-1", "b.go", "package b\n")
	f.fold(f.request(id), requests.Folded, nil)
	f.until("move 1 ending step becomes SUPERSEDED even while container stays QUEUED", func() bool {
		for _, s := range f.steps(id) {
			if s.Step == firstInContainer && s.Generation == 1 {
				return s.State.String() == apigen.ReleaseStepStateSuperseded.String()
			}
		}
		return false
	})
}

// waitingSteps are the repository's steps with a preparer step that runs
// until the volume holds the file go, then two more preparer steps.
const waitingSteps = `dependencies:
  - name: fetch
    key: [deps.txt]
    script: |
      while [ ! -f /workspace/go ]; do sleep 0.05; done
  - name: fetch more
    key: [deps.txt]
    script: 'true'
  - name: fetch the rest
    key: [deps.txt]
    script: 'true'
build:
  - name: build
    memory: 1
    script: 'true'
`

// overlap plays a rolling deploy (qits-3876): the old replica starts a
// request's preparer command, the new one reads it to its end, and the old
// one is left to drive the request alone. It answers the old replica's
// service; f.s is it again.
func (f *fixture) overlap(id string) {
	f.t.Helper()
	f.until("the old replica runs the fetch", func() bool {
		for _, s := range f.steps(id) {
			if s.Step == "fetch" && s.State.String() == apigen.ReleaseStepStateRunning.String() {
				return true
			}
		}
		return false
	})
	old := f.s
	f.restart()
	if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.until("the new replica reads the fetch to its end", func() bool {
		for _, s := range f.steps(id) {
			if s.Step == "fetch" && s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
				return false
			}
		}
		return true
	})
	f.s = old
}

// A replica gives back the preparer turn of a command another replica read
// to its end: the request's next preparer command runs (qits-3876: as
// qits-release rolled out, qorcs-rr-15, qlana-rr-33 and qplam-rr-23 each
// kept a step LEASED and never started for four hours, their folds in
// CHECKOUT and DEPENDENCIES).
func TestAReplicaGivesBackThePreparerTurnAnotherReplicaSawEnd(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(4)
	f.repo.Commit("main", ".config/qits/release-steps.yml", waitingSteps)
	r, _ := f.folded()
	f.overlap(r.ID)
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	for _, name := range []string{"fetch more", "fetch the rest"} {
		if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), name); s.State.String() != apigen.ReleaseStepStateSucceeded.String() || s.Attempt != 1 {
			t.Fatalf("%s: %+v", name, s)
		}
	}
}

// ranIn says where the newest command of a step of the fold ran, and that it
// took one attempt.
func (f *fixture) ranIn(id, name string) string {
	f.t.Helper()
	s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), name)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || s.Attempt != 1 {
		f.t.Errorf("%s: %s after %d attempts: %s", name, s.State, s.Attempt, detail(s.Detail))
	}
	place := "nowhere"
	for _, r := range f.tgt.Ran() {
		if strings.HasPrefix(r.ExecID, fmt.Sprintf("step-%d-", s.ID)) {
			if place != "nowhere" {
				f.t.Errorf("%s ran twice", name)
			}
			place = map[bool]string{true: apigen.ReleaseStepPlacePreparer.String(), false: apigen.ReleaseStepPlaceContainer.String()}[r.Preparer]
		}
	}
	return place
}

// qits-4252: a step starts, and is looked for, in the place its job was
// planned in, whatever the rule of the binary that reads it says. Here the
// jobs are stored in the other place than this binary plans them in, as a
// binary with another rule leaves them: a rolling deploy with the step in
// flight, and a restart, each finish it in one attempt. What is handed a
// token still runs in the preparer.
func TestAStepInFlightKeepsItsPlaceThroughADeploy(t *testing.T) {
	parallel(t)
	for name, deploy := range map[string]func(f *fixture, id string){
		"two replicas": func(f *fixture, id string) { f.overlap(id) },
		"a restart": func(f *fixture, id string) {
			f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
			f.restart()
			f.pass()
			f.pass()
			if err := os.WriteFile(filepath.Join(f.sys.volume, "go"), nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		for planned, stored := range map[string]string{apigen.ReleaseStepPlaceContainer.String(): apigen.ReleaseStepPlacePreparer.String(), apigen.ReleaseStepPlacePreparer.String(): apigen.ReleaseStepPlaceContainer.String()} {
			t.Run(name+"/planned in the "+planned, func(t *testing.T) {
				f := newFixture(t)
				f.usePipeline(4)
				f.repo.Commit("main", ".config/qits/release-steps.yml", waitingSteps)
				r, _ := f.folded()
				f.until("the fold is planned", func() bool { return len(f.pipelines(r.ID)) > 0 })
				f.sqlExec("update release_job set place = $1 where place = $2", stored, planned)
				deploy(f, r.ID)
				f.until("the request is ready", f.all(r.ID, checkout.Ready))
				want := map[string]string{ // as the rule plans them, but for the changed jobs
					dsl.CheckoutStepName: apigen.ReleaseStepPlacePreparer.String(),
					"fetch":              apigen.ReleaseStepPlaceContainer.String(), "fetch more": apigen.ReleaseStepPlaceContainer.String(), "build": apigen.ReleaseStepPlaceContainer.String(),
				}
				if stored == apigen.ReleaseStepPlacePreparer.String() {
					want["fetch"], want["fetch more"], want["build"] = stored, stored, stored
				} else {
					want["check migration versions"] = stored
				}
				for step, place := range want {
					if got := f.ranIn(r.ID, step); got != place {
						t.Errorf("%s ran in the %s, want the %s", step, got, place)
					}
				}
			})
		}
	}
}

// A READY request whose release commit is asked for after a rolling deploy
// is committed: its step is not held behind a preparer turn the replica
// kept for a command another one saw end (qits-3876: qorcs-rr-15, READY
// with every gate passed, was never tagged).
func TestAReadyRequestIsCommittedAfterARollingDeploy(t *testing.T) {
	f := newFixture(t)
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	f.usePipeline(4)
	f.repo.Commit("main", ".config/qits/release-steps.yml", waitingSteps)
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Ready, map[string]string{"package.json": packageJSON})
	f.overlap(r.ID)
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	rel := f.cutting(r, sha, nil)
	if out := f.commitUntil(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}
}

// A QA rerun of a fold stuck in its phase, its step asked for and never
// started for a while, resets the fold instead of refusing it; one that
// only just waits is refused as before (qits-3876: qlana-rr-33's rerun
// answered 409 "its fold worktree is CHECKOUT" for hours).
func TestAQARerunResetsAFoldStuckInItsPhase(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.usePipeline(2)
	f.broken.breakNext("RunBusy", 1<<20)
	r, _ := f.folded()
	f.until("the checkout waits for the target", f.stepIs(r.ID, "checkout", apigen.ReleaseStepStateLeased.String()))
	f.pass()
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); !strings.Contains(detail(s.Detail), "the target runs as many commands") {
		t.Fatalf("the wait is not said on the step: %+v", s)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InCheckout {
		t.Fatalf("%+v", w)
	}
	if err := f.s.Rerun(f.ctx, r.ID); !errors.Is(err, checkout.ErrNotRerunnable) {
		t.Fatalf("a rerun of a fold that only just waits: %v", err)
	}
	c.add(11 * time.Minute)
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatalf("a rerun of a stuck fold: %v", err)
	}
	f.broken.mu.Lock()
	f.broken.fail["RunBusy"] = 0
	f.broken.mu.Unlock()
	f.until("the request is ready", f.all(r.ID, checkout.Ready))
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

type syncingTarget struct {
	target.Target
	mu        sync.Mutex
	pending   bool
	synced    int
	busyCalls int
}

func (s *syncingTarget) SyncPreparer(_ context.Context, busy bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pending {
		return nil
	}
	if busy {
		s.busyCalls++
		return nil
	}
	s.pending = false
	s.synced++
	return nil
}

func (s *syncingTarget) PreparerPendingUpdate() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending
}

// When a newer standing preparer image digest is pending, the pipeline pauses
// starting new preparer commands so in-flight ones finish cleanly, then applies
// the preparer update as soon as nothing runs in a preparer.
func TestPipelineDrainsPreparerBeforeUpdatingImage(t *testing.T) {
	f := newFixture(t)
	release := f.heldChecks()
	f.usePipeline(4)
	f.s.System = f.sys
	st := &syncingTarget{Target: f.broken}
	f.s.UsePipeline(st, 4)

	mirrored(f)

	r1, _ := f.folded()
	f.until("r1's parity check runs in preparer", f.stepIs(r1.ID, dsl.PactParityStep, apigen.ReleaseStepStateRunning.String()))

	// A newer release-tools digest arrives while r1's check is running.
	st.mu.Lock()
	st.pending = true
	st.mu.Unlock()

	// Opening a second request while draining holds its checkout in LEASED
	// instead of starting on the stale preparer.
	r2, _ := f.folded()
	f.until("r2 checkout waits for preparer update", f.stepIs(r2.ID, "checkout", apigen.ReleaseStepStateLeased.String()))
	f.pass()
	if s := f.step(r2.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); !strings.Contains(detail(s.Detail), "updating to a newer image") {
		t.Fatalf("expected draining wait detail on r2 checkout, got %+v", s)
	}
	st.mu.Lock()
	busyCalls, synced := st.busyCalls, st.synced
	st.mu.Unlock()
	if busyCalls == 0 || synced != 0 {
		t.Fatalf("expected busy sync without premature replacement: busyCalls=%d synced=%d", busyCalls, synced)
	}

	// Let r1's preparer command finish: SyncPreparer applies the update and
	// both requests complete cleanly.
	release()
	f.until("both requests ready", func() bool {
		return f.all(r1.ID, checkout.Ready)() && f.all(r2.ID, checkout.Ready)()
	})
	st.mu.Lock()
	synced = st.synced
	pending := st.pending
	st.mu.Unlock()
	if synced != 1 || pending {
		t.Fatalf("expected preparer update applied once after drain: synced=%d pending=%v", synced, pending)
	}
}

// Request containers never starve the preparer: a container in which
// nothing runs gives back all but the floor while the preparer of its
// target waits for memory, and no new one starts until the preparer runs
// (qits-3951: a dependency-bump wave on workstation, 2026-12-15 from
// 11:06Z, left 22 idle request containers RUNNING with 44 GB, the preparer
// QUEUED for its 6 GB, and every request's checkout waiting for the
// preparer, for hours). The wave is made here as it stood then: every
// request's container RUNNING, its preparer gone and asked for again on a
// target with room for the containers at their start limit and not for it
// too, every request folded again and its checkout next, and a new
// process. An idle container holds only the floor (qits-4250), so none is
// ended for the preparer: each ends when its request's new fold asks for
// a container.
func TestRequestContainersNeverStarveThePreparer(t *testing.T) {
	const n, preparerMB = 6, 6144
	f := newFixture(t)
	tgt := f.usePipeline(2)
	// A volume of each request's own, as on a target.
	volumes := t.TempDir()
	tgt.Volume = func(key string) string {
		dir := filepath.Join(volumes, key)
		_ = os.MkdirAll(dir, 0o700)
		return dir
	}
	c := f.clock()
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	ids := make([]string, n)
	for i := range ids {
		r, _ := f.folded()
		ids[i] = r.ID
	}
	ready := func() bool {
		for _, id := range ids {
			if !f.all(id, checkout.Ready)() {
				return false
			}
		}
		return true
	}
	f.until("every request is ready", ready)
	live := func() int {
		k := 0
		for _, ct := range requestContainers(tgt) {
			if ct.State != target.Ended {
				k++
			}
		}
		return k
	}
	if live() != n {
		t.Fatalf("%d live request containers, want %d", live(), n)
	}
	for _, ran := range tgt.Ran() {
		if ran.Preparer {
			tgt.Lose(ran.ContainerID)
		}
	}
	tgt.IdleFloorMB = 128
	tgt.SetMemory(n*dsl.FixedLimitMB+preparerMB-1, preparerMB)
	for _, id := range ids {
		f.fold(f.request(id), requests.Folded, nil)
	}
	f.restart()
	checkedOut := func() bool {
		for _, id := range ids {
			if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
				return false
			}
		}
		return true
	}
	f.until("every request's checkout ran", checkedOut)
	f.until("every request is ready again", func() bool {
		f.goOn(c, 30*time.Second)
		return ready()
	})
	for _, id := range ids {
		for _, why := range f.containerEnds(id) {
			if why != "a newer fold replaced the one it built" {
				t.Fatalf("a container of %s ended: %q", id, why)
			}
		}
	}
}

// qits-3510: an automation's publish step writes the request's git store
// (the fold fetched into it, its commit built there), so on the pipeline
// runner it runs in the preparer, with its token; the kind's run,
// the repository's code, runs in the request's container, which mounts the
// store read-only, with no token.
//
// The publish step runs the tools image's binary, which takes its token
// only as a file (tool.Secret): never in its environment (qits-4249).
func TestAnAutomationPublishesFromThePreparer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	o := f.automation(r, "entity-exposure", "test -z \"${QITS_TOKEN:-}${QITS_TOKEN_FILE:-}\" || exit 9\nmkdir -p docs\necho '{\"a\":1}' > docs/entities.json\n")
	if o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil {
		t.Fatalf("%+v %+v", o.Failure, o.Summary)
	}
	if head := f.repo.Head(requests.AutomationBranch(r, "entity-exposure")); head != *o.Summary.Commit {
		t.Fatalf("pushed %s, want %s", head, *o.Summary.Commit)
	}
	published, ran := false, false
	for _, c := range tgt.Ran() {
		switch {
		case strings.Contains(c.Script, automations.PublishCommand):
			published = true
			if !c.Preparer || !c.SecretFiles || c.Env["QITS_TOKEN"] == "" {
				t.Fatalf("the publish step: preparer %v, secret files %v", c.Preparer, c.SecretFiles)
			}
		case strings.Contains(c.Script, "prologue: automation/"+automations.RunStep("entity-exposure")):
			ran = true
			if c.Preparer || c.SecretFiles || c.Env["QITS_TOKEN"] != "" {
				t.Fatalf("the run step: preparer %v, secret files %v", c.Preparer, c.SecretFiles)
			}
		}
	}
	if !published || !ran {
		t.Fatalf("published %v, ran %v", published, ran)
	}
	for _, spec := range tgt.Specs() {
		if !spec.GitReadOnly {
			t.Fatalf("a request container's spec: %+v", spec)
		}
	}
	noToken(t, f.sys.volume)
}

// A volume the preparer cannot reach is held anew (qits-3956): the runner
// made it while no preparer ran, so it stays plain and every preparer
// command of the request is refused for good. A restart in the middle of
// that checkout changes nothing; past VolumePatience the old volume is
// purged, a new one held, every worktree checked out again in it, and the
// request goes on. Nothing runs twice under one exec id.
func TestAVolumeThePreparerCannotReachIsHeldAnew(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	c := f.clock()
	purged := func(key string) bool {
		f.sys.mu.Lock()
		defer f.sys.mu.Unlock()
		return slices.Contains(f.sys.releases, key)
	}
	f.broken.mu.Lock()
	f.broken.unheld = func(key string) bool { return !purged(key) }
	f.broken.mu.Unlock()
	r, _ := f.folded()
	id := r.ID
	refused := func() bool {
		s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		return s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "is not held on this target")
	}
	f.until("the fold's checkout is refused", func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				return refused()
			}
		}
		return false
	})
	// A restart mid-checkout: the command is asked again, still refused.
	f.restart()
	for range 3 {
		f.pass()
	}
	if !refused() {
		t.Fatalf("the checkout is not refused after the restart:%s", f.describe())
	}
	if purged("rel-qx-rr-1") || f.worktree(id, apigen.ReleaseWorktreeKindFold.String()).State.String() != checkout.InCheckout {
		t.Fatalf("held anew before its patience: %v", f.sys.releases)
	}
	c.add(checkout.VolumePatience + time.Second)
	f.until("the request is ready", f.all(id, checkout.Ready))
	f.sys.mu.Lock()
	releases, holds := slices.Clone(f.sys.releases), slices.Clone(f.sys.holds)
	f.sys.mu.Unlock()
	if len(releases) != 1 || len(holds) != 2 {
		t.Fatalf("purges %v, holds %v", releases, holds)
	}
	if v := f.view(id).Volume; v == nil || v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("%+v", v)
	}
	seen := map[string]bool{}
	for _, ran := range tgt.Ran() {
		if seen[ran.ContainerID+"/"+ran.ExecID] {
			t.Fatalf("exec %s ran twice", ran.ExecID)
		}
		seen[ran.ContainerID+"/"+ran.ExecID] = true
	}
	if b := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build"); b.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", b)
	}
}

// A command the runner holds back while its node mirror is not routed
// (qits-3986) waits for the mirror, however long: the volume is never held
// anew for it, and the request goes on once the mirror serves.
func TestACommandWaitingForTheNodeMirrorNeverHoldsTheVolumeAnew(t *testing.T) {
	f := newFixture(t)
	f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	c := f.clock()
	var waits atomic.Bool
	waits.Store(true)
	f.broken.mu.Lock()
	f.broken.mirrorWaits = waits.Load
	f.broken.mu.Unlock()
	r, _ := f.folded()
	id := r.ID
	waiting := func() bool {
		s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		return s.State.String() == apigen.ReleaseStepStateLeased.String() && strings.Contains(detail(s.Detail), "node mirror")
	}
	f.until("the fold's checkout waits for the node mirror", func() bool {
		for _, w := range f.view(id).Worktrees {
			if w.Kind.String() == apigen.ReleaseWorktreeKindFold.String() {
				return waiting()
			}
		}
		return false
	})
	c.add(2*checkout.VolumePatience + time.Second)
	for range 3 {
		f.pass()
	}
	f.sys.mu.Lock()
	releases := slices.Clone(f.sys.releases)
	f.sys.mu.Unlock()
	if len(releases) != 0 || !waiting() {
		t.Fatalf("held anew while waiting for the node mirror: %v%s", releases, f.describe())
	}
	waits.Store(false)
	f.until("the request is ready", f.all(id, checkout.Ready))
}

// A command that ran two seconds and exited answers its log after its exit
// code was read, in the preparer and in a request's container alike, until
// its step ends it (qits-3969: three automation publish commands on
// ws-proof's preparer exited 2 within 2 s and their logs read as none).
func TestAnEndedCommandAnswersItsLogUntilItsStepEndsIt(t *testing.T) {
	f, tgt, id := pipelined(t, 2, "sleep 600")
	f.until("the fetch runs", f.stepIs(id, "fetch", apigen.ReleaseStepStateRunning.String()))
	specs := tgt.Specs()
	checkoutRun := f.step(id, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if checkoutRun.TargetName == nil {
		t.Fatalf("%+v", checkoutRun)
	}
	p := checkout.Pipeline(f.s)
	ctx := t.Context()
	script := "sleep 2; echo two seconds in; echo why it failed >&2; exit 2"
	for _, place := range []string{apigen.ReleaseStepPlacePreparer.String(), apigen.ReleaseStepPlaceContainer.String()} {
		ref := "step-99999" + map[string]string{apigen.ReleaseStepPlacePreparer.String(): "1", apigen.ReleaseStepPlaceContainer.String(): "2"}[place] + "-1"
		l := system.StepLease{OwnerRef: ref, WorkKey: "rel-qx-rr-1", Place: place, TargetID: *checkoutRun.TargetName,
			Env: map[string]string{"QITS_RELEASE_STEP": script}, MemoryMB: 1}
		if place == apigen.ReleaseStepPlaceContainer.String() {
			// The request's container, beside its fetch.
			l.Image = specs[len(specs)-1].Image
		}
		if _, err := p.StartStep(ctx, l); err != nil {
			t.Fatal(err)
		}
		// Read as the step pass reads it, without a pass: a pass forgets
		// every command the store holds no step of.
		var exited system.Lease
		for deadline := time.Now().Add(20 * time.Second); exited.State != system.Exited; time.Sleep(50 * time.Millisecond) {
			got, found, err := p.Step(ctx, ref)
			if err != nil || !found || time.Now().After(deadline) {
				t.Fatalf("%s: %+v %v %v", place, got, found, err)
			}
			exited = got
		}
		if exited.ExitCode == nil || *exited.ExitCode != 2 {
			t.Fatalf("%s: %+v", place, exited)
		}
		// Its exit code was read: the store knows no step of the ref, so
		// only what this process kept of where it ran finds its log.
		pg, err := p.LogPage(ctx, ref, "")
		if err != nil || !strings.Contains(pg.Text, "two seconds in\nwhy it failed\n") {
			t.Fatalf("%s: %q %v", place, pg.Text, err)
		}
		if err := p.EndStep(ctx, ref, checkout.ReasonExited); err != nil {
			t.Fatal(err)
		}
		if _, err := p.LogPage(ctx, ref, ""); !errors.Is(err, system.ErrNoLog) || !strings.Contains(err.Error(), ref) {
			t.Fatalf("%s: after its step ended it: %v", place, err)
		}
	}
}

// A request's container holds no platform credential (qits-4249, owner
// decision (a) on qits-3601): the runner refuses, CREDENTIAL_IN_CONTAINER,
// a command bound for it whose environment carries the step's token, its
// subject, the signing key and its password, or an image build's registry
// auth or git token (qits-4259), or which asks for secret files, and starts
// nothing for it. The preparer takes such a command.
func TestTheRunnerRefusesACredentialInAContainer(t *testing.T) {
	f, _, _ := pipelined(t, 2, "true")
	p := checkout.Pipeline(f.s)
	ctx := t.Context()
	for name, l := range map[string]system.StepLease{
		"the token":           {Env: map[string]string{"QITS_TOKEN": "x"}},
		"an empty token":      {Env: map[string]string{"QITS_TOKEN": ""}},
		"the token's subject": {Env: map[string]string{"QITS_TOKEN_SUBJECT": "x"}},
		"the keystore":        {Env: map[string]string{dsl.AndroidKeystoreEnv: "a2V5"}},
		"its password":        {Env: map[string]string{dsl.AndroidKeystorePasswordEnv: "pw"}},
		"secret files":        {SecretFiles: true},
		"no place named":      {Place: "-", Env: map[string]string{"QITS_TOKEN": "x"}},
		"an image build's registry auth on another command": {Env: map[string]string{checkout.RegistryAuthEnv: "{}"}},
		"an image build's git token on another command":     {Env: map[string]string{checkout.GitTokenEnv: "t"}},
		// qits-4259: the own image build is no exception any more.
		"an own image build's registry auth": {Env: map[string]string{"QITS_RELEASE_STEP": checkout.OwnBuildScript, checkout.RegistryAuthEnv: "{}"}},
		"an own image build's git token":     {Env: map[string]string{"QITS_RELEASE_STEP": checkout.OwnBuildScript, checkout.GitTokenEnv: "t"}},
	} {
		l.OwnerRef, l.WorkKey = "step-424242-1", "rel-qx-rr-1"
		if l.Place == "-" {
			l.Place = ""
		} else {
			l.Place = apigen.ReleaseStepPlaceContainer.String()
		}
		_, err := p.StartStep(ctx, l)
		if !system.Permanent(err) || !strings.Contains(err.Error(), "CREDENTIAL_IN_CONTAINER") {
			t.Fatalf("%s: %v", name, err)
		}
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
}

// Without a pending approval the build and the release run in one
// container (qits-4250): the container idles at the floor between them,
// past the old idle end, and the release worktree's container steps run in
// it.
func TestWithoutAPendingApprovalTheReleaseRunsInTheBuildsContainer(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(2)
	f.s.Releases = tagReads{gitGithost: f.gh}
	c := f.clock()
	r := f.open(requests.Pending)
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	sha := f.fold(r, requests.Folded, map[string]string{"golib/x.go": "package x\n"})
	f.until("the fold is built", f.all(r.ID, checkout.Ready))
	f.pass()
	for range 2 {
		c.add(10 * time.Minute)
		f.pass()
		kept(t, tgt, "between the build and the release")
	}
	f.setState(r.ID, requests.Released, nil)
	rel := f.released(f.request(r.ID), sha, true)
	f.until("the release worktree stages its artifacts", func() bool {
		if _, err := f.s.Publish(f.ctx, f.request(r.ID), rel, release.Plan{}); err != nil {
			t.Fatal(err)
		}
		for _, w := range f.view(r.ID).Worktrees {
			if w.Kind.String() != apigen.ReleaseWorktreeKindRelease.String() {
				continue
			}
			for _, st := range f.steps(r.ID) {
				if st.WorktreeID == w.ID && st.Step == dsl.StageArtifactsStep {
					return st.State.String() == apigen.ReleaseStepStateSucceeded.String()
				}
			}
		}
		return false
	})
	inRelease := 0
	for _, ran := range tgt.Ran() {
		if !ran.Preparer && strings.Contains(ran.Env["QITS_WORKTREE"], relVersion) {
			inRelease++
		}
	}
	if inRelease == 0 {
		t.Fatalf("no release step ran in a request container:\n%s", f.describe())
	}
	if tgt.Starts() != 1 {
		t.Fatalf("%d containers, ends %q", tgt.Starts(), f.containerEnds(r.ID))
	}
}
