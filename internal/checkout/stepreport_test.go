package checkout_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

const uploadedLog = reports.UploadPrefix + reports.Uploaded + "\n"

// fullReport is a report of three tests, with text the store must take.
var fullReport = apigen.StepReport{
	Tests: []apigen.StepReportTest{
		{Suite: "a", Name: "one", File: "", Status: apigen.StepReportTestStatusPassed, DurationMs: 5, Message: "", Stack: "", Output: "x\x00y\xffz"},
		{Suite: "a", Name: "two", File: "", Status: apigen.StepReportTestStatusError, DurationMs: 7, Message: "why", Stack: "", Output: ""},
		{Suite: "b", Name: "three", File: "", Status: apigen.StepReportTestStatusSkipped, DurationMs: 0, Message: "", Stack: "", Output: ""},
	},
	Coverage: &apigen.StepReportCoverage{Unmeasured: []string{}, Files: []apigen.StepReportCoveredFile{
		{Path: "a\x00.go", Lines: 10, Covered: 7, Uncovered: [][]int64{{1, 3}}}, {Path: "b.go", Lines: 2, Covered: 2, Uncovered: [][]int64{}}}},
	Warnings: 1,
}

func reportOf(tests ...string) apigen.StepReport {
	r := apigen.StepReport{Tests: []apigen.StepReportTest{}, Warnings: 0}
	for _, n := range tests {
		r.Tests = append(r.Tests, apigen.StepReportTest{Suite: "s", Name: n, File: "", Status: apigen.StepReportTestStatusPassed, DurationMs: 1, Message: "", Stack: "", Output: ""})
	}
	return r
}

// one is the single value q answers.
func one[T any](f *fixture, q string, args ...any) T {
	f.t.Helper()
	var v T
	if err := f.s.DB.QueryRow(f.ctx, q, args...).Scan(&v); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return v
}

// The report step has the address of the door and no token, no other step
// has it; what it uploaded is stored, and its detail says so or why not.
func TestTheReportStep(t *testing.T) {
	parallel(t)
	const kind, collected = "FOLD", "test-results: collected (1 tests, 0 failed, 0 skipped); "
	for name, c := range map[string]struct {
		upload bool
		log    string
		detail string
	}{
		"stored":              {true, uploadedLog + reportLog, collected + "report stored: 3 tests"},
		"stored, answer lost": {true, reports.UploadPrefix + "not uploaded: timeout\n" + reportLog, collected + "report stored: 3 tests"},
		"an old tool":         {false, reportLog, collected + "no report stored: this step's tools image uploads none"},
		"refused":             {false, reports.UploadPrefix + "not uploaded: the service answered 413: too large\n" + reportLog, collected + "no report stored: not uploaded: the service answered 413: too large"},
		"said, not stored":    {false, uploadedLog + reportLog, collected + "no report stored, though the step uploaded one"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, sha := f.building()
			if _, ok := f.started(r.ID, "build").Env[reports.EnvUpload]; ok {
				t.Fatal("the build step has the report's address")
			}
			f.exit(r.ID, kind, "build", 0, false)
			l := f.started(r.ID, dsl.ReportsStep)
			if _, ok := l.Env["QITS_TOKEN"]; ok || l.MemoryMB != 0 || !strings.HasSuffix(l.Image, "/qits/build-images/release-tools:test") ||
				!strings.Contains(l.Env["QITS_RELEASE_STEP"], "exec qits-release-service collect-reports") ||
				l.Env[reports.EnvUpload] != "https://release.qits.example.org/release/api/step-report" {
				t.Fatalf("%+v", l)
			}
			if c.upload {
				if err := f.s.StoreReport(f.ctx, l.Env[tool.EnvNonce], fullReport); err != nil {
					t.Fatal(err)
				}
			}
			f.reported(r.ID, c.log)
			s := f.step(r.ID, kind, dsl.ReportsStep)
			if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || detail(s.Detail) != c.detail {
				t.Fatalf("%+v %s", s, detail(s.Detail))
			}
			if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
				t.Fatalf("%+v", v)
			}
		})
	}

	t.Run("no summary", func(t *testing.T) {
		f := newFixture(t)
		r, sha := f.building()
		f.exit(r.ID, kind, "build", 0, false)
		f.reported(r.ID, "test-results: collected\n")
		s := f.step(r.ID, kind, dsl.ReportsStep)
		if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "printed no report summary") {
			t.Fatalf("%+v", s)
		}
		if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
			t.Fatalf("%+v", v)
		}
	})
	if (checkout.Platform{}).ReportURL() != "" {
		t.Fatal("an address without a domain")
	}
}

