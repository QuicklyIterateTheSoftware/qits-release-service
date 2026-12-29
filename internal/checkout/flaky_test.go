package checkout_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/deployedpacts"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

func failedLog(tests ...string) string {
	log := "=== Failed\n"
	for _, n := range tests {
		log += "=== FAIL: internal/server " + n + " (0.01s)\n    a_test.go:9: got 0 from " + n + "\n\n"
	}
	return log + "DONE 9 tests, 1 failure in 1.0s\n"
}

// red ends the build step's current attempt with exit 1 and log.
func (f *fixture) red(id, log string) {
	f.t.Helper()
	lease := f.leaseOf(f.step(id, apigen.ReleaseWorktreeKindFold.String(), "build"))
	f.sys.mu.Lock()
	f.sys.logs[lease] = log
	f.sys.mu.Unlock()
	f.exit(id, apigen.ReleaseWorktreeKindFold.String(), "build", 1, false)
	f.pass()
}

// knownTests makes the repository's tests known as passed before.
func (f *fixture) knownTests(r store.ReleaseRequest, tests ...string) {
	f.t.Helper()
	for i := range tests {
		tests[i] = "qits.wohlben.eu/x/internal/server." + tests[i]
	}
	if err := f.q.AddTestPasses(f.ctx, store.AddTestPassesParams{RepoID: r.RepoID, Sha: strings.Repeat("a", 40), At: time.Now().Add(-time.Hour), Names: tests}); err != nil {
		f.t.Fatal(err)
	}
}

// board is a fake qits-projects: it files, comments and answers a status.
type board struct {
	down     bool
	filed    []projects.Ticket
	comments []string
	status   string
}

func (b *board) CreateTicket(_ context.Context, t projects.Ticket) (string, error) {
	if b.down {
		return "", errors.New("qits-projects is down")
	}
	b.filed = append(b.filed, t)
	return "qits-" + string(rune('0'+len(b.filed))), nil
}
func (b *board) Comment(_ context.Context, id, body string) error {
	b.comments = append(b.comments, id+": "+body)
	return nil
}
func (b *board) Status(context.Context, string) (string, error) {
	if b.status == "" {
		return "", projects.ErrNotFound
	}
	return b.status, nil
}

func (f *fixture) flaky() []requests.FlakyTest {
	f.t.Helper()
	v, err := (&requests.Service{DB: f.s.DB}).FlakyTestsOf(f.ctx, []string{"project-1"})
	if err != nil {
		f.t.Fatal(err)
	}
	return v.Tests
}

