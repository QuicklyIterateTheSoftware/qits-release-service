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

// UnsentReports is the stand-in: it sends nothing. In the shadow run (a
// non-empty event prefix) nothing may reach a service that acts on it;
// outside it, no service takes reports from qits-release yet.
type UnsentReports struct{ EventPrefix string }

// Send records why nothing was sent.
func (u UnsentReports) Send(context.Context, string, string, reports.Summary) (string, error) {
	if u.EventPrefix != "" {
		return "not sent: shadow run", nil
	}
	return "not sent: no service takes reports from qits-release yet", nil
}

// sendReports reads the summary the step printed (its log, read before
// its lease ended) and hands it to Reports.
// A step that printed none failed: it did not collect what it says.
func (s *Service) sendReports(ctx context.Context, run store.ReleaseStepRun, log string, logErr error) (detail string, failed string, err error) {
	if logErr != nil {
		return "", "its log cannot be read, so what it collected is unknown: " + logErr.Error(), nil
	}
	summary, ok := reports.Parse(tool.BoundLines(log, text(run.Nonce)))
	if !ok {
		return "", "it printed no report summary (a " + reports.SummaryPrefix + "line)", nil
	}
	sender := s.Reports
	if sender == nil {
		sender = UnsentReports{EventPrefix: "shadow."}
	}
	note, err := sender.Send(ctx, run.RequestID, run.Sha, summary)
	if err != nil {
		note = "not sent: " + err.Error()
	}
	return summary.Text() + "; " + note, "", nil
}
