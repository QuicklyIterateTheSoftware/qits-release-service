package checkout_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// rules answers a kind's publish rules: the entity map only, and what a
// run the service plans is told.
type rules struct{}

func (rules) Rules(_ context.Context, _ store.ReleaseRequest, a store.ReleaseAutomation) (automations.Rules, error) {
	return automations.Rules{Kind: a.Kind, Paths: []string{"docs/entities.json"}, Item: "qits-1",
		Run: map[string]string{automations.EnvBumpChanges: `[{"to":"2"}]`}}, nil
}

// automation runs kind at the request's fold with script as its run step,
// the real publish step after it, and waits for its outcome.
func (f *fixture) automation(r store.ReleaseRequest, kind, script string) automations.Outcome {
	f.t.Helper()
	return f.automationOf(r, automations.Kind{Name: kind, Script: script, MemoryMB: 100, TimeoutSeconds: 60})
}

// automationOf runs the kind k, its steps as automations.Steps plans them,
// and waits for its outcome.
func (f *fixture) automationOf(r store.ReleaseRequest, k automations.Kind) automations.Outcome {
	f.t.Helper()
	kind := k.Name
	sha := f.mergedSha(r.ID)
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: kind + sha[:8], RequestID: r.ID, Sha: sha, Kind: kind,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		f.t.Fatal(err)
	}
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) {
		return automations.Steps(k, f.s.ToolsImage), true
	}
	gen, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha)
	if err != nil {
		f.t.Fatal(err)
	}
	var o automations.Outcome
	f.until("the automation ended", func() bool {
		o, err = f.s.Outcome(f.ctx, r.ID, kind, gen)
		return err == nil && o.Done
	})
	return o
}

// The npm recordings run at a lower CPU priority, what they start too, and the
// screenshot baselines beside them do not (qits-5541).
func TestTheNpmRecordingsRunAtALowerPriority(t *testing.T) {
	parallel(t)
	own, err := exec.Command("nice").Output()
	if err != nil {
		t.Skip("no nice here: ", err)
	}
	if strings.TrimSpace(string(own)) != "0" {
		t.Skip("the tests run at a priority of their own: ", string(own))
	}
	for kind, want := range map[string]string{"golden-recordings-npm": "10", "screenshot-baselines": "0"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			f.sys.run = true
			f.s.Automations = rules{}
			gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
			r := f.open(requests.Pending)
			f.fold(r, requests.Folded, nil)
			o := f.automation(r, kind, "n=$(bash -c nice)\n[ \"$n\" = "+want+" ] || { echo \"nice $n\"; exit 9; }\nmkdir -p docs\necho '{}' > docs/entities.json\n")
			if o.Failure != nil || o.Summary == nil {
				t.Errorf("%s, want nice %s: %+v", kind, want, o.Failure)
			}
		})
	}
}

// A kind's run writes its output with no token; its publish step commits
// that output alone and pushes it to the kind's own branch, and the run's
// outcome names the commit.
func TestAnAutomationCommitsAndPushesItsOutput(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	o := f.automation(r, "entity-exposure", "test -z \"${QITS_TOKEN:-}\" || exit 9\ntest -z \"${QITS_BUMP_CHANGES:-}\" || exit 8\nmkdir -p docs\necho '{\"a\":1}' > docs/entities.json\necho x > stray.txt\n")
	if o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil || !slices.Equal(o.Summary.Paths, []string{"docs/entities.json"}) {
		t.Fatalf("%+v %+v", o.Failure, o.Summary)
	}
	branch := requests.AutomationBranch(r, "entity-exposure")
	if head := f.repo.Head(branch); head != *o.Summary.Commit {
		t.Fatalf("%s: %s, want %s", branch, head, *o.Summary.Commit)
	}
	if files := gitserver.Git(t, f.repo.Bare(), "show", "--name-only", "--format=", *o.Summary.Commit); strings.TrimSpace(files) != "docs/entities.json" {
		t.Fatalf("the commit holds %q", files)
	}
	noToken(t, f.sys.volume)
}

