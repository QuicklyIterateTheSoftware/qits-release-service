package checkout

import (
	"context"
	"encoding/json"

	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// ReportParity is the kind of the pact parity check's report in
// release_request_report (qits-3721).
const ReportParity = parity.ReportKind

// keepParityReport stores the report the pact parity check printed in
// log, the step's whole log, at the step's fold commit. A step that
// printed none (it declares no mirror, it could not read the fold, or the
// release tools predate the report) stores nothing; a report that cannot
// be stored is logged and lost. Neither changes the step's verdict.
func (s *Service) keepParityReport(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, log string) {
	if log == "" {
		return
	}
	report, ok := parity.ParseReport(tool.BoundLines(log, text(run.Nonce)))
	if !ok {
		return
	}
	payload, err := json.Marshal(report)
	if err == nil {
		err = s.queries().PutReport(ctx, store.PutReportParams{RequestID: run.RequestID, Sha: run.Sha, Kind: ReportParity,
			RepoID: r.RepoID, Payload: payload, CreatedAt: s.now()})
	}
	if err != nil {
		s.log().Warn("a parity report was not stored", "request", r.QualifiedID, "step run", run.ID, "error", err)
	}
}
