package checkout_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The report step after a failed build step (qits-5225).

// report is the newest run of the fold's report step.
func (f *fixture) report(id string) checkout.StepView {
	f.t.Helper()
	return f.step(id, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep)
}

// rejected is a request whose build step just failed: its verdict is red,
// and its report step holds a lease.
func (f *fixture) rejected() (store.ReleaseRequest, string) {
	f.t.Helper()
	r, sha := f.building()
	lease := f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"))
	f.sys.mu.Lock()
	f.sys.logs[lease] = "a.go:3:4: undefined: x\n"
	f.sys.mu.Unlock()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
		f.t.Fatalf("not red in the pass that read the exit: %+v", v)
	}
	f.setState(r.ID, requests.Rejected, nil)
	if s := f.report(r.ID); s.LeaseID == nil || s.FinishedAt != nil {
		f.t.Fatalf("the report step does not run: %+v %s", s, detail(s.Detail))
	}
	return r, sha
}

// noneLeft lets the request's volume go, and checks that no step is live and
// every lease was ended.
func (f *fixture) noneLeft(c *clock, id string) {
	f.t.Helper()
	f.untilReleased(c, id)
	live, err := f.q.ListLiveStepsOfRequest(f.ctx, id)
	if err != nil || len(live) != 0 {
		f.t.Fatalf("live steps left: %+v %v", live, err)
	}
	for _, s := range f.steps(id) {
		if s.LeaseID != nil && f.sys.endCount(*s.LeaseID) == 0 && f.sys.get(*s.LeaseID).State != system.Ended {
			f.t.Fatalf("the lease of %s was not ended", s.Step)
		}
	}
}

// The request is red before the report step ends; the report is sent; and
// the volume goes after it.
func TestAFailedBuildStepIsReported(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	// A gate that closes after the build failed does not hold the report.
	r, sha := f.building()
	f.s.Gates = &gates{hold: "closed"}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	red := f.verdictOf(r.ID, sha)
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
	if red.State != requests.VerdictRed || w.State.String() != checkout.Failed || !strings.Contains(detail(w.Detail), "build/build") {
		t.Fatalf("%+v %+v", red, w)
	}
	f.setState(r.ID, requests.Rejected, nil)
	for range 3 {
		f.pass()
	}
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		t.Fatalf("the volume went before the report: %+v", v)
	}
	if err := f.s.StoreReport(f.ctx, f.started(r.ID, dsl.ReportsStep).Env[tool.EnvNonce], fullReport); err != nil {
		t.Fatal(err)
	}
	f.reported(r.ID, uploadedLog+reportLog)
	if s := f.report(r.ID); s.State.String() != apigen.ReleaseStepStateSucceeded.String() || !strings.HasPrefix(detail(s.Detail), "test-results: collected") ||
		!strings.HasSuffix(detail(s.Detail), "; report stored: 3 tests") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	f.noneLeft(c, r.ID)
	if v := f.verdictOf(r.ID, sha); text(v.Detail) != text(red.Detail) || *v.StepRunID != *red.StepRunID || !v.UpdatedAt.Equal(red.UpdatedAt) {
		t.Fatalf("the verdict changed: %+v, was %+v", v, red)
	}
}

