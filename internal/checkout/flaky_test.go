package checkout_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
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
	v, err := (&requests.Service{DB: f.s.DB}).ProjectFlakyTests(f.ctx, "project-1")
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
