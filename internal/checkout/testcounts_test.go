package checkout_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
)

// countedSteps print the tests of a vitest suite and of a Go module, and wait
// between them for the files one and two.
func countedSteps(dir string) string {
	wait := func(file string) string {
		return "      until [ -e '" + filepath.Join(dir, file) + "' ]; do sleep 0.05; done\n"
	}
	return "build:\n  - name: test\n    memory: 1000\n    script: |\n" +
		"      echo ' ❯ src/a.spec.ts (80 tests | 1 failed) 312ms'\n      echo '   × says Bearer qits_tok_abc 3ms'\n" + wait("one") +
		"      echo ' ✓ src/b.spec.ts (20 tests | 2 skipped) 12ms'\n      echo 'qits-release-tests: root 5 run, 0 failed, 1 skipped'\n" + wait("two") +
		"      echo 'qits-release-tests: root 7 run, 0 failed, 1 skipped'\n      exit $(cat '" + filepath.Join(dir, "two") + "')\n"
}

// qits-5228: a running step says how many tests it ran, failed ones too; a
// process that starts goes on with the right count; the whole count stays when
// the step ended; and the next run of the step expects as many. Before a good
// run a build step expects what the last green report holds.
func TestARunningStepCountsItsTests(t *testing.T) {
	f := newFixture(t)
	tgt := f.usePipeline(4)
	tgt.Capacity = 20000
	tgt.PageBytes = 64 << 10
	ownVolumes(t, tgt)
	dir := t.TempDir()
	write := func(file, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f.repo.Commit("main", ".config/qits/release-steps.yml", countedSteps(dir))
	r, _ := f.folded()
	f.untilLong("the test runs", f.stepIs(r.ID, "test", apigen.ReleaseStepStateRunning.String()))
	count := checkout.CounterOfTests(f.s)
	says := func(run, failed, skipped, expected int64) {
		t.Helper()
		var got *apigen.ReleaseStepTestsDto
		f.untilLong("the tests are counted", func() bool {
			if err := count(f.ctx); err != nil {
				t.Fatal(err)
			}
			got = f.testStep(r.ID).Tests
			return got != nil && got.Run == run
		})
		if got.Failed != failed || got.Skipped != skipped || got.Expected == nil != (expected == 0) || got.Expected != nil && *got.Expected != expected {
			t.Fatalf("counted %+v (expected %v)", got, got.Expected)
		}
		if failed == 1 && !slices.Equal(got.FailedTests, []string{"src/a.spec.ts > says Bearer <redacted>"}) {
			t.Fatalf("the failed tests are %q", got.FailedTests)
		}
	}
	says(80, 1, 0, 0)
	write("one", "")
	says(105, 1, 3, 0)
	f.restart()
	count = checkout.CounterOfTests(f.s)
	says(105, 1, 3, 0)

	// The step ends with tests no read counted.
	write("two", "0")
	f.untilLong("the test ended", f.stepIs(r.ID, "test", apigen.ReleaseStepStateSucceeded.String()))
	ended := f.testStep(r.ID)
	if ended.Tests == nil || ended.Tests.Run != 107 || ended.Tests.Failed != 1 {
		t.Fatalf("the ended step says %+v", ended.Tests)
	}
	p, err := f.s.StepLog(f.ctx, r.ID, ended.ID, "stored:0")
	if err != nil || !strings.Contains(p.Text, "src/b.spec.ts (20 tests") || strings.Contains(p.Text, testcount.Prefix) {
		t.Fatalf("the kept log: %v\n%s", err, p.Text)
	}

	// Its next run, which fails, starts at none and expects the last one's.
	if err := os.Remove(filepath.Join(dir, "two")); err != nil {
		t.Fatal(err)
	}
	f.fold(f.request(r.ID), "FOLDED", nil)
	f.untilLong("the test runs again", func() bool {
		return f.testStep(r.ID).ID != ended.ID && f.stepIs(r.ID, "test", apigen.ReleaseStepStateRunning.String())()
	})
	if got := f.testStep(r.ID).Tests; got != nil {
		t.Fatalf("a run that counted nothing says %+v", got)
	}
	says(105, 1, 3, 107)
	write("two", "1")
	f.untilLong("the test failed", f.stepIs(r.ID, "test", apigen.ReleaseStepStateFailed.String()))
	failed := f.testStep(r.ID)
	if tail := text(f.run(failed).LogTail); strings.Contains(tail, testcount.Prefix) || !strings.Contains(tail, "src/b.spec.ts") {
		t.Fatalf("the failed step kept %s", tail)
	}
	if failed.Tests == nil || failed.Tests.Run != 107 {
		t.Fatalf("the failed step says %+v", failed.Tests)
	}

	// Without a good run that counted: the last green report's, for a step of
	// the build alone.
	f.sqlExec(`update release_step_run set tests = null`)
	f.sqlExec(`insert into release_report_totals (repo_id, basis, qualified_id, sha, at, tests, failed, skipped, duration_ms, suites)
		values ($1, 'GREEN', 'x-rr-1', 'a', now(), 4019, 0, 0, 1, '{}')`, r.RepoID)
	run := f.run(failed)
	for phase, want := range map[string]int64{"build": 4019, "automation": 0} {
		run.Phase = phase
		got, err := checkout.ExpectedTests(f.s, f.ctx, run)
		if err != nil || (got == nil) != (want == 0) || got != nil && *got != want {
			t.Errorf("%s expects %v (%v), want %d", phase, got, err, want)
		}
	}
}

// A count of an earlier attempt, or lower than the one stored, is not kept.
func TestAnOldCountIsNotStored(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	run := f.run(s)
	for _, c := range []struct {
		attempt int32
		log     string
		want    int64
	}{
		{run.Attempt, " ✓ a (5 tests)\n", 5}, {run.Attempt, " ✓ a (4 tests)\n", 5}, {run.Attempt + 1, " ✓ a (9 tests)\n", 5}, {run.Attempt, " ✓ a (6 tests)\n", 6},
	} {
		run.Attempt = c.attempt
		if err := checkout.SaveTests(f.s, f.ctx, run, testcount.Of(c.log)); err != nil {
			t.Fatal(err)
		}
		if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Tests; got == nil || got.Run != c.want {
			t.Fatalf("after %q of attempt %d: %+v", c.log, c.attempt, got)
		}
	}
	f.sqlExec(`update release_step_run set attempt = attempt + 1`)
	if got := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Tests; got != nil {
		t.Fatalf("a new attempt starts with %+v", got)
	}
}