// The dependency bump's run is told the plan the service made, through its
// environment, and still no token.
func TestABumpRunIsToldItsPlan(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	o := f.automation(r, "dependency-bump", "test -z \"${QITS_TOKEN:-}\" || exit 9\n"+
		"test \"$QITS_BUMP_CHANGES\" = '[{\"to\":\"2\"}]' || exit 7\nmkdir -p docs\necho '{}' > docs/entities.json\n")
	if o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil {
		t.Fatalf("%+v %+v", o.Failure, o.Summary)
	}
	noToken(t, f.sys.volume)
}

// A run that fails is the outcome's failure, its step and exit code named;
// an older move reads as moved on; Stop ends the steps.
func TestAnAutomationThatFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	o := f.automation(r, "cli-tapes", "echo broken >&2\nexit 3\n")
	if o.Failure == nil || o.Failure.Step != "automation/run cli-tapes" || o.Failure.ExitCode == nil || *o.Failure.ExitCode != 3 {
		t.Fatalf("%+v", o.Failure)
	}
	// Another move of the worktree: the older generation reads as moved on.
	gen, err := f.s.RunAutomation(f.ctx, r.ID, "cli-tapes", f.mergedSha(r.ID))
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := f.s.Outcome(f.ctx, r.ID, "cli-tapes", gen-1); o.Failure == nil || !strings.Contains(o.Failure.Excerpt, "moved on") {
		t.Fatalf("%+v", o)
	}
	if err := f.s.Stop(f.ctx, r.ID, "cli-tapes"); err != nil {
		t.Fatal(err)
	}
	if kinds, err := f.s.CheckedOutputs(f.ctx, r, f.mergedSha(r.ID)); err != nil || len(kinds) != 0 {
		t.Fatalf("%v %v", kinds, err)
	}
}

// A publish step whose fold moved before it started did not fail (qits-5603):
// it ends SUPERSEDED and is no event, and the automation's outcome is a
// failure as before.
func TestAnOvertakenPublishStepIsSuperseded(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	// The fold branch gets a commit while the run step works.
	move := fmt.Sprintf("cd '%s'\nc=$(git -c user.name=t -c user.email=t@example.com commit-tree '%s^{tree}' -p '%s' -m moved)\ngit update-ref 'refs/heads/%s' \"$c\"\n",
		f.repo.Bare(), r.FoldBranch, r.FoldBranch, r.FoldBranch)
	o := f.automation(r, "entity-exposure", "mkdir -p docs\necho '{}' > docs/entities.json\n"+move)
	publish := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.PublishStep("entity-exposure"))
	if publish.State.String() != apigen.ReleaseStepStateSuperseded.String() || publish.ExitCode == nil || *publish.ExitCode != automations.ExitSuperseded ||
		!strings.Contains(detail(publish.Detail), "fold moved before it started") {
		t.Fatalf("%+v", publish)
	}
	if told := f.told(publish.ID); len(told) != 0 {
		t.Fatalf("told as %v", told)
	}
	if o.Failure == nil || o.Failure.Step != "automation/publish entity-exposure" || o.Failure.ExitCode == nil ||
		*o.Failure.ExitCode != automations.ExitSuperseded || !strings.Contains(o.Failure.Excerpt, "superseded before start") {
		t.Fatalf("%+v", o.Failure)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String()); w.State.String() != checkout.Failed || !strings.Contains(detail(w.Detail), "superseded") {
		t.Fatalf("%+v", w)
	}
}

// The same exit code of a run step, the repository's own script, is a failure
// and is sent.
func TestARunStepThatExitsWithFiveFails(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	o := f.automation(r, "entity-exposure", fmt.Sprintf("exit %d\n", automations.ExitSuperseded))
	run := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.RunStep("entity-exposure"))
	if run.State.String() != apigen.ReleaseStepStateFailed.String() || o.Failure == nil {
		t.Fatalf("%+v %+v", run, o.Failure)
	}
	if told := f.told(run.ID); !slices.Equal(told, []string{"FAILED"}) {
		t.Fatalf("told as %v", told)
	}
}

