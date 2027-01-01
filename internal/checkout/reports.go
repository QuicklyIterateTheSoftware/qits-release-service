package checkout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// isReport says whether run is the platform's report step, the one step
// marked always (dsl.PlanStep.Always). No repository can name a step so.
func isReport(run store.ReleaseStepRun) bool {
	return run.Phase == string(dsl.Build) && run.Step == dsl.ReportsStep && run.Owner == string(dsl.OwnerPlatform)
}

// afterFailure says whether run is the report step of w's newest move and
// an earlier step of the build failed (qits-5225). The verdict is that
// step's: whatever the report does, w and its detail stay as they are.
func afterFailure(w store.ReleaseWorktree, run store.ReleaseStepRun) bool {
	return w.State == Failed && run.Generation == w.Generation && isReport(run)
}

// reportedFailures are the failures of a build step after which there is
// something to report on: it ran, and its worktree is still there. Not a lost
// lease, a step that never started or a person's cancel, nor a plan failure,
// which may be planned again (replanStale).
var reportedFailures = []string{FailStep, FailMemory, FailTimeout}

// reportsAfter is the queued report step of run's move, when it still runs
// after run failed with failure; else none.
func (s *Service) reportsAfter(ctx context.Context, run store.ReleaseStepRun, failure string) ([]int64, error) {
	if run.Phase != string(dsl.Build) || !slices.Contains(reportedFailures, failure) {
		return nil, nil
	}
	live, err := s.queries().ListLiveStepsOfWorktree(ctx, run.WorktreeID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for _, st := range live {
		if isReport(st) && st.Generation == run.Generation && st.State == apigen.ReleaseStepStateQueued.String() {
			ids = append(ids, st.ID)
		}
	}
	return ids, nil
}

// reportTooLate skips the report step of a failed build that did not start
// within the start limit after the failure: a wait for memory or a node has
// no limit of its own, and a live step keeps the request's volume and place.
func (s *Service) reportTooLate(ctx context.Context, run store.ReleaseStepRun) error {
	why := fmt.Sprintf("it did not start within %s after the build failed", s.startTimeout())
	if run.LeaseID != nil {
		s.end(ctx, *run.LeaseID, why)
	}
	return s.finish(ctx, run, apigen.ReleaseStepStateSkipped.String(), "Skipped: "+why+".")
}

// ErrNoReportStep is an upload no running report step sent.
var ErrNoReportStep = errors.New("no report step runs with this nonce")

// ReportingStep is the report step that runs now with nonce and belongs to
// the newest move of its worktree, else ErrNoReportStep. The nonce is all an
// upload has: the step has no token, as the repository's code runs in its
// container (qits-5225).
func (s *Service) ReportingStep(ctx context.Context, nonce string) (store.GetReportingStepRow, error) {
	return reportingStep(ctx, s.queries(), nonce)
}

func reportingStep(ctx context.Context, q *store.Queries, nonce string) (store.GetReportingStepRow, error) {
	if !tool.IsNonce(nonce) {
		return store.GetReportingStepRow{}, ErrNoReportStep
	}
	run, err := q.GetReportingStep(ctx, store.GetReportingStepParams{Nonce: nonce, Phase: string(dsl.Build), Step: dsl.ReportsStep, Owner: string(dsl.OwnerPlatform)})
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNoReportStep
	}
	return run, err
}

// A report's tests are inserted reportBatch rows, or about reportBatchBytes
// of text, at a time.
const (
	reportBatch      = 1000
	reportBatchBytes = 4 << 20
)

