package checkout

import (
	"context"
	"fmt"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/reports"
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

// Reports sends a fold's report summary on to who acts on it: the sending
// half of `submit reports`, which runs here and not in the step, because
// the step has no token. note is what the step's detail says of it.
type Reports interface {
	Send(ctx context.Context, requestID, sha string, s reports.Summary) (note string, err error)
}

// UnsentReports is the stand-in: it sends nothing, because no service takes
// reports from qits-release yet.
type UnsentReports struct{}

// Send records why nothing was sent.
func (UnsentReports) Send(context.Context, string, string, reports.Summary) (string, error) {
	return "not sent: no service takes reports from qits-release yet", nil
}

// sendReports reads the summary the step printed (its log, read before
// its lease ended) and hands it to Reports.
// A step that printed none failed: it did not collect what it says. A
// step whose log could not be read is not asked (qits-3937).
func (s *Service) sendReports(ctx context.Context, run store.ReleaseStepRun, log string) (detail string, failed string, err error) {
	summary, ok := reports.Parse(tool.BoundLines(log, text(run.Nonce)))
	if !ok {
		return "", "it printed no report summary (a " + reports.SummaryPrefix + "line)", nil
	}
	sender := s.Reports
	if sender == nil {
		sender = UnsentReports{}
	}
	note, err := sender.Send(ctx, run.RequestID, run.Sha, summary)
	if err != nil {
		note = "not sent: " + err.Error()
	}
	return summary.Text() + "; " + note, "", nil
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