// Green, red, green on one commit: the request goes on, the failure stays
// on the step, and the test gets one ticket.
func TestAFlakyTestDoesNotBlockAndGetsATicket(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.knownTests(r, "TestA/b")
	f.red(r.ID, failedLog("TestA/b"))
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
	if s.State.String() == apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "runs again on the same commit") && s.LeaseID == nil {
		t.Fatalf("it does not run again: %+v %s", s, detail(s.Detail))
	}
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
	if d := detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail); !strings.Contains(d, "failed before on the same commit") || !strings.Contains(d, "TestA/b (flaky)") {
		t.Fatalf("the step does not show the failure: %s", d)
	}
	got := f.flaky()
	if len(got) != 1 || got[0].Name != "qits.wohlben.eu/x/internal/server.TestA/b" || got[0].Failures != 1 || got[0].Sha != sha || got[0].Ticket != nil ||
		len(got[0].Lines) != 1 || !strings.Contains(got[0].Lines[0], "got 0") {
		t.Fatalf("%+v", got)
	}

	// A filing that fails is tried again, and files once.
	b := &board{down: true}
	f.s.Tickets = b
	if err := f.s.FlakyPass(f.ctx); err == nil {
		t.Fatal("a failed filing said nothing")
	}
	b.down = false
	for range 2 {
		if err := f.s.FlakyPass(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.filed) != 1 || len(b.comments) != 0 || b.filed[0].TicketType != "BUG" || !strings.Contains(b.filed[0].Title, "TestA/b") {
		t.Fatalf("%+v %v", b.filed, b.comments)
	}
	for _, want := range []string{sha, r.QualifiedID, "`build`", "got 0 from TestA/b"} {
		if !strings.Contains(b.filed[0].Description, want) {
			t.Errorf("%q is not in the ticket:\n%s", want, b.filed[0].Description)
		}
	}
	if got := f.flaky(); got[0].Ticket == nil || *got[0].Ticket != "qits-1" {
		t.Fatalf("%+v", got)
	}

	// Another failure: a comment while the ticket is open, a new ticket
	// that names the old one once it is done.
	again := func(attempt int32) {
		t.Helper()
		if err := f.q.AddTestFailure(f.ctx, store.AddTestFailureParams{ProjectID: r.ProjectID, RepoID: r.RepoID, RequestID: r.ID, QualifiedID: r.QualifiedID,
			StepRunID: s.ID, Step: "build", Attempt: attempt, Sha: sha, Name: got[0].Name, Lines: store.JSON([]byte("[]")), FailedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		open, err := f.q.ListOpenTestFailures(f.ctx, store.ListOpenTestFailuresParams{RepoID: r.RepoID, Sha: sha, Step: "build"})
		if err != nil || len(open) != 1 {
			t.Fatal(open, err)
		}
		now := time.Now()
		if err := f.q.SetTestFailurePassed(f.ctx, store.SetTestFailurePassedParams{ID: open[0].ID, PassedAt: &now, Flaky: true, Name: open[0].Name}); err != nil {
			t.Fatal(err)
		}
		if err := f.s.FlakyPass(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	b.status = "IMPLEMENTING"
	again(11)
	if len(b.filed) != 1 || len(b.comments) != 1 || !strings.HasPrefix(b.comments[0], "qits-1: ") {
		t.Fatalf("%d filed, %v", len(b.filed), b.comments)
	}
	b.status = "DONE"
	again(12)
	if len(b.filed) != 2 || !strings.Contains(b.filed[1].Description, "Earlier ticket of the same test: qits-1") {
		t.Fatalf("%+v", b.filed)
	}
	if got := f.flaky(); len(got) != 1 || got[0].Failures != 3 || *got[0].Ticket != "qits-2" {
		t.Fatalf("%+v", got)
	}
}

// qits-5594: the ticket, and the comment for a later failure, have the error
// lines and the output of the failed test, redacted. The retry replaced the log
// of the failed attempt, so the ticket names the command only for a failure
// whose attempt is the run's last one. The stored log and the step's detail and
// failures have none of the lines that only mark an assertion.
func TestAFlakyTicketHasTheOutputOfTheFailedTest(t *testing.T) {
	parallel(t)
	event := func(line, kind string) string {
		return failures.GoErrorPrefix + `{"Action":"output","Package":"example.com/x/internal/server","Test":"TestA","Output":"` + line + `\n","OutputType":"` + kind + `"}` + "\n"
	}
	token := "qits_" + "tok_secret123"
	for name, c := range map[string]struct {
		known, log   string
		lines        string
		output       []string
		notInDetails string
	}{
		"gotestsum": {
			known: "example.com/x/internal/server.TestA",
			log: "=== Failed\n=== FAIL: internal/server TestA (0.01s)\n    a_test.go:8: " + token + " logged\n    a_test.go:9: wrong:\n        got 0\n    a_test.go:10: after\n\nDONE 9 tests, 1 failure in 1.0s\n" +
				event("    a_test.go:9: wrong:", "error") + event("        got 0", "error-continue"),
			lines:        "\n\nIts error lines:\n\n    a_test.go:9: wrong:\n    got 0\n\nThe output of the test:\n\n",
			output:       []string{"        a_test.go:8: <redacted> logged\n", "            got 0\n        a_test.go:10: after"},
			notInDetails: "a_test.go:8",
		},
		"surefire": {
			known: "eu.example.AlphaTest.addsUp",
			log: "[ERROR] eu.example.AlphaTest.addsUp -- Time elapsed: 0.01 s <<< FAILURE!\norg.opentest4j.AssertionFailedError: expected: <3> but was: <4>\n\tat eu.example.AlphaTest.addsUp(AlphaTest.java:12)\n\n" +
				"[ERROR] Failures: \n[ERROR]   AlphaTest.addsUp:12 expected: <3> but was: <4>\n[INFO] \n",
			lines:  "Its error lines:\n\n    line 12: expected: <3> but was: <4>\n\nThe output of the test:\n\n",
			output: []string{"    org.opentest4j.AssertionFailedError", "    \tat eu.example.AlphaTest.addsUp(AlphaTest.java:12)"},
		},
		"vitest": {
			known:  "src/a.spec.ts > adds",
			log:    " FAIL  src/a.spec.ts > adds\nAssertionError: expected 4 to be 3\n\n- Expected\n+ Received\n\n- 3\n+ 4\n\n ❯ src/a.spec.ts:5:3\n      5|   expect(4).toBe(3)\n\n⎯⎯⎯⎯⎯⎯[1/1]⎯\n",
			lines:  "Its error lines:\n\n    AssertionError: expected 4 to be 3\n\nThe output of the test:\n\n",
			output: []string{"    - Expected\n    + Received\n", "          5|   expect(4).toBe(3)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			r, sha := f.building()
			if err := f.q.AddTestPasses(f.ctx, store.AddTestPassesParams{RepoID: r.RepoID, Sha: strings.Repeat("a", 40), At: time.Now().Add(-time.Hour), Names: []string{c.known}}); err != nil {
				t.Fatal(err)
			}
			b := &board{}
			f.s.Tickets = b
			f.red(r.ID, c.log)
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")
			var stored, tests string
			if err := f.s.DB.QueryRow(f.ctx, `select l.text, coalesce(r.failures::text, '') || coalesce(r.detail, '') || f.output from release_step_log l
				join release_step_run r on r.id = l.step_run_id join release_test_failure f on f.step_run_id = r.id where r.id = $1`, s.ID).Scan(&stored, &tests); err != nil {
				t.Fatal(err)
			}
			if stored == "" || strings.Contains(stored, failures.GoErrorPrefix) || strings.Contains(tests, failures.GoErrorPrefix) || strings.Contains(tests, token) {
				t.Fatalf("stored\n%s\n%s", stored, tests)
			}
			if d := detail(s.Detail); c.notInDetails != "" && strings.Contains(d, c.notInDetails) {
				t.Errorf("the detail names a log line: %s", d)
			}
			f.built(r.ID)
			if err := f.s.FlakyPass(f.ctx); err != nil || len(b.filed) != 1 {
				t.Fatal(err, b.filed)
			}
			has := func(text string, logs bool) {
				t.Helper()
				for _, want := range append([]string{c.lines}, c.output...) {
					if !strings.Contains(text, want) {
						t.Errorf("%q is not in\n%s", want, text)
					}
				}
				if strings.Contains(text, "--logs") != logs || strings.Contains(text, "The log of attempt 1 is not kept: the retry replaced it.") == logs || strings.Contains(text, token) {
					t.Errorf("the log can be read: %v; the ticket says\n%s", logs, text)
				}
			}
			has(b.filed[0].Description, false)

			// It fails in a run that did not run again, and passes in a later one.
			b.status = "IMPLEMENTING"
			f.sqlExec(`insert into release_test_failure (project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id, step, attempt, sha, name, lines, output, failed_at, passed_at, flaky)
				select project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id, step, attempt + 1, sha, name, lines, output, failed_at, passed_at, flaky from release_test_failure where sha = $1`, sha)
			if err := f.s.FlakyPass(f.ctx); err != nil || len(b.comments) != 1 {
				t.Fatal(err, b.comments)
			}
			has(b.comments[0], true)
		})
	}
}

// Red then green alone is no flaky test: it never passed before. The
// request goes on all the same.
func TestANewTestThatPassesTheSecondTimeIsNotCalledFlaky(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.red(r.ID, failedLog("TestNew"))
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
	b := &board{}
	f.s.Tickets = b
	if err := f.s.FlakyPass(f.ctx); err != nil || len(b.filed) != 0 || len(f.flaky()) != 0 {
		t.Fatalf("%v %+v %+v", err, b.filed, f.flaky())
	}
	if d := detail(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build").Detail); !strings.Contains(d, "TestNew (it never passed before") {
		t.Fatal(d)
	}
}

// A test that fails twice at a commit is a real failure.
func TestATestThatFailsAgainRejects(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.knownTests(r, "TestA", "TestB")
	f.red(r.ID, failedLog("TestA", "TestB"))
	f.red(r.ID, failedLog("TestA"))
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || !strings.Contains(text(v.Detail), "TestA") {
		t.Fatalf("%+v", v)
	}
	if s := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")); s.Attempt != 2 || s.TestRetries != 1 {
		t.Fatalf("attempt %d, %d test retries", s.Attempt, s.TestRetries)
	}
	if got := f.flaky(); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

// Other tests failed the second time: neither failed twice, so the step
// runs a third time, and never a fourth.
func TestOtherFailuresRunOnceMore(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.knownTests(r, "TestA", "TestB", "TestC")
	f.red(r.ID, failedLog("TestA"))
	f.red(r.ID, failedLog("TestB"))
	f.red(r.ID, failedLog("TestC"))
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
		t.Fatalf("%+v", v)
	}
	if s := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")); s.Attempt != 3 {
		t.Fatalf("attempt %d", s.Attempt)
	}
}

// Anything but failed tests rejects at once. A compile error beside a
// failed test is found by the second run, which cannot pass either.
func TestACompileErrorDoesNotRunAgain(t *testing.T) {
	f := newFixture(t)
	r, sha := f.building()
	f.red(r.ID, "internal/a.go:3:4: undefined: x\n")
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed {
		t.Fatalf("%+v", v)
	}
	if s := f.run(f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build")); s.Attempt != 1 {
		t.Fatalf("attempt %d", s.Attempt)
	}
}

// The report step's names are the history: a green build makes its tests known.
func TestAGreenBuildMakesItsTestsKnown(t *testing.T) {
	f := newFixture(t)
	r, _ := f.building()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "build", 0, false)
	f.reported(r.ID, strings.Join(reports.PassedLines([]string{"x/internal/server.TestA", "x/internal/server.TestB"}), "\n")+"\n"+reportLog)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.ReportsStep); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
	got, err := f.q.ListTestPasses(f.ctx, store.ListTestPassesParams{RepoID: r.RepoID, Before: time.Now().Add(time.Hour)})
	if err != nil || strings.Join(got, ",") != "x/internal/server.TestA,x/internal/server.TestB" {
		t.Fatal(got, err)
	}
}

// provider is a go-service whose build verifies the deployed pacts (qits-5294).
type provider struct {
	*fixture
	r   store.ReleaseRequest
	sha string
}

const (
	providerBuild = "build and test"
	pactTest      = "TestConsumerPacts/qits-x/qits-landing-app/refuse"
)

// The sets two fetches may print.
var (
	oldPacts = pactSet("a")
	newPacts = pactSet("b")
)

func pactSet(c string) string {
	return noPacts + deployedpacts.SetPrefix + strings.Repeat(c, 64) + "\n"
}

// newProvider folds a request of a provider whose tests all passed before.
func newProvider(t *testing.T, tests ...string) *provider {
	f := newFixture(t)
	f.repo.Commit("main", ".config/qits/release.yml", "archetype: go-service\nartifacts: []\n")
	f.repo.Commit("main", ".config/qits/release-steps.yml", "memory: {}\n")
	r, sha := f.folded()
	f.knownTests(r, tests...)
	return &provider{fixture: f, r: r, sha: sha}
}

// reach passes every step of the fold's newest move until name holds a lease.
func (p *provider) reach(name string) {
	p.t.Helper()
	for range 40 {
		p.pass()
		w := p.worktree(p.r.ID, apigen.ReleaseWorktreeKindFold.String())
		for _, s := range p.steps(p.r.ID) {
			if s.WorktreeID != w.ID || s.Generation != w.Generation || s.LeaseID == nil || s.FinishedAt != nil {
				continue
			}
			if s.Step == name {
				return
			}
			p.sys.set(*s.LeaseID, system.Exited, code(0), false)
		}
	}
	p.t.Fatalf("%s never started:%s", name, p.describe())
}

// fetched runs the fold up to its build, its fetch having printed log.
func (p *provider) fetched(log string) {
	p.t.Helper()
	p.reach(dsl.DeployedPactsStep)
	p.fetchedPacts(p.r.ID, log, 0)
	p.reach(providerBuild)
}

// fails ends the build's current attempt with test failed.
func (p *provider) fails(test string) {
	p.t.Helper()
	fold := apigen.ReleaseWorktreeKindFold.String()
	lease := p.leaseOf(p.step(p.r.ID, fold, providerBuild))
	p.sys.mu.Lock()
	p.sys.logs[lease] = failedLog(test)
	p.sys.mu.Unlock()
	p.exit(p.r.ID, fold, providerBuild, 1, false)
	p.pass()
}

// rejected is a run whose build failed twice on test, and was reported.
func (p *provider) rejected(test string) {
	p.t.Helper()
	p.fails(test)
	p.fails(test)
	if v := p.verdictOf(p.r.ID, p.sha); v.State != requests.VerdictRed {
		p.t.Fatalf("%+v", v)
	}
	p.reported(p.r.ID, reportLog)
}

func (p *provider) rerun() {
	p.t.Helper()
	if err := p.s.Rerun(p.ctx, p.r.ID); err != nil {
		p.t.Fatal(err)
	}
}

// passes lets the build pass, and wants tickets filed, as many tests in the
// flaky list, and says in the step's detail.
func (p *provider) passes(tickets int, says string) {
	p.t.Helper()
	fold := apigen.ReleaseWorktreeKindFold.String()
	p.exit(p.r.ID, fold, providerBuild, 0, false)
	b := &board{status: "IMPLEMENTING"} // a filed ticket stays open
	p.s.Tickets = b
	if err := p.s.FlakyPass(p.ctx); err != nil {
		p.t.Fatal(err)
	}
	s := p.step(p.r.ID, fold, providerBuild)
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || !strings.Contains(detail(s.Detail), says) {
		p.t.Errorf("%s, want %q: %s", s.State, says, detail(s.Detail))
	}
	if got := p.flaky(); len(b.filed) != tickets || len(got) != tickets {
		p.t.Errorf("%d tickets and %d flaky tests, want %d", len(b.filed), len(got), tickets)
	}
	if open, err := p.q.ListOpenTestFailures(p.ctx, store.ListOpenTestFailuresParams{RepoID: p.r.RepoID, Sha: p.sha, Step: providerBuild}); err != nil || len(open) != 0 {
		p.t.Errorf("failures no pass answered: %+v %v", open, err)
	}
}

// A pact test that was red and is green at one commit after the deployed pacts
// changed is not flaky: both runs were right (qits-5294, qdegs-rr-119).
func TestAPactTestThatPassesWithOtherPactsIsNotFlaky(t *testing.T) {
	p := newProvider(t, pactTest)
	p.fetched(oldPacts)
	p.rejected(pactTest)
	p.rerun()
	p.fetched(newPacts)
	p.passes(0, pactTest+" (it verified other deployed pacts when it failed, so it is not called flaky)")
}

func TestAPactTestThatPassesWithTheSamePactsIsFlaky(t *testing.T) {
	p := newProvider(t, pactTest)
	p.fetched(oldPacts)
	p.rejected(pactTest)
	p.rerun()
	p.fetched(oldPacts)
	p.passes(1, pactTest+" (flaky)")
}

// The attempts of one step run read the same fetched pacts, known or not.
func TestAPactTestThatPassesInTheSameRunIsFlaky(t *testing.T) {
	parallel(t)
	for name, log := range map[string]string{"known pacts": oldPacts, "unknown pacts": noPacts} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, pactTest)
			p.fetched(log)
			p.fails(pactTest)
			p.passes(1, pactTest+" (flaky)")
		})
	}
}