// A report is taken only for the nonce of the report step that runs now, of
// the newest move of its worktree, and replaces the request's earlier one.
func TestAReportIsStoredForItsStep(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	build := f.started(r.ID, "build").Env[tool.EnvNonce]
	f.exit(r.ID, "FOLD", "build", 0, false)
	run := f.step(r.ID, "FOLD", dsl.ReportsStep)
	nonce := f.started(r.ID, dsl.ReportsStep).Env[tool.EnvNonce]
	refused := func(why, nonce string) {
		t.Helper()
		if err := f.s.StoreReport(f.ctx, nonce, reportOf("no")); !errors.Is(err, checkout.ErrNoReportStep) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	if err := f.s.StoreReport(f.ctx, nonce, fullReport); err != nil {
		t.Fatal(err)
	}
	if got := one[string](f, `select concat_ws(' ', step_run_id = $2, sha = $3, tests, failed, skipped, duration_ms, lines, covered, bytes > 0) from release_report where request_id = $1`,
		r.ID, run.ID, sha); got != "t t 3 1 1 12 12 9 t" {
		t.Fatal(got)
	}
	if got := one[string](f, `select string_agg(concat_ws('|', position, suite, name, status, message, output), E'\n' order by position) from release_report_test where request_id = $1`,
		r.ID); got != "0|a|one|passed||xy�z\n1|a|two|error|why|\n2|b|three|skipped||" {
		t.Fatalf("%q", got)
	}
	if got := one[string](f, `select payload::text from release_report`); !strings.Contains(got, "\"a\uFFFD.go\"") || strings.Contains(got, "tests") {
		t.Fatal(got)
	}
	// The same step again: a repeated upload.
	if err := f.s.StoreReport(f.ctx, nonce, reportOf("four", "five")); err != nil {
		t.Fatal(err)
	}
	stored := `select string_agg(name, ' ' order by position) from release_report_test`
	if got := one[string](f, stored); got != "four five" {
		t.Fatal(got)
	}

	refused("no nonce", "")
	refused("another nonce", strings.Repeat("0", 32))
	refused("the build step's", build)
	for _, c := range []struct{ why, change, back string }{
		{"queued", `update release_step_run set state = 'QUEUED' where id = $1`, `update release_step_run set state = 'LEASED' where id = $1`},
		{"ended", `update release_step_run set state = 'SUCCEEDED' where id = $1`, `update release_step_run set state = 'RUNNING' where id = $1`},
		{"another step", `update release_step_run set step = 'other' where id = $1`, `update release_step_run set step = 'submit reports' where id = $1`},
		{"the repository's own", `update release_step_run set owner = 'repository' where id = $1`, `update release_step_run set owner = 'platform' where id = $1`},
		{"superseded", `update release_worktree set generation = generation + 1 where id = (select worktree_id from release_step_run where id = $1)`,
			`update release_worktree set generation = generation - 1 where id = (select worktree_id from release_step_run where id = $1)`},
		{"left", `update release_worktree set state = 'LEFT' where id = (select worktree_id from release_step_run where id = $1)`,
			`update release_worktree set state = 'READY' where id = (select worktree_id from release_step_run where id = $1)`},
		{"after a later step's", `update release_report set step_run_id = $1 + 1`, `update release_report set step_run_id = $1 + 0`},
	} {
		f.sqlExec(c.change, run.ID)
		refused(c.why, nonce)
		f.sqlExec(c.back, run.ID)
	}
	if got := one[string](f, stored); got != "four five" {
		t.Fatalf("a refused report was stored: %s", got)
	}
	// All of it is one insert after another, in order.
	many := make([]string, 2500)
	for i := range many {
		many[i] = "t"
	}
	if err := f.s.StoreReport(f.ctx, nonce, reportOf(many...)); err != nil {
		t.Fatal(err)
	}
	if got := one[string](f, `select concat_ws(' ', count(*), min(position), max(position)) from release_report_test`); got != "2500 0 2499" {
		t.Fatal(got)
	}
	f.sqlExec(`delete from release_request where id = $1`, r.ID)
	if got := one[int](f, `select (select count(*) from release_report)::int + (select count(*) from release_report_test)::int`); got != 0 {
		t.Fatalf("%d rows outlive the request", got)
	}
}

// The numbers of the last green build and of the newest release are kept by
// repository, and outlive the report, which goes 14 days after an ended
// request's upload, and past the limit of all.
func TestReportsArePrunedAndTheirTotalsStay(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, sha := f.building()
	f.exit(r.ID, "FOLD", "build", 0, false)
	if err := f.s.StoreReport(f.ctx, f.started(r.ID, dsl.ReportsStep).Env[tool.EnvNonce], fullReport); err != nil {
		t.Fatal(err)
	}
	f.pass()
	totals := `select coalesce(string_agg(concat_ws(' ', basis, repo_id = $1, qualified_id = $2, sha = $3, version, tests, failed, skipped, duration_ms, lines, covered, suites), E'\n' order by basis), '')
		from release_report_totals`
	of := func() string { return one[string](f, totals, r.RepoID, r.QualifiedID, sha) }
	if got := of(); got != "" {
		t.Fatalf("kept before the verdict: %s", got)
	}
	f.reported(r.ID, uploadedLog+reportLog)
	f.pass()
	const green = `GREEN t t t 3 1 1 12 12 9 {"a": 2, "b": 1}`
	if got := of(); got != green {
		t.Fatal(got)
	}
	release := func(version string, sha string, at time.Time) {
		t.Helper()
		f.sqlExec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at, tagged_at)
			values ($1, $2, 'REAL', 'DONE', $3, $3, '{}', $4, $4, $4)`, r.ID, sha, version, at)
	}
	// One of another commit than the report's has no numbers.
	release("2026.2.2", strings.Repeat("b", 40), c.now().Add(time.Second))
	f.pass()
	if got := of(); got != green {
		t.Fatal(got)
	}
	release("2026.1.1", sha, c.now())
	f.pass()
	const both = green + "\n" + `RELEASED t t t 2026.1.1 3 1 1 12 12 9 {"a": 2, "b": 1}`
	if got := of(); got != both {
		t.Fatal(got)
	}

	state := func() string {
		return one[string](f, `select concat_ws(' ', tests, (select count(*) from release_report_test), payload = '{}', bytes = 0, pruned_at is not null) from release_report`)
	}
	c.add(15 * 24 * time.Hour)
	f.pass()
	if got := state(); got != "3 3 f f f" {
		t.Fatalf("an open request's report: %s", got)
	}
	f.setState(r.ID, requests.Withdrawn, nil)
	c.add(11 * time.Minute)
	f.pass()
	if got := state(); got != "3 0 t t t" {
		t.Fatalf("an ended request's report: %s", got)
	}
	f.sqlExec(`delete from release_request where id = $1`, r.ID)
	if got := of(); got != both {
		t.Fatalf("the totals went: %s", got)
	}
}

// qits-6145: durable size_bytes, size_compressed_bytes and size_summary survive
// PruneStepReports on release_report and are copied to release_report_totals.
func TestSizeSummarySurvivesPruningAndCopiesToTotals(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.building()
	f.exit(r.ID, "FOLD", "build", 0, false)
	comp := int64(340)
	withSizes := fullReport
	withSizes.Sizes = &apigen.StepReportSizes{
		Producer: "angular-esbuild",
		Totals:   apigen.BuildSizeTotalsDto{RawBytes: 1200, CompressedBytes: &comp},
		Categories: []apigen.BuildSizeCategoryDto{
			{Category: "initial", RawBytes: 1200, CompressedBytes: &comp, Count: 1},
		},
		Entries: []apigen.BuildSizeEntryDto{{
			Name: "main.js", File: "browser/main-ABC12345.js", Category: "initial",
			RawBytes: 1200, CompressedBytes: &comp, EntryPoint: "src/main.ts",
			Inputs:          []apigen.BuildSizeInputDto{{Path: "src/main.ts", Group: "src", Bytes: 1200}},
			TruncatedInputs: 0,
		}},
	}
	if err := f.s.StoreReport(f.ctx, f.started(r.ID, dsl.ReportsStep).Env[tool.EnvNonce], withSizes); err != nil {
		t.Fatal(err)
	}
	f.reported(r.ID, uploadedLog+reportLog)
	f.pass()

	if got := one[string](f, `select concat_ws('|', size_bytes, size_compressed_bytes, size_summary->>'producer') from release_report_totals where basis = 'GREEN'`); got != "1200|340|angular-esbuild" {
		t.Fatalf("release_report_totals size summary: %q", got)
	}

	c.add(15 * 24 * time.Hour)
	f.setState(r.ID, requests.Withdrawn, nil)
	c.add(11 * time.Minute)
	f.pass()

	if got := one[string](f, `select concat_ws('|', payload = '{}', pruned_at is not null, size_bytes, size_compressed_bytes, size_summary->>'producer', jsonb_array_length(size_summary->'entries')) from release_report where request_id = $1`, r.ID); got != "t|t|1200|340|angular-esbuild|1" {
		t.Fatalf("pruned release_report lost durable size summary: %q", got)
	}
}
