package requests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/enum"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The full test report of a request (qits-5225), as the API answers it.
// internal/checkout stores and prunes it.

// The codes of the refusals of one test.
const (
	noSuchTest         = "NO_SUCH_TEST"
	testReportReplaced = "TEST_REPORT_REPLACED"
	testReportPruned   = "TEST_REPORT_PRUNED"
)

// readReport calls read with the request and its report, nil when it has
// none. All that read asks q for is of that report: one that replaces it
// meanwhile is not seen.
func (s *Service) readReport(ctx context.Context, repoID, ref string, read func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error) error {
	return pgx.BeginTxFunc(ctx, s.DB, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		q := store.Open(tx)
		r, err := resolve(ctx, q, repoID, ref)
		if err != nil {
			return err
		}
		row, err := q.GetStepReport(ctx, r.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return read(q, r, nil)
		}
		if err != nil {
			return err
		}
		report := apigen.TestReportDto{Sha: row.Sha, Outdated: r.MergedSha == nil || *r.MergedSha != row.Sha, StoredAt: row.StoredAt.UTC(),
			StepRunID: row.StepRunID, PrunedAt: nil, Warnings: &row.Warnings,
			Numbers: apigen.TestReportNumbersDto{Tests: row.Tests, Failed: row.Failed, Skipped: row.Skipped, DurationMs: row.DurationMs, Lines: row.Lines, Covered: row.Covered}}
		if row.PrunedAt != nil {
			at := row.PrunedAt.UTC()
			report.PrunedAt, report.Warnings = &at, nil
		}
		return read(q, r, &report)
	})
}

// TestReport answers the request's report without its tests, beside the
// numbers of the last release before it and of its repository's last green
// build.
func (s *Service) TestReport(ctx context.Context, repoID, ref string) (out apigen.ReleaseRequestTestReportDto, _ error) {
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error {
		out = apigen.ReleaseRequestTestReportDto{Request: r.QualifiedID, Sha: r.MergedSha, Report: report, Released: nil, Green: nil}
		l, err := q.GetReleasedNumbers(ctx, store.GetReleasedNumbersParams{RepoID: r.RepoID, NotRequest: r.ID, EndedStates: EndedStates})
		switch {
		case err == nil:
			out.Released = &apigen.TestReportBaselineDto{Request: l.QualifiedID, Version: &l.Version, Sha: l.Sha, At: l.TaggedAt.UTC(),
				Numbers: apigen.TestReportNumbersDto{Tests: l.Tests, Failed: l.Failed, Skipped: l.Skipped, DurationMs: l.DurationMs, Lines: l.Lines, Covered: l.Covered}}
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		t, err := q.GetGreenNumbers(ctx, r.RepoID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		out.Green = &apigen.TestReportBaselineDto{Request: t.QualifiedID, Version: nil, Sha: t.Sha, At: t.At.UTC(),
			Numbers: apigen.TestReportNumbersDto{Tests: t.Tests, Failed: t.Failed, Skipped: t.Skipped, DurationMs: t.DurationMs, Lines: t.Lines, Covered: t.Covered}}
		return err
	})
	return out, err
}

// Tests answers the tests of the request's report without their long texts,
// the failed ones first: those with one of statuses, all when there are none,
// and with text in their suite or name.
func (s *Service) Tests(ctx context.Context, repoID, ref string, statuses []string, text string) (out apigen.ReleaseRequestTestsDto, _ error) {
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error {
		rows, err := q.ListStepReportTests(ctx, store.ListStepReportTestsParams{RequestID: r.ID, Statuses: statuses, Contains: text})
		out = apigen.ReleaseRequestTestsDto{Report: report, Tests: make([]apigen.TestReportEntryDto, 0, len(rows))}
		for _, t := range rows {
			out.Tests = append(out.Tests, apigen.TestReportEntryDto{Position: t.Position, Suite: t.Suite, Name: t.Name, File: t.File,
				Status: enum.Of(apigen.ParseStepReportTestStatus, t.Status), DurationMs: t.DurationMs, Message: clipTo(t.Message, 200), HasStack: t.HasStack, HasOutput: t.HasOutput})
		}
		return err
	})
	return out, err
}

// Test answers one test of the report stepRun made, with its texts. A
// position says nothing of another report, so it is refused once the request
// has a newer one.
func (s *Service) Test(ctx context.Context, repoID, ref string, stepRun int64, position int32) (out apigen.ReleaseRequestTestDto, _ error) {
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error {
		switch {
		case report == nil:
			return Missing(noSuchTest, "%s has no test report.", r.QualifiedID)
		case report.StepRunID != stepRun:
			return &Problem{Status: http.StatusConflict, Code: testReportReplaced, Message: "Another report took the place of the one named; list its tests again."}
		case report.PrunedAt != nil:
			return &Problem{Status: http.StatusGone, Code: testReportPruned, Message: "The tests of this report were pruned; only its numbers are kept."}
		}
		t, err := q.GetStepReportTest(ctx, store.GetStepReportTestParams{RequestID: r.ID, Position: position})
		if errors.Is(err, pgx.ErrNoRows) {
			return Missing(noSuchTest, "The report has no test %d.", position)
		}
		if err != nil {
			return err
		}
		out = apigen.ReleaseRequestTestDto{Position: t.Position, Suite: t.Suite, Name: t.Name, File: t.File,
			Status: enum.Of(apigen.ParseStepReportTestStatus, t.Status), DurationMs: t.DurationMs, Message: t.Message, Stack: t.Stack, Output: t.Output}
		return nil
	})
	return out, err
}

// TestReportDetails answers what the request's report holds beside its tests.
func (s *Service) TestReportDetails(ctx context.Context, repoID, ref string) (out apigen.ReleaseRequestTestReportDetailsDto, _ error) {
	err := s.readReport(ctx, repoID, ref, func(q *store.Queries, r store.ReleaseRequest, report *apigen.TestReportDto) error {
		out = apigen.ReleaseRequestTestReportDetailsDto{Report: report, Coverage: nil, Contracts: nil, GoldenMasterCoverage: nil}
		if report == nil {
			return nil
		}
		payload, err := reportPayload(ctx, q, r.ID)
		if err != nil {
			return err
		}
		// The upload may name a list null.
		if c := payload.Coverage; c != nil {
			c.Unmeasured, c.Files = nonNil(c.Unmeasured), nonNil(c.Files)
			for i := range c.Files {
				c.Files[i].Uncovered = nonNil(c.Files[i].Uncovered)
			}
		}
		if c := payload.Contracts; c != nil {
			c.Pacts, c.Verifications = nonNil(c.Pacts), nonNil(c.Verifications)
			for i := range c.Verifications {
				c.Verifications[i].Consumers = nonNil(c.Verifications[i].Consumers)
			}
		}
		if u := payload.GoldenMasterCoverage; u != nil {
			u.First = nonNil(u.First)
		}
		out.Coverage, out.Contracts, out.GoldenMasterCoverage = payload.Coverage, payload.Contracts, payload.GoldenMasterCoverage
		return nil
	})
	return out, err
}

// reportPayload is what the request's stored report holds beside its tests.
func reportPayload(ctx context.Context, q *store.Queries, requestID string) (out apigen.StepReport, _ error) {
	b, err := q.GetStepReportPayload(ctx, requestID)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}