// Every other test keeps its rule, whatever the pacts did.
func TestAnotherTestThatPassesWithOtherPactsIsFlaky(t *testing.T) {
	p := newProvider(t, "TestA")
	p.fetched(oldPacts)
	p.rejected("TestA")
	p.rerun()
	p.fetched(newPacts)
	p.passes(1, "TestA (flaky)")
}

// A fetch that does not say which pacts it got passes, and never runs again
// for it. Its set is unknown, not the one of the fetch before it.
func TestAPactTestWhosePactsAreNotKnownIsNotFlaky(t *testing.T) {
	parallel(t)
	forged := deployedpacts.SetPrefix + strings.Repeat("a", 64) + "\n"
	for name, logs := range map[string]struct{ red, green string }{
		"the red run's":     {noPacts, oldPacts},
		"the green run's":   {oldPacts, noPacts},
		"neither":           {noPacts, noPacts},
		"a malformed line":  {oldPacts, noPacts + deployedpacts.SetPrefix + "\n"},
		"not its own lines": {oldPacts, noPacts + "x " + forged},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, pactTest)
			p.fetched(logs.red)
			p.rejected(pactTest)
			p.rerun()
			p.fetched(logs.green)
			if s := p.step(p.r.ID, apigen.ReleaseWorktreeKindFold.String(), dsl.DeployedPactsStep); s.Attempt != 1 {
				t.Errorf("the fetch ran %d times", s.Attempt)
			}
			p.passes(0, pactTest+" (it is not known whether both runs verified the same deployed pacts")
		})
	}
}