// Whatever becomes of the report step, the verdict and the worktree's
// failure stay the build step's, nothing is built again, and nothing is left.
func TestWhateverTheReportStepDoesTheFailureStays(t *testing.T) {
	parallel(t)
	for name, c := range map[string]struct {
		do    func(f *fixture, c *clock, id string)
		state string
		why   string
	}{
		"it fails": {func(f *fixture, _ *clock, id string) {
			f.exit(id, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep, 1, false)
		}, apigen.ReleaseStepStateFailed.String(), "exit"},
		"it prints no summary": {func(f *fixture, _ *clock, id string) {
			f.reported(id, "nothing\n")
		}, apigen.ReleaseStepStateFailed.String(), "printed no report summary"},
		"its leases are lost": {func(f *fixture, _ *clock, id string) {
			f.until("its attempts are used up", func() bool {
				s := f.report(id)
				if s.LeaseID != nil && s.FinishedAt == nil {
					f.sys.set(*s.LeaseID, system.Ended, nil, false)
				}
				return s.FinishedAt != nil
			})
		}, apigen.ReleaseStepStateFailed.String(), "lost the step"},
		"it runs too long": {func(f *fixture, c *clock, id string) {
			f.sys.set(f.leaseOf(f.report(id)), system.Running, nil, false)
			f.pass()
			c.add(time.Hour)
			f.pass()
		}, apigen.ReleaseStepStateFailed.String(), "ran longer than its limit"},
		"its lease is never granted": {func(f *fixture, c *clock, id string) {
			c.add(checkout.DefaultStartTimeout - time.Minute)
			f.pass()
			if s := f.report(id); s.FinishedAt != nil {
				f.t.Fatalf("given up early: %+v", s)
			}
			c.add(2 * time.Minute)
			f.pass()
		}, apigen.ReleaseStepStateSkipped.String(), "did not start within 15m0s after the build failed"},
		"its plan changed": {func(f *fixture, _ *clock, id string) {
			s := f.report(id)
			f.sqlExec("update release_step_run set state = 'QUEUED', lease_id = null, digest = 'older' where id = $1", s.ID)
			f.sys.set(*s.LeaseID, system.Ended, nil, false)
			f.sys.EndStep(f.ctx, *s.LeaseID, "test")
			f.pass()
		}, apigen.ReleaseStepStateSkipped.String(), "could not run after the build failed"},
		"a person cancels it": {func(f *fixture, _ *clock, id string) {
			if _, err := f.s.Cancel(f.ctx, id, f.report(id).ID, "ann", "enough"); err != nil {
				f.t.Fatal(err)
			}
		}, apigen.ReleaseStepStateFailed.String(), "ann"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			clk := f.clock()
			r, sha := f.rejected()
			before := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
			red := f.verdictOf(r.ID, sha)
			c.do(f, clk, r.ID)
			if s := f.report(r.ID); s.State.String() != c.state || !strings.Contains(detail(s.Detail), c.why) {
				t.Fatalf("the report: %+v %s", s, detail(s.Detail))
			}
			f.noneLeft(clk, r.ID)
			w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
			if w.State.String() != checkout.Failed || detail(w.Detail) != detail(before.Detail) || w.Generation != before.Generation {
				t.Fatalf("the worktree changed: %+v, was %+v", w, before)
			}
			v := f.verdictOf(r.ID, sha)
			if v.State != requests.VerdictRed || text(v.Detail) != text(red.Detail) || *v.StepRunID != *red.StepRunID || text(v.Reason) != text(red.Reason) {
				t.Fatalf("the verdict changed: %+v, was %+v", v, red)
			}
			if b := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build"); b.Attempt != 1 || b.State.String() != apigen.ReleaseStepStateFailed.String() {
				t.Fatalf("built again: %+v", b)
			}
		})
	}
}

