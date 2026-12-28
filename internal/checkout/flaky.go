package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/flaky"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Flaky tests (qits-4741, owner rulings 2026-12-22). A build step in which
// only tests failed runs again on the same commit. When it passes, the
// request goes on: a flaky test never blocks the pipeline, since it could
// block the release that fixes it. A test that fails again is a real
// failure. A test is flaky when it was green, red and green again, the last
// two at one commit; each gets a bug ticket. A pact test's input is not only
// the commit but also the deployed pacts, so both runs must have verified the
// same ones (qits-5294).

// maxTestRetries is how often a step runs again because tests failed. The
// second time is only for a run in which other tests failed than before.
const maxTestRetries = 2

// Tickets files the ticket of a flaky test; *projects.Client is one.
type Tickets interface {
	CreateTicket(ctx context.Context, t projects.Ticket) (string, error)
	Comment(ctx context.Context, qualifiedID, body string) error
	Status(ctx context.Context, qualifiedID string) (string, error)
}

// runsTests says whether run is a step of the repository's own build: the
// ones that run its tests.
func runsTests(run store.ReleaseStepRun) bool {
	return run.Phase == string(dsl.Build) && run.Owner != string(dsl.OwnerPlatform)
}

// verifiedPacts is the set of deployed pacts the build step run verifies, as
// its fetch told it (keepDeployedPacts); nil when it is not known.
func (s *Service) verifiedPacts(ctx context.Context, run store.ReleaseStepRun) (*string, error) {
	set, err := s.queries().DeployedPactsOfBuild(ctx, store.DeployedPactsOfBuildParams{WorktreeID: run.WorktreeID, Sha: run.Sha,
		Phase: string(dsl.Dependencies), Step: dsl.DeployedPactsStep, Owner: string(dsl.OwnerPlatform), Before: run.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return set, err
}

// otherPacts is why failure f of a pact test does not make it flaky though
// run passed at the same commit: run verified other deployed pacts, or it is
// not known whether it did (qits-5294). It is "" when both verified the same
// ones, as attempts of one step run always do, and for every other test.
func otherPacts(f store.ReleaseTestFailure, run store.ReleaseStepRun, pacts *string) string {
	switch {
	case !flaky.IsPactTest(f.Name) || f.StepRunID == run.ID:
		return ""
	case f.DeployedPacts == nil || pacts == nil:
		return "it is not known whether both runs verified the same deployed pacts, so it is not called flaky"
	case *f.DeployedPacts != *pacts:
		return "it verified other deployed pacts when it failed, so it is not called flaky"
	}
	return ""
}

// testsFailed records the tests that failed in run's attempt, and says
// whether the step runs again to find out if they are flaky: only when
// nothing but tests failed, all of them are known, and none of them failed
// in an earlier attempt too.
func (s *Service) testsFailed(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, sum *failures.Summary) (again bool, err error) {
	if !runsTests(run) || sum == nil {
		return false, nil
	}
	q := s.queries()
	earlier, err := q.ListTestFailuresOfRun(ctx, run.ID)
	if err != nil {
		return false, err
	}
	pacts, err := s.verifiedPacts(ctx, run)
	if err != nil {
		return false, err
	}
	failedBefore := map[string]bool{}
	for _, f := range earlier {
		if f.Attempt != run.Attempt {
			failedBefore[f.Name] = true
		}
	}
	again = sum.More == 0 && !sum.Cut && run.TestRetries < maxTestRetries && run.HeapRetries == 0
	for _, f := range sum.Failures {
		if f.Kind != apigen.ReleaseStepFailureDtoKindTest.String() {
			again = false
			continue
		}
		again = again && !failedBefore[f.Name]
		lines, _ := json.Marshal(f.Lines)
		if err := q.AddTestFailure(ctx, store.AddTestFailureParams{ProjectID: r.ProjectID, ProjectSlug: r.ProjectSlug, RepoID: r.RepoID, RepoName: r.RepoName,
			RequestID: r.ID, QualifiedID: r.QualifiedID, StepRunID: run.ID, Step: run.Step, Attempt: run.Attempt, Sha: run.Sha,
			Name: f.Name, Lines: store.JSON(lines), FailedAt: s.now(), DeployedPacts: pacts, Output: f.Output}); err != nil {
			return false, err
		}
	}
	return again, nil
}

// testAgain queues run to run once more on the same commit.
func (s *Service) testAgain(ctx context.Context, run store.ReleaseStepRun, sum *failures.Summary) error {
	run.TestRetries++
	if err := s.queries().SetStepTestRetries(ctx, store.SetStepTestRetriesParams{ID: run.ID, TestRetries: run.TestRetries}); err != nil {
		return err
	}
	run.Detail = ptr(clip(fmt.Sprintf("Attempt %d: %s\nThe step runs again on the same commit, to find out whether they are flaky.", run.Attempt, sum.Text(failureWidth))))
	return s.again(ctx, run)
}

// testsPassed answers run's success for the tests that failed in the same
// step at the same commit before: they are flaky when they had passed
// before they failed, and a pact test only when both runs verified the same
// deployed pacts. note says so on the step.
func (s *Service) testsPassed(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun) (note string, err error) {
	if !runsTests(run) {
		return "", nil
	}
	q := s.queries()
	open, err := q.ListOpenTestFailures(ctx, store.ListOpenTestFailuresParams{RepoID: r.RepoID, Sha: run.Sha, Step: run.Step})
	if err != nil || len(open) == 0 {
		return "", err
	}
	pacts, err := s.verifiedPacts(ctx, run)
	if err != nil {
		return "", err
	}
	type key struct {
		run     int64
		attempt int32
		name    string
	}
	used := map[key]bool{}
	for _, f := range open {
		used[key{f.StepRunID, f.Attempt, f.Name}] = true
	}
	var names []string
	seen := map[string]bool{}
	for _, f := range open {
		passed, err := q.ListTestPasses(ctx, store.ListTestPassesParams{RepoID: r.RepoID, Before: f.FailedAt})
		if err != nil {
			return "", err
		}
		p := store.SetTestFailurePassedParams{ID: f.ID, PassedAt: ptr(s.now()), Name: f.Name}
		label := f.Name + " (it never passed before, so it is not called flaky yet)"
		known, ok := flaky.Match(passed, f.Name)
		if why := otherPacts(f, run, pacts); ok && why != "" {
			label = f.Name + " (" + why + ")"
		} else if ok {
			p.Flaky, label = true, f.Name+" (flaky)"
			if k := (key{f.StepRunID, f.Attempt, known}); !used[k] {
				used[k], p.Name = true, known
			}
		}
		if err := q.SetTestFailurePassed(ctx, p); err != nil {
			return "", err
		}
		if !seen[label] {
			seen[label] = true
			names = append(names, label)
		}
	}
	return "It passed, but these tests failed before on the same commit:\n- " + strings.Join(names, "\n- "), nil
}

// flakyEvery is how often the tickets of flaky tests are filed; a filing
// that fails is tried again then.
const flakyEvery = time.Minute

// RunFlaky files the tickets of flaky tests until ctx ends.
func (s *Service) RunFlaky(ctx context.Context) {
	t := time.NewTicker(flakyEvery)
	defer t.Stop()
	for {
		// The loop's ctx is its lifetime: a pass it cancelled is the
		// shutdown, logged at INFO (qits-5238).
		if err := s.FlakyPass(ctx); shutdown.Stopping(ctx, ctx, err) {
			s.log().Info("a flaky test's ticket was not filed; it is tried again", "error", err, "reason", "shutdown")
		} else if err != nil {
			s.log().Warn("a flaky test's ticket was not filed; it is tried again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// FlakyPass tells the ticket of each flaky failure no ticket knows yet: a
// new bug ticket for a test that has none, or whose last one is closed;
// else a comment. One failure that cannot be told does not hold the others.
func (s *Service) FlakyPass(ctx context.Context) error {
	if s.Tickets == nil {
		return nil
	}
	release, ok, err := pglock.For(s.DB).Try(ctx, "flaky-tickets")
	if err != nil || !ok {
		return err
	}
	defer release()
	owed, err := s.queries().ListOwedFlakyFailures(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range owed {
		if err := s.reportFlaky(ctx, f); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f.Name, err))
		}
	}
	return errors.Join(errs...)
}

// closed are the ticket states after which a new failure needs a new ticket.
var closed = map[string]bool{"DONE": true, "DROPPED": true}

func (s *Service) reportFlaky(ctx context.Context, f store.ReleaseTestFailure) error {
	q := s.queries()
	kept, err := s.logKept(ctx, f)
	if err != nil {
		return err
	}
	earlier := ""
	t, err := q.GetFlakyTicket(ctx, store.GetFlakyTicketParams{RepoID: f.RepoID, Name: f.Name})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return err
	default:
		earlier = t.Ticket
		status, err := s.Tickets.Status(ctx, t.Ticket)
		if err == nil && !closed[status] {
			if err = s.Tickets.Comment(ctx, t.Ticket, "It failed again, and passed on the same commit.\n\n"+flakyRun(f, kept)); err == nil {
				return q.SetFlakyReported(ctx, store.SetFlakyReportedParams{ID: f.ID, ReportedAt: ptr(s.now())})
			}
		}
		if err != nil && !errors.Is(err, projects.ErrNotFound) {
			return err
		}
	}
	repo := text(f.RepoName)
	if repo == "" {
		repo = f.RepoID
	}
	body := "This test is flaky: it passed before, failed, and passed again on the same commit. qits-release filed this ticket by itself; the release was not blocked.\n\n" + flakyRun(f, kept) +
		"\n\nFind the cause and remove it, in the test or in the code: a flaky test can hide a real bug. A retry inside the test, a skipped test or a higher timeout is no fix. The fixed test passes many runs in a row, also under load."
	if earlier != "" {
		body += "\n\nEarlier ticket of the same test: " + earlier + "."
	}
	id, err := s.Tickets.CreateTicket(ctx, projects.Ticket{Archetype: "TICKET", Project: f.ProjectID, TicketType: "BUG",
		Title:       cutRunes(repo+": flaky test "+f.Name, 200),
		Impetus:     fmt.Sprintf("The test failed in %s and passed on the same commit.", f.QualifiedID),
		Description: body})
	if err != nil {
		return err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q = store.Open(tx)
	if err := q.PutFlakyTicket(ctx, store.PutFlakyTicketParams{RepoID: f.RepoID, Name: f.Name, Ticket: id, FiledAt: s.now()}); err != nil {
		return err
	}
	if err := q.SetFlakyReported(ctx, store.SetFlakyReportedParams{ID: f.ID, ReportedAt: ptr(s.now())}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// logKept says whether the stored log of f's step run is of the attempt that
// failed: a run keeps one log, so a retry whose log was read replaces it. A log
// that does not say its attempt counts as the last one's.
func (s *Service) logKept(ctx context.Context, f store.ReleaseTestFailure) (bool, error) {
	run, err := s.queries().GetStepRun(ctx, f.StepRunID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	kept, err := s.queries().GetStepLog(ctx, run.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if kept.Attempt != nil {
		return *kept.Attempt == f.Attempt, nil
	}
	return run.Attempt == f.Attempt, nil
}

// flakyRun is one failure as a ticket shows it; logKept says whether its log can
// still be read. The error lines and the output are the repository's own, so
// they are quoted as code.
func flakyRun(f store.ReleaseTestFailure, logKept bool) string {
	var lines []string
	_ = json.Unmarshal(f.Lines, &lines)
	out := fmt.Sprintf("- Repository: %s\n- Test: `%s`\n- Commit: %s\n- Run: %s, step `%s`, step run %d, attempt %d, %s\n",
		text(f.RepoName), strings.ReplaceAll(f.Name, "`", "'"), f.Sha, f.QualifiedID, f.Step, f.StepRunID, f.Attempt, f.FailedAt.UTC().Format(time.RFC3339))
	if logKept {
		out += fmt.Sprintf("- See the log: `qits release-request step %d --project %s --logs`", f.StepRunID, text(f.ProjectSlug))
	} else {
		out += fmt.Sprintf("- The log of attempt %d is not kept: the retry replaced it.", f.Attempt)
	}
	quote := func(title string, lines []string) {
		out += "\n\n" + title + ":\n"
		for _, l := range lines {
			out += "\n    " + l
		}
	}
	if len(lines) > 0 {
		quote("Its error lines", lines)
	}
	if f.Output != "" {
		quote("The output of the test", strings.Split(f.Output, "\n"))
	}
	return out
}

func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