// A replan keeps the fetch without running it: the build still verifies what
// the fetch that ran got.
func TestAKeptFetchGivesTheBuildItsPacts(t *testing.T) {
	parallel(t)
	for name, c := range map[string]struct {
		green   string
		tickets int
		says    string
	}{
		"the same pacts": {oldPacts, 1, "(flaky)"},
		"other pacts":    {newPacts, 0, "it verified other deployed pacts"},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, pactTest)
			fold := apigen.ReleaseWorktreeKindFold.String()
			p.reach(dsl.DeployedPactsStep)
			// An older version of this service planned the build otherwise.
			p.sqlExec("update release_step_run set digest = 'older' where id = $1", p.step(p.r.ID, fold, providerBuild).ID)
			p.fetchedPacts(p.r.ID, oldPacts, 0)
			p.reach(providerBuild)
			if s := p.stepOfGen(p.r.ID, fold, dsl.DeployedPactsStep, 2); !strings.Contains(detail(s.Detail), "Kept:") {
				t.Fatalf("the fetch was not kept: %+v %s", s, detail(s.Detail))
			}
			p.rejected(pactTest)
			p.rerun()
			p.fetched(c.green)
			p.passes(c.tickets, c.says)
		})
	}
}

// A pact test that never passed before is told as any new test.
func TestANewPactTestIsNotCalledFlaky(t *testing.T) {
	p := newProvider(t)
	p.fetched(oldPacts)
	p.rejected(pactTest)
	p.rerun()
	p.fetched(newPacts)
	p.passes(0, pactTest+" (it never passed before")
}