// A build step past its time limit is reported too.
func TestABuildStepThatRanTooLongIsReported(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, sha := f.building()
	f.sys.set(f.leaseOf(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")), system.Running, nil, false)
	f.pass()
	c.add(24 * time.Hour)
	f.pass()
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || text(v.Reason) != checkout.FailTimeout {
		t.Fatalf("%+v", v)
	}
	f.reported(r.ID, reportLog)
	if s := f.report(r.ID); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
}

// Where there is nothing to report on, the report step is skipped with the
// rest.
func TestNoReportWithoutABuildThatRan(t *testing.T) {
	parallel(t)
	fold := apigen.ReleaseWorktreeKindFold.String()
	for name, do := range map[string]func(f *fixture) string{
		"checkout failed": func(f *fixture) string {
			r, _ := f.folded()
			f.pass()
			f.pass()
			f.exit(r.ID, fold, "checkout", 1, false)
			return r.ID
		},
		"a dependency step failed": func(f *fixture) string {
			r, _ := f.folded()
			f.pass()
			f.pass()
			f.through(r.ID, beforeBuild[:len(beforeBuild)-1]...)
			f.exit(r.ID, fold, "fetch", 1, false)
			return r.ID
		},
		"the build's leases were lost": func(f *fixture) string {
			f.s.MaxAttempts = 1
			r, _ := f.building()
			f.sys.set(f.leaseOf(f.step(r.ID, fold, "build")), system.Ended, nil, false)
			f.pass()
			return r.ID
		},
		"a person cancelled the build": func(f *fixture) string {
			r, _ := f.building()
			if _, err := f.s.Cancel(f.ctx, r.ID, f.step(r.ID, fold, "build").ID, "ann", "enough"); err != nil {
				f.t.Fatal(err)
			}
			f.pass()
			return r.ID
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			id := do(f)
			if w := f.worktree(id, fold); w.State.String() != checkout.Failed {
				t.Fatalf("%+v %s", w, f.describe())
			}
			if s := f.report(id); s.State.String() != apigen.ReleaseStepStateSkipped.String() || s.LeaseID != nil {
				t.Fatalf("%+v %s", s, detail(s.Detail))
			}
		})
	}
}

// A new fold supersedes the report step of the one before, wherever that
// step is, and is built and green.
func TestANewFoldSupersedesTheReportOfAFailedBuild(t *testing.T) {
	parallel(t)
	fold := apigen.ReleaseWorktreeKindFold.String()
	for _, state := range []string{apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateRunning.String()} {
		t.Run(state, func(t *testing.T) {
			f := newFixture(t)
			r, old := f.rejected()
			s := f.report(r.ID)
			lease := f.leaseOf(s)
			switch state {
			case apigen.ReleaseStepStateQueued.String():
				f.sqlExec("update release_step_run set state = 'QUEUED', lease_id = null where id = $1", s.ID)
				if err := f.sys.EndStep(f.ctx, lease, "test"); err != nil {
					t.Fatal(err)
				}
			case apigen.ReleaseStepStateRunning.String():
				f.sys.set(lease, system.Running, nil, false)
				f.pass()
			}
			sha := f.fold(r, requests.Folded, map[string]string{"b.go": "package a\n"})
			f.pass()
			if state != apigen.ReleaseStepStateQueued.String() {
				// The lease was asked to end, and nothing of the new fold runs
				// in the worktree before it did.
				if got := f.stepOfGen(r.ID, fold, dsl.ReportsStep, 1); got.State.String() != apigen.ReleaseStepStateEnding.String() || f.sys.endCount(lease) == 0 {
					t.Fatalf("%+v", got)
				}
				f.sys.set(lease, system.Ended, nil, false)
			}
			for range 2 {
				f.pass()
			}
			if s := f.stepOfGen(r.ID, fold, dsl.ReportsStep, 1); s.State.String() != apigen.ReleaseStepStateSuperseded.String() {
				t.Fatalf("%+v %s", s, detail(s.Detail))
			}
			if f.sys.endCount(lease) == 0 {
				t.Fatal("the report's lease was not ended")
			}
			f.through(r.ID, beforeBuild...)
			f.through(r.ID, buildChecks...)
			f.built(r.ID)
			if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
				t.Fatalf("%+v %s", v, f.describe())
			}
			if v := f.verdictOf(r.ID, old); v.State == requests.VerdictGreen {
				t.Fatalf("%+v", v)
			}
		})
	}
}

// A rerun of the same commit ends the report step that still runs, and makes
// its own report, also when the failed build's was collected.
func TestARerunMakesItsOwnReport(t *testing.T) {
	parallel(t)
	fold := apigen.ReleaseWorktreeKindFold.String()
	for name, collected := range map[string]bool{"while it runs": false, "after it": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, sha := f.rejected()
			lease := f.leaseOf(f.report(r.ID))
			if collected {
				f.reported(r.ID, reportLog)
			}
			if err := f.s.Rerun(f.ctx, r.ID); err != nil {
				t.Fatal(err)
			}
			f.setState(r.ID, requests.Folded, nil)
			f.pass()
			if !collected {
				if f.sys.endCount(lease) == 0 {
					t.Fatal("the first report's lease was not asked to end")
				}
				f.sys.set(lease, system.Ended, nil, false)
			}
			for range 2 {
				f.pass()
			}
			want := apigen.ReleaseStepStateSuperseded.String()
			if collected {
				want = apigen.ReleaseStepStateSucceeded.String()
			}
			if s := f.stepOfGen(r.ID, fold, dsl.ReportsStep, 1); s.State.String() != want {
				t.Fatalf("%+v", s)
			}
			if f.sys.endCount(lease) == 0 {
				t.Fatal("the first report's lease was not ended")
			}
			for range 20 {
				var next string
				for _, s := range f.steps(r.ID) {
					if s.Generation == 2 && s.LeaseID != nil && s.FinishedAt == nil {
						next = s.Step
					}
				}
				if next == dsl.ReportsStep {
					break
				}
				if next == "" {
					f.pass()
					continue
				}
				f.exit(r.ID, fold, next, 0, false)
			}
			if s := f.stepOfGen(r.ID, fold, dsl.ReportsStep, 2); s.LeaseID == nil {
				t.Fatalf("the rerun's report does not run: %+v %s", s, detail(s.Detail))
			}
			f.reported(r.ID, reportLog)
			if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
				t.Fatalf("%+v", v)
			}
		})
	}
}

