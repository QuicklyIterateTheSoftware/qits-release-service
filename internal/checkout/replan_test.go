package checkout_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
)

// sqlExec runs one statement on the fixture's database.
func (f *fixture) sqlExec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.s.DB.Exec(f.ctx, q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// stepOfGen is the run of a step in the worktree of kind, at generation gen.
func (f *fixture) stepOfGen(id, kind, name string, gen int64) checkout.StepView {
	f.t.Helper()
	w := f.worktree(id, kind)
	for _, s := range f.steps(id) {
		if s.WorktreeID == w.ID && s.Step == name && s.Generation == gen {
			return s
		}
	}
	f.t.Fatalf("no %s at generation %d", name, gen)
	return checkout.StepView{}
}

// A step whose plan changed because this service changed (its digest is an
// older version's, the repository's files are the same) makes the move
// planned again: the steps that succeeded doing what they do now are
// kept, the rest run.
func TestAStalePlanIsPlannedAgain(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	// The older version planned the next step otherwise.
	queued := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins")
	f.sqlExec("update release_step_run set digest = 'older' where id = $1", queued.ID)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
	f.pass()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	if w.Generation != 2 {
		t.Fatalf("not planned again: %+v", w)
	}
	kept := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 2)
	if kept.State.String() != apigen.ReleaseStepStateSucceeded.String() || !strings.Contains(detail(kept.Detail), "Kept:") {
		t.Fatalf("%+v %s", kept, detail(kept.Detail))
	}
	if s := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 2); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if s := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 2); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	if s := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins", 1); s.State.String() != apigen.ReleaseStepStateSuperseded.String() {
		t.Fatalf("%+v", s)
	}
	if w.State.String() == checkout.Failed {
		t.Fatalf("%+v", w)
	}
	// The replan's jobs are the fold's pipeline's (qits-4251).
	if p := f.pipelines(r.ID); len(p) != 1 || p[0].Jobs[len(p[0].Jobs)-1].Generation != 2 || p[0].Jobs[0].Generation != 1 {
		t.Fatalf("pipelines: %+v", p)
	}
}

// A step whose repository files changed under the same commit is still
// refused: that is no change of this service.
func TestAPlanWhoseSourcesChangedStillFails(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	queued := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins")
	f.sqlExec("update release_step_run set digest = 'older', source_digest = 'other files' where id = $1", queued.ID)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
	for range 2 {
		f.pass()
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	if w.Generation != 1 || w.State.String() != checkout.Failed || !strings.Contains(detail(w.Detail), "doing what it did when it was planned") {
		t.Fatalf("%+v %s", w, detail(w.Detail))
	}
}

// A move an older version failed for a stale plan is planned again on the
// next pass, after a restart too.
func TestAnOlderVersionsStaleFailureIsPlannedAgain(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	queued := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins")
	f.sqlExec("update release_step_run set source_digest = null where worktree_id = $1", queued.WorktreeID)
	f.sqlExec(`update release_step_run set state = 'FAILED', failure = 'PLAN',
		detail = 'the plan at 1234567 has no step checkout/check lockfile origins doing what it did when it was planned' where id = $1`, queued.ID)
	f.sqlExec("update release_step_run set state = 'SKIPPED' where worktree_id = $1 and state = 'QUEUED'", queued.WorktreeID)
	f.sqlExec("update release_worktree set state = 'FAILED' where id = $1", queued.WorktreeID)
	f.restart()
	f.pass()
	f.pass()
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	if w.Generation != 2 || w.State.String() == checkout.Failed {
		t.Fatalf("%+v", w)
	}
	if s := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 2); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	// Planned again once: the next passes leave it.
	f.pass()
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.Generation != 2 {
		t.Fatalf("%+v", w)
	}
}

// A plan of a version before qits-4717 has the step `fetch the qits CLI`.
// One this service finds waiting or asked for makes the move planned again,
// without it; one that runs ends as any step, and the plan goes on.
func TestAPlanThatStillFetchesTheQitsCLIGoesOn(t *testing.T) {
	parallel(t)
	const old = "fetch the qits CLI"
	for _, state := range []string{apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String()} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.folded()
			f.pass()
			f.pass()
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
			// The next step stands for the old one.
			const next = "check go module origins"
			if state != apigen.ReleaseStepStateQueued.String() {
				f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
			}
			run := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), next)
			f.sqlExec("update release_step_run set phase = 'dependencies', step = $2, digest = 'older', state = $3 where id = $1", run.ID, old, state)
			if state == apigen.ReleaseStepStateStarting.String() {
				f.sqlExec("update release_step_run set lease_id = null where id = $1", run.ID)
			}
			wantGen := int64(2)
			switch state {
			case apigen.ReleaseStepStateQueued.String():
				f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
			case apigen.ReleaseStepStateLeased.String():
				wantGen = 1
				f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), old, 0, false)
			}
			f.pass()
			f.pass()
			w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
			if w.Generation != wantGen || w.State.String() == checkout.Failed {
				t.Fatalf("%+v %s", w, detail(w.Detail))
			}
			for _, s := range f.steps(r.ID) {
				if s.WorktreeID == w.ID && s.Generation == 2 && s.Step == old {
					t.Fatalf("planned again with it: %+v", s)
				}
			}
			if state == apigen.ReleaseStepStateLeased.String() {
				if s := f.stepOfGen(r.ID, apigen.ReleaseWorktreeKindFold.String(), old, 1); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
					t.Fatalf("%+v", s)
				}
			}
		})
	}
}