// cli-tapes exports tapes-kit through a platform-owned IMAGE_BUILD lease
// (`build cli-tapes`) and then runs `run cli-tapes` without BuildKit (qits-3750).
func TestCliTapesBuildsTapesKitThenRuns(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	k, ok := automations.KindOf("cli-tapes")
	if !ok || !k.TapesKit || k.Buildkit {
		t.Fatalf("cli-tapes: %+v", k)
	}
	k.MemoryMB, k.TimeoutSeconds, k.Script = 100, 60, "exit 0\n"
	sha := f.mergedSha(r.ID)
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: k.Name + sha[:8], RequestID: r.ID, Sha: sha, Kind: k.Name,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.s.AutomationSteps = func(kind string) ([]dsl.PlanStep, bool) {
		if kind == k.Name {
			return automations.Steps(k, f.s.ToolsImage), true
		}
		return nil, false
	}
	gen, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, sha)
	if err != nil {
		t.Fatal(err)
	}
	f.until("build cli-tapes asks for an IMAGE_BUILD lease", func() bool {
		for _, st := range f.steps(r.ID) {
			if st.Step == automations.BuildStep("cli-tapes") && st.State.String() == apigen.ReleaseStepStateLeased.String() {
				return true
			}
		}
		return false
	})
	bs := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.BuildStep("cli-tapes"))
	var found *system.StepLease
	for _, sl := range f.sys.leaseList() {
		if sl.ImageBuild != nil {
			c := sl
			found = &c
		}
	}
	if found == nil || found.ImageBuild.Target != "tapes-kit" || found.ImageBuild.OutputDir != ".qits-tapes-kit" || found.ImageBuild.DockerfileDir != "docker" {
		t.Fatalf("unexpected IMAGE_BUILD spec: %+v", found)
	}
	f.sys.set(*bs.LeaseID, system.Exited, code(0), false)
	var o automations.Outcome
	f.until("cli-tapes automation settles", func() bool {
		var err error
		o, err = f.s.Outcome(f.ctx, r.ID, k.Name, gen)
		if err != nil {
			t.Fatal(err)
		}
		return o.Done
	})
	if o.Failure != nil || o.Summary == nil {
		t.Fatalf("unexpected outcome: %+v", o)
	}
	rs := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.RunStep("cli-tapes"))
	if rs.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("run cli-tapes: %+v", rs)
	}
}

// An unrecognized BuildKit automation run step stays OWED, never run nor failed.
func TestUnrecognizedBuildkitAutomationIsOwed(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	k := automations.Kind{
		Name: "custom-buildkit", Label: "Custom BuildKit", Stage: automations.StageDerived,
		MemoryMB: 100, TimeoutSeconds: 60, Buildkit: true, Script: "touch ran\nexit 3\n",
	}
	o := f.automationOf(r, k)
	if o.Failure == nil || o.Failure.Step != "automation/run custom-buildkit" || o.Failure.Reason != automations.OwedBuildkit ||
		o.Failure.ExitCode != nil {
		t.Fatalf("%+v", o.Failure)
	}
	s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.RunStep("custom-buildkit"))
	if s.State.String() != apigen.ReleaseStepStateOwed.String() || s.LeaseID != nil || !strings.Contains(detail(s.Detail), "BuildKit") {
		t.Fatalf("%+v", s)
	}
}

// Another kind is not owed: its run step runs and fails as its script does.
func TestAnotherKindIsNotOwed(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	k, ok := automations.KindOf("entity-exposure")
	if !ok || k.Buildkit {
		t.Fatalf("entity-exposure: %+v", k)
	}
	k.MemoryMB, k.TimeoutSeconds, k.Script = 100, 60, "exit 3\n"
	o := f.automationOf(r, k)
	if o.Failure == nil || o.Failure.Reason != "" || o.Failure.ExitCode == nil || *o.Failure.ExitCode != 3 {
		t.Fatalf("%+v", o.Failure)
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), automations.RunStep("entity-exposure")); s.State.String() != apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("%+v", s)
	}
}