// A build step that runs again for a failed test is reported once, after its
// last attempt, whichever way that ends.
func TestATestRepeatIsReportedOnceAtTheEnd(t *testing.T) {
	parallel(t)
	for name, green := range map[string]bool{"then green": true, "then red": false} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, sha := f.building()
			f.knownTests(r, "TestA")
			f.red(r.ID, failedLog("TestA"))
			if s := f.report(r.ID); s.State.String() != apigen.ReleaseStepStateQueued.String() || s.LeaseID != nil {
				t.Fatalf("reported before the last attempt: %+v", s)
			}
			want := requests.VerdictRed
			if green {
				want = requests.VerdictGreen
				f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
			} else {
				f.red(r.ID, failedLog("TestA"))
			}
			f.reported(r.ID, reportLog)
			if v := f.verdictOf(r.ID, sha); v.State != want {
				t.Fatalf("%+v", v)
			}
			if s := f.report(r.ID); s.Attempt != 1 || s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
				t.Fatalf("%+v", s)
			}
		})
	}
}

// A step killed under its learned memory runs again at its declared one; it
// fails there, and only then the report runs, in the request's container.
func TestAMemoryRepeatIsReportedOnceAtTheEnd(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	ownVolumes(t, tgt)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", learnedSteps+
		"      if [ -f \"$QITS_MEMORY_CGROUP/fail\" ]; then echo broken; exit 1; fi\n")
	for range checkout.LearnMinRuns {
		f.readyRequest()
	}
	for _, name := range []string{"oom-once", "fail"} {
		if err := os.WriteFile(filepath.Join(cg, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r, sha := f.folded()
	f.untilLong("the report ended", func() bool {
		for _, s := range f.steps(r.ID) {
			if s.Step == dsl.ReportsStep && s.FinishedAt != nil {
				return true
			}
		}
		return false
	})
	failed, report := f.run(f.testStep(r.ID)), f.run(f.report(r.ID))
	if failed.Attempt != 2 || failed.State != apigen.ReleaseStepStateFailed.String() {
		t.Fatalf("%+v", failed)
	}
	if report.State != apigen.ReleaseStepStateSucceeded.String() || report.Attempt != 1 || report.StartedAt == nil || report.StartedAt.Before(*failed.FinishedAt) {
		t.Fatalf("%+v %s", report, detail(report.Detail))
	}
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || *v.StepRunID != failed.ID {
		t.Fatalf("%+v", v)
	}
	f.setState(r.ID, requests.Rejected, nil)
	f.until("the volume goes", func() bool {
		return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateReleased.String()
	})
}

// A move planned again after a rerun keeps the steps that succeeded, but not
// the report of the build that failed before the rerun.
func TestAReplanDoesNotKeepTheReportOfAFailedBuild(t *testing.T) {
	fold := apigen.ReleaseWorktreeKindFold.String()
	f := newFixture(t)
	r, _ := f.rejected()
	f.reported(r.ID, reportLog)
	if err := f.s.Rerun(f.ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	f.setState(r.ID, requests.Folded, nil)
	f.pass()
	f.pass()
	f.sqlExec("update release_step_run set digest = 'older' where id = $1", f.stepOfGen(r.ID, fold, "check lockfile origins", 2).ID)
	f.exit(r.ID, fold, "checkout", 0, false)
	for range 3 {
		f.pass()
	}
	if s := f.stepOfGen(r.ID, fold, buildChecks[0], 3); !strings.HasPrefix(detail(s.Detail), "Kept:") {
		t.Fatalf("not planned again: %+v %s", s, detail(s.Detail))
	}
	if s := f.stepOfGen(r.ID, fold, dsl.ReportsStep, 3); s.State.String() != apigen.ReleaseStepStateQueued.String() {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
}
