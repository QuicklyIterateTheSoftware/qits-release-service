package checkout

import (
	"context"
	"qits.wohlben.eu/qits-release-service/internal/tool"

	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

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