// Replanning an automation worktree (e.g. after a service rollout updates
// an automation script) increments its generation and records replanned_from;
// Outcome on the original generation follows the replanned generation rather
// than failing with "moved on".
func TestOutcomeFollowsReplan(t *testing.T) {
	f := newFixture(t)
	f.s.Automations = rules{}
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	sha := f.mergedSha(r.ID)
	f.s.AutomationSteps = func(k string) ([]dsl.PlanStep, bool) {
		return automations.Steps(automations.Kind{Name: k, Script: "echo v1", MemoryMB: 100, TimeoutSeconds: 60}, f.s.ToolsImage), true
	}
	gen, err := f.s.RunAutomation(f.ctx, r.ID, "entity-exposure", sha)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	// Simulate replan() bumping generation while recording replanned_from = gen.
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String())
	if _, err := f.s.DB.Exec(f.ctx,
		`update release_worktree set generation = $1, replanned_from = $2, planned = $2 where id = $3`,
		gen+1, gen, w.ID); err != nil {
		t.Fatal(err)
	}
	o, err := f.s.Outcome(f.ctx, r.ID, "entity-exposure", gen)
	if err != nil {
		t.Fatal(err)
	}
	if o.Done || o.Failure != nil {
		t.Fatalf("expected Outcome to follow replanned generation (pending), got %+v %+v", o, o.Failure)
	}
	// A subsequent real move clears/advances past replanned_from; the original
	// generation now reads as moved on.
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "entity-exposure", sha); err != nil {
		t.Fatal(err)
	}
	if o, _ := f.s.Outcome(f.ctx, r.ID, "entity-exposure", gen); !o.Done || o.Failure == nil || !strings.Contains(o.Failure.Excerpt, "moved on") {
		t.Fatalf("expected moved on after real move, got %+v %+v", o, o.Failure)
	}
}

// The catalogue's steps of a kind: its run and its publish step; with no tools image the plan fails.
func TestTheCataloguesAutomationSteps(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "screenshot-baselines", f.mergedSha(r.ID)); err != nil {
		t.Fatal(err)
	}
	f.pass()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String())
	var names []string
	for _, s := range f.steps(r.ID) {
		if s.WorktreeID == w.ID {
			names = append(names, s.Phase+"/"+s.Step)
		}
	}
	for _, want := range []string{"automation/run screenshot-baselines", "automation/publish screenshot-baselines"} {
		if !slices.Contains(names, want) {
			t.Fatalf("%s not in %v", want, names)
		}
	}
	f.s.ToolsImage = ""
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "cli-tapes", f.mergedSha(r.ID)); err != nil {
		t.Fatal(err)
	}
	f.pass()
	for _, wt := range f.view(r.ID).Worktrees {
		if strings.Contains(wt.Path, "/auto/cli-tapes-") && (wt.State.String() != checkout.Failed || !strings.Contains(detail(wt.Detail), "QITS_RELEASE_TOOLS_IMAGE")) {
			t.Fatalf("%+v", wt)
		}
	}
}

// Bump automations (dependency-bump, estate-pins) omit the repository's
// dependencies phase so an older GC'd pin on main cannot deadlock the bump
// before it rewrites the manifest (qits-3833), and the origin checks, which
// the fold makes; derived automations keep both.
func TestBumpAutomationsSkipRepositoryDependencies(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release-steps.yml", spyStep)
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	sha := f.mergedSha(r.ID)
	for _, kind := range []string{"dependency-bump", "estate-pins"} {
		if _, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "entity-diagram", sha); err != nil {
		t.Fatal(err)
	}
	f.pass()
	stepsOf := func(kind string) []string {
		var names []string
		wantPath := dsl.AutomationWorktree(kind)
		for _, wt := range f.view(r.ID).Worktrees {
			if wt.Kind.String() == apigen.ReleaseWorktreeKindAutomation.String() && wt.Path == wantPath {
				for _, s := range f.steps(r.ID) {
					if s.WorktreeID == wt.ID {
						names = append(names, s.Phase+"/"+s.Step)
					}
				}
			}
		}
		return names
	}
	for _, kind := range []string{"dependency-bump", "estate-pins"} {
		names := stepsOf(kind)
		if len(names) == 0 {
			t.Fatalf("%s planned no steps; worktrees=%+v", kind, f.view(r.ID).Worktrees)
		}
		for _, n := range names {
			if strings.HasPrefix(n, "dependencies/") {
				t.Fatalf("%s must not run repository dependencies, got %v", kind, names)
			}
			if strings.HasPrefix(n, "checkout/check ") {
				t.Fatalf("%s must leave the origin checks to the fold, got %v", kind, names)
			}
		}
	}
	if names := stepsOf("entity-diagram"); !slices.Contains(names, "dependencies/fetch") {
		t.Fatalf("derived automation entity-diagram lost dependencies/fetch: %v", names)
	}
	var fold []string
	for _, wt := range f.view(r.ID).Worktrees {
		if wt.Kind.String() != apigen.ReleaseWorktreeKindFold.String() {
			continue
		}
		for _, s := range f.steps(r.ID) {
			if s.WorktreeID == wt.ID && s.Phase == string(dsl.Checkout) {
				fold = append(fold, s.Step)
			}
		}
	}
	for _, check := range []string{"check lockfile origins", "check migration versions", "check go module origins"} {
		if !slices.Contains(fold, check) {
			t.Fatalf("the fold does not %s: %v", check, fold)
		}
	}
}

