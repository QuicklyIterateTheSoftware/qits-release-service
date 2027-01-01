package api

import (
	"context"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// The reads of a request's full test report (qits-5225).

func (a API) getReleaseRequestTestReport(ctx context.Context, call apigen.GetReleaseRequestTestReportCall) (none apigen.GetReleaseRequestTestReportAnswer, _ error) {
	v, err := a.Requests.TestReport(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestTestReport200(v), nil
}

func (a API) listReleaseRequestTests(ctx context.Context, call apigen.ListReleaseRequestTestsCall) (none apigen.ListReleaseRequestTestsAnswer, _ error) {
	status, err := call.Status()
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "status is failed, skipped or passed."}
	}
	statuses := []string{}
	if !status.IsZero() {
		statuses = append(statuses, status.String())
	}
	// As the report counts them.
	if status == apigen.ListReleaseRequestTestsStatusFailed {
		statuses = append(statuses, apigen.StepReportTestStatusError.String())
	}
	v, err := a.Requests.Tests(ctx, call.RepoID(), call.RequestID(), statuses, call.Text())
	if err != nil {
		return none, err
	}
	return apigen.ListReleaseRequestTests200(v), nil
}

func (a API) getReleaseRequestTest(ctx context.Context, call apigen.GetReleaseRequestTestCall) (none apigen.GetReleaseRequestTestAnswer, _ error) {
	position, err := call.Position()
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "position is the number of a test in the report's list."}
	}
	stepRun, err := call.StepRunID()
	if err != nil {
		return none, &requests.Problem{Status: http.StatusBadRequest, Message: "stepRunId is required: the stepRunId of the report the position is of."}
	}
	v, err := a.Requests.Test(ctx, call.RepoID(), call.RequestID(), stepRun, position)
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestTest200(v), nil
}

func (a API) getReleaseRequestTestReportDetails(ctx context.Context, call apigen.GetReleaseRequestTestReportDetailsCall) (none apigen.GetReleaseRequestTestReportDetailsAnswer, _ error) {
	v, err := a.Requests.TestReportDetails(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestTestReportDetails200(v), nil
}

func (a API) getReleaseRequestChangedCoverage(ctx context.Context, call apigen.GetReleaseRequestChangedCoverageCall) (none apigen.GetReleaseRequestChangedCoverageAnswer, _ error) {
	v, err := a.Requests.ChangedCoverage(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestChangedCoverage200(v), nil
}

func (a API) getReleaseRequestSizeReport(ctx context.Context, call apigen.GetReleaseRequestSizeReportCall) (none apigen.GetReleaseRequestSizeReportAnswer, _ error) {
	v, err := a.Requests.SizeReport(ctx, call.RepoID(), call.RequestID())
	if err != nil {
		return none, err
	}
	return apigen.GetReleaseRequestSizeReport200(v), nil
}
