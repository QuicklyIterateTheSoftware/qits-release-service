package checkout

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The verdict fails closed: GREEN only when every planned step has a run
// of this fold that passed.
func TestTheVerdictFailsClosed(t *testing.T) {
	const fold, older = "f0ld", "01d"
	plan := []dsl.PlanStep{
		{Phase: dsl.Checkout, Name: "checkout"},
		{Phase: dsl.Checkout, Name: "check lockfile origins", Builtin: dsl.BuiltinLockfileOrigins},
		{Phase: dsl.Dependencies, Name: "fetch"},
		{Phase: dsl.Build, Name: "build"},
		{Phase: dsl.Build, Name: "check outputs", Builtin: dsl.BuiltinCheckOutputs},
	}
	run := func(id int64, phase dsl.Phase, name, state string) store.ReleaseStepRun {
		return store.ReleaseStepRun{ID: id, Phase: string(phase), Step: name, State: state, Sha: fold}
	}
	passed := func() []store.ReleaseStepRun {
		return []store.ReleaseStepRun{
			run(1, dsl.Checkout, "checkout", StepSucceeded),
			run(2, dsl.Checkout, "check lockfile origins", StepSucceeded),
			run(3, dsl.Dependencies, "fetch", StepSucceeded),
			run(4, dsl.Build, "build", StepSucceeded),
			run(5, dsl.Build, "check outputs", StepSucceeded),
		}
	}
	with := func(i int, f func(*store.ReleaseStepRun)) []store.ReleaseStepRun {
		s := passed()
		f(&s[i])
		return s
	}
	failure := "MEMORY"
	for _, c := range []struct {
		name    string
		plan    []dsl.PlanStep
		planned bool
		ready   string
		steps   []store.ReleaseStepRun
		want    string
	}{
		{"every step passed", plan, true, Ready, passed(), requests.VerdictGreen},
		{"a dependency step skipped as unchanged", plan, true, Ready, with(2, func(r *store.ReleaseStepRun) { r.State = StepSkipped }), requests.VerdictGreen},
		{"a check-outputs step skipped as already fresh", plan, true, Ready, with(4, func(r *store.ReleaseStepRun) { r.State = StepSkipped }), requests.VerdictGreen},
		{"a build step skipped", plan, true, Ready, with(3, func(r *store.ReleaseStepRun) { r.State = StepSkipped }), requests.VerdictWaiting},
		{"an owed builtin with no failure", plan, true, Ready, with(3, func(r *store.ReleaseStepRun) { r.State = StepOwed }), requests.VerdictBlocked},
		{"an owed lockfile origin check", plan, true, Ready, with(1, func(r *store.ReleaseStepRun) { r.State = StepOwed }), requests.VerdictBlocked},
		{"an owed image build", plan, true, Ready, with(3, func(r *store.ReleaseStepRun) { r.State, r.Failure = StepOwed, ptr(FailBuildkit) }), requests.VerdictBlocked},
		{"a step passed for an older fold", plan, true, Ready, with(3, func(r *store.ReleaseStepRun) { r.Sha = older }), requests.VerdictWaiting},
		{"a missing run", plan, true, Ready, passed()[:3], requests.VerdictWaiting},
		{"a plan that cannot be read", nil, false, Ready, passed(), requests.VerdictWaiting},
		{"no plan step", []dsl.PlanStep{}, true, Ready, nil, requests.VerdictWaiting},
		{"no build step", plan[:3], true, Ready, passed()[:3], requests.VerdictGreen},
		{"a running build", plan, true, InBuild, with(3, func(r *store.ReleaseStepRun) { r.State = StepRunning }), requests.VerdictRunning},
		{"a queued build", plan, true, InBuild, with(3, func(r *store.ReleaseStepRun) { r.State = StepQueued }), requests.VerdictWaiting},
		{"a superseded build", plan, true, InBuild, with(3, func(r *store.ReleaseStepRun) { r.State = StepSuperseded }), requests.VerdictRunning},
		{"a failed step", plan, true, Failed, with(3, func(r *store.ReleaseStepRun) { r.State, r.Failure = StepFailed, &failure }), requests.VerdictRed},
		{"a failed worktree", plan, true, Failed, passed()[:1], requests.VerdictRed},
	} {
		w := store.ReleaseWorktree{State: c.ready, WantedSha: ptr(fold)}
		state, reason, _, _ := verdictOf(w, c.plan, c.planned, c.steps)
		if state != c.want {
			t.Errorf("%s: %s, want %s", c.name, state, c.want)
		}
		if c.name == "a failed step" && *reason != "MEMORY" || c.name == "an owed builtin with no failure" && *reason != StepOwed ||
			c.name == "an owed image build" && *reason != FailBuildkit {
			t.Errorf("%s: reason %v", c.name, *reason)
		}
	}
}