// A step still running when its test ends is killed, with what it started,
// and waited for before the temp directories go (the CI flake of
// TestAnAutomationThatFails: "directory not empty").
func TestTheHarnessOutlivesNoStep(t *testing.T) {
	marker := fmt.Sprintf("qits-harness-marker-%d", time.Now().UnixNano())
	var sys *fakeSystem
	var id string
	if !t.Run("step", func(t *testing.T) {
		f := serialFixtureOf(t, "qits-x")
		f.sys.run = true
		sys = f.sys
		lease, err := f.sys.StartStep(f.ctx, system.StepLease{OwnerRef: "x", Env: map[string]string{
			"QITS_RELEASE_STEP": "(sleep 60; echo " + marker + ") & sleep 60 # " + marker}})
		if err != nil {
			t.Fatal(err)
		}
		id = lease.ID
		for deadline := time.Now().Add(30 * time.Second); !running(marker); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the step never started")
			}
		}
	}) {
		return
	}
	// Killed, not ended by itself: no clock, which a loaded node stretches
	// (qits-4159).
	sys.mu.Lock()
	lease, log := *sys.leases[id], sys.logs[id]
	sys.mu.Unlock()
	if lease.ExitCode == nil || *lease.ExitCode != -1 || strings.Contains(log, marker) {
		code := "none"
		if lease.ExitCode != nil {
			code = fmt.Sprint(*lease.ExitCode)
		}
		t.Fatalf("the test waited for the step to end by itself: %s, exit %s, log %q", lease.State, code, log)
	}
	if running(marker) {
		t.Fatal("a step process outlived its test")
	}
}

// running says whether a process whose command line holds marker runs.
func running(marker string) bool {
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range procs {
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), marker) {
			return true
		}
	}
	return false
}

// qits-3982: a request moved to another node moves its automation worktree
// again at the same commit, as often as it moves. The run asked carries on
// in the newest move: its outcome is that move's, never "moved on" nor the
// superseded steps of the move it left. A run asked since still ends it.
func TestAnAutomationCarriesOnWhenItsRequestMoves(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	k := automations.Kind{Name: "entity-exposure", Script: "mkdir -p docs\necho '{\"a\":1}' > docs/entities.json\n", MemoryMB: 100, TimeoutSeconds: 60}
	sha := f.mergedSha(r.ID)
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: k.Name + sha[:8], RequestID: r.ID, Sha: sha, Kind: k.Name,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return automations.Steps(k, f.s.ToolsImage), true }
	gen, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, sha)
	if err != nil {
		t.Fatal(err)
	}
	f.pass()
	// Two moves to other nodes, the steps of each superseded.
	for range 2 {
		if err := checkout.MoveAnew(f.s, f.ctx, r.ID); err != nil {
			t.Fatal(err)
		}
		if o, err := f.s.Outcome(f.ctx, r.ID, k.Name, gen); err != nil || o.Failure != nil {
			t.Fatalf("a move fails the run: %v %+v\n%s", err, o.Failure, f.describe())
		}
		f.pass()
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String()); w.Generation != gen+2 {
		t.Fatalf("the worktree is at move %d, want %d", w.Generation, gen+2)
	}
	var o automations.Outcome
	f.until("the automation ended", func() bool {
		o, err = f.s.Outcome(f.ctx, r.ID, k.Name, gen)
		return err == nil && o.Done
	})
	if o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil {
		t.Fatalf("%+v %+v\n%s", o.Failure, o.Summary, f.describe())
	}
	// A run asked since ends the one before it.
	if _, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, sha); err != nil {
		t.Fatal(err)
	}
	if o, _ := f.s.Outcome(f.ctx, r.ID, k.Name, gen); !o.Done || o.Failure == nil || !strings.Contains(o.Failure.Excerpt, "moved on") {
		t.Fatalf("a run asked since does not end it: %+v", o)
	}
}