// StoreReport stores the report the step with nonce uploaded, in the place
// of its request's earlier one. The request and the commit are the step's.
// The numbers are counted here, from the report itself.
func (s *Service) StoreReport(ctx context.Context, nonce string, r apigen.StepReport) error {
	tests := r.Tests
	r.Tests = []apigen.StepReportTest{}
	var rest map[string]json.RawMessage
	b, err := json.Marshal(r)
	if err == nil {
		err = json.Unmarshal([]byte(tool.Redact(string(b))), &rest)
	}
	if err != nil {
		return err
	}
	delete(rest, "tests")
	payload, err := json.Marshal(rest)
	if err != nil {
		return err
	}
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	q := store.Open(tx)
	// Again: the step may have ended while the body was read.
	run, err := reportingStep(ctx, q, nonce)
	if err != nil {
		return err
	}
	row := store.PutStepReportParams{RequestID: run.RequestID, StepRunID: run.ID, Sha: run.Sha, StoredAt: s.now(), Tests: int32(len(tests)),
		Payload: payload, Bytes: int64(len(payload))}
	for _, t := range tests {
		row.Bytes += testBytes(t)
		row.DurationMs += t.DurationMs
		switch t.Status {
		case apigen.StepReportTestStatusFailed, apigen.StepReportTestStatusError:
			row.Failed++
		case apigen.StepReportTestStatusSkipped:
			row.Skipped++
		}
	}
	if r.Coverage != nil && len(r.Coverage.Files) > 0 {
		row.Lines, row.Covered = new(int64), new(int64)
		for _, f := range r.Coverage.Files {
			*row.Lines += f.Lines
			*row.Covered += f.Covered
		}
	}
	if r.Sizes != nil {
		raw := r.Sizes.Totals.RawBytes
		row.SizeBytes = &raw
		if r.Sizes.Totals.CompressedBytes != nil {
			comp := *r.Sizes.Totals.CompressedBytes
			row.SizeCompressedBytes = &comp
		}
		summary, err := reports.MarshalCompactSizeSummary(r.Sizes, tool.Redact)
		if err != nil {
			return err
		}
		row.SizeSummary = summary
	}
	if n, err := q.PutStepReport(ctx, row); err != nil {
		return err
	} else if n == 0 {
		return ErrNoReportStep
	}
	if err := q.DeleteStepReportTests(ctx, run.RequestID); err != nil {
		return err
	}
	for from := 0; from < len(tests); {
		batch, size := store.AddStepReportTestsParams{RequestID: run.RequestID}, int64(0)
		for ; from < len(tests) && len(batch.Names) < reportBatch && size < reportBatchBytes; from++ {
			t := tests[from]
			size += testBytes(t)
			batch.Positions, batch.Durations = append(batch.Positions, int32(from)), append(batch.Durations, t.DurationMs)
			batch.Suites, batch.Names, batch.Files = append(batch.Suites, t.Suite), append(batch.Names, t.Name), append(batch.Files, t.File)
			batch.Statuses, batch.Messages = append(batch.Statuses, t.Status.String()), append(batch.Messages, t.Message)
			batch.Stacks, batch.Outputs = append(batch.Stacks, t.Stack), append(batch.Outputs, t.Output)
		}
		if err := q.AddStepReportTests(ctx, batch); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func testBytes(t apigen.StepReportTest) int64 {
	return int64(len(t.Suite) + len(t.Name) + len(t.File) + len(t.Message) + len(t.Stack) + len(t.Output))
}

// reportEnv tells the report step, and no other, where its report goes.
func (s *Service) reportEnv(_ context.Context, _ store.ReleaseRequest, run store.ReleaseStepRun, _ dsl.PlanStep) (map[string]string, error) {
	if address := s.Platform.ReportURL(); address != "" && isReport(run) {
		return map[string]string{reports.EnvUpload: address}, nil
	}
	return nil, nil
}

// reportDetail is the detail of the report step that exited 0: the summary
// it printed in own, its own log lines read before its lease ended, and
// whether this step run stored its full report. A step that printed no
// summary failed: it did not collect what it says.
func (s *Service) reportDetail(ctx context.Context, run store.ReleaseStepRun, own string) (detail string, failed string, err error) {
	summary, ok := reports.Parse(own)
	if !ok {
		return "", "it printed no report summary (a " + reports.SummaryPrefix + "line)", nil
	}
	stored, err := s.reportStored(ctx, run, reports.ParseUpload(own))
	return summary.Text() + "; " + stored, "", err
}

// reportStored says whether run stored its full report, or why not: what
// the step said of its upload.
func (s *Service) reportStored(ctx context.Context, run store.ReleaseStepRun, said string) (string, error) {
	tests, err := s.queries().GetStoredReport(ctx, store.GetStoredReportParams{RequestID: run.RequestID, StepRunID: run.ID})
	switch {
	case err == nil:
		return fmt.Sprintf("report stored: %d tests", tests), nil
	case !errors.Is(err, pgx.ErrNoRows):
		return "", err
	case said == "":
		return "no report stored: this step's tools image uploads none", nil
	case said == reports.Uploaded:
		return "no report stored, though the step uploaded one", nil
	}
	return "no report stored: " + said, nil
}

// What is kept of the full reports: of an ended request for reportAge, and
// of all requests reportBytes together, counted uncompressed: at
// least 128 of the largest. Unlike them release_step_log is not pruned.
const (
	reportAge   = 14 * 24 * time.Hour
	reportBytes = 2 << 30
	// At most reportPrune reports are pruned in a pass, each some thousand
	// rows; every reportEvery, and in the next pass while more are owed.
	reportPrune = 10
	reportEvery = 10 * time.Minute
	// reportLimit bounds the pass's work on the reports.
	reportLimit = 10 * time.Second
)

// keepReports keeps the numbers of each repository's last green build and
// newest release (release_report_totals), then prunes the reports past their
// limits. A failure is logged only: a later pass does it.
func (s *Service) keepReports(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, reportLimit)
	defer cancel()
	if _, err := s.queries().KeepReportTotals(limited); err != nil {
		s.log().Warn("the numbers of the newest reports were not kept; a later pass tries again", "error", err)
		return nil
	}
	s.mu.Lock()
	due := s.now().Sub(s.reportsPruned) >= reportEvery
	if due {
		s.reportsPruned = s.now()
	}
	s.mu.Unlock()
	if !due {
		return nil
	}
	n, err := s.queries().PruneStepReports(limited, store.PruneStepReportsParams{At: s.now(), OpenStates: requests.ListedOpenStates,
		Before: s.now().Add(-reportAge), MaxBytes: reportBytes, Batch: reportPrune})
	if err != nil {
		s.log().Warn("the stored reports were not pruned; a later pass tries again", "error", err)
	}
	if n == reportPrune {
		s.mu.Lock()
		s.reportsPruned = time.Time{}
		s.mu.Unlock()
	}
	return nil
}

// keepPasses keeps which tests passed at run's commit, for the rule that a
// flaky test passed before it failed (qits-4741). A list that does not read
// is lost, never the step's verdict.
func (s *Service) keepPasses(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string) error {
	names, err := reports.ParsePassed(tool.BoundLines(log, text(run.Nonce)))
	if err != nil {
		s.log().Warn("the tests that passed could not be read", "step run", run.ID, "error", err)
		return nil
	}
	if len(names) == 0 {
		return nil
	}
	return s.queries().AddTestPasses(ctx, store.AddTestPassesParams{RepoID: r.RepoID, Sha: run.Sha, At: s.now(), Names: names})
}