// qits-4020: a run asked, then its worktree left before its steps were
// planned (qlana-rr-54), says so rather than wait for steps that never come;
// asked again, the worktree moves anew and the run ends.
func TestARunLeftBeforeItsPlanSaysSo(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	k := automations.Kind{Name: "entity-exposure", Script: "mkdir -p docs\necho '{\"a\":1}' > docs/entities.json\n", MemoryMB: 100, TimeoutSeconds: 60}
	sha := f.mergedSha(r.ID)
	if _, err := f.q.InsertAutomation(f.ctx, store.InsertAutomationParams{ID: k.Name + sha[:8], RequestID: r.ID, Sha: sha, Kind: k.Name,
		State: "RUNNING", Trigger: "FOLD", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return automations.Steps(k, f.s.ToolsImage), true }
	gen, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, sha)
	if err != nil {
		t.Fatal(err)
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String())
	if err := f.q.SetWorktreeState(f.ctx, store.SetWorktreeStateParams{ID: w.ID, State: checkout.Left, Detail: new("Left: the request ended."), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if o, err := f.s.Outcome(f.ctx, r.ID, k.Name, gen); err != nil || !o.Done || !o.Left || o.Failure != nil {
		t.Fatalf("%+v %v\n%s", o, err, f.describe())
	}
	gen, err = f.s.RunAutomation(f.ctx, r.ID, k.Name, sha)
	if err != nil {
		t.Fatal(err)
	}
	var o automations.Outcome
	f.until("the automation ended", func() bool {
		o, err = f.s.Outcome(f.ctx, r.ID, k.Name, gen)
		return err == nil && o.Done
	})
	if o.Left || o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil {
		t.Fatalf("%+v %+v\n%s", o.Failure, o.Summary, f.describe())
	}
}

// qits-4045 (qsyss-rr-65): a run asked again at the commit an earlier run
// published at publishes its own output. Its publish step is not skipped
// as published already, which replayed the earlier run's summary and
// commit; the new ask's rules then refused that commit. A move nobody
// asked for still carries the run on (TestAnAutomationCarriesOnWhenItsRequestMoves).
func TestARunAskedAgainAtOneCommitPublishesItsOwnOutput(t *testing.T) {
	f := newFixture(t)
	f.sys.run = true
	f.s.Automations = rules{}
	gitserver.Git(t, f.repo.Bare(), "config", "http.receivepack", "true")
	r := f.open(requests.Pending)
	f.fold(r, requests.Folded, nil)
	first := f.automation(r, "dependency-bump", "mkdir -p docs\necho '{\"a\":1}' > docs/entities.json\n")
	if first.Failure != nil || first.Summary == nil || first.Summary.Commit == nil {
		t.Fatalf("%+v %+v", first.Failure, first.Summary)
	}
	sha := f.mergedSha(r.ID)
	k := automations.Kind{Name: "dependency-bump", Script: "mkdir -p docs\necho '{\"a\":2}' > docs/entities.json\n", MemoryMB: 100, TimeoutSeconds: 60}
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return automations.Steps(k, f.s.ToolsImage), true }
	gen, err := f.s.RunAutomation(f.ctx, r.ID, k.Name, sha)
	if err != nil {
		t.Fatal(err)
	}
	var o automations.Outcome
	f.until("the second run ended", func() bool {
		o, err = f.s.Outcome(f.ctx, r.ID, k.Name, gen)
		return err == nil && o.Done
	})
	if o.Failure != nil || o.Summary == nil || o.Summary.Commit == nil || *o.Summary.Commit == *first.Summary.Commit {
		t.Fatalf("the second run replayed the first: %+v %+v\n%s", o.Failure, o.Summary, f.describe())
	}
	if head := f.repo.Head(requests.AutomationBranch(r, k.Name)); head != *o.Summary.Commit {
		t.Fatalf("the branch is at %s, want %s", head, *o.Summary.Commit)
	}
}
