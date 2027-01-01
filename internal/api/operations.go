package api

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/calls"
)

// The operations of docs/openapi.yml, each with the refusals it may answer.

// GetBranchDeliveries answers GET /release/api/branch-deliveries.
func (a API) GetBranchDeliveries(ctx context.Context, call apigen.GetBranchDeliveriesCall) (apigen.GetBranchDeliveriesAnswer, error) {
	return calls.Refusals[apigen.GetBranchDeliveriesAnswer]{400: apigen.GetBranchDeliveries400, 404: apigen.GetBranchDeliveries404, 409: apigen.GetBranchDeliveries409, 503: apigen.GetBranchDeliveries503}.In(ctx, a.Log)(a.getBranchDeliveries(ctx, call))
}

// GetBranchFamily answers GET /release/api/branch-deliveries/family.
func (a API) GetBranchFamily(ctx context.Context, call apigen.GetBranchFamilyCall) (apigen.GetBranchFamilyAnswer, error) {
	return calls.Refusals[apigen.GetBranchFamilyAnswer]{400: apigen.GetBranchFamily400}.In(ctx, a.Log)(a.getBranchFamily(ctx, call))
}

// ListReleaseNodes answers GET /release/api/nodes.
func (a API) ListReleaseNodes(ctx context.Context, call apigen.ListReleaseNodesCall) (apigen.ListReleaseNodesAnswer, error) {
	return calls.Refusals[apigen.ListReleaseNodesAnswer]{503: apigen.ListReleaseNodes503}.In(ctx, a.Log)(a.listReleaseNodes(ctx, call))
}

// ListRepositoryBuildMemory answers GET /release/api/build-memory.
func (a API) ListRepositoryBuildMemory(ctx context.Context, call apigen.ListRepositoryBuildMemoryCall) (apigen.ListRepositoryBuildMemoryAnswer, error) {
	return calls.Refusals[apigen.ListRepositoryBuildMemoryAnswer]{503: apigen.ListRepositoryBuildMemory503}.In(ctx, a.Log)(a.listRepositoryBuildMemory(ctx, call))
}

// GetReleasePreparers answers GET /release/api/preparers.
func (a API) GetReleasePreparers(ctx context.Context, call apigen.GetReleasePreparersCall) (apigen.GetReleasePreparersAnswer, error) {
	return calls.Refusals[apigen.GetReleasePreparersAnswer]{503: apigen.GetReleasePreparers503}.In(ctx, a.Log)(a.getReleasePreparers(ctx, call))
}

// ListImageBuilders answers GET /release/api/image-builders.
func (a API) ListImageBuilders(ctx context.Context, call apigen.ListImageBuildersCall) (apigen.ListImageBuildersAnswer, error) {
	return calls.Refusals[apigen.ListImageBuildersAnswer]{}.In(ctx, a.Log)(a.listImageBuilders(ctx, call))
}

// PutImageBuilder answers PUT /release/api/image-builders/{node}.
func (a API) PutImageBuilder(ctx context.Context, call apigen.PutImageBuilderCall) (apigen.PutImageBuilderAnswer, error) {
	return calls.Refusals[apigen.PutImageBuilderAnswer]{400: apigen.PutImageBuilder400, 403: apigen.PutImageBuilder403, 404: apigen.PutImageBuilder404, 413: apigen.PutImageBuilder413, 503: apigen.PutImageBuilder503}.In(ctx, a.Log)(a.putImageBuilder(ctx, call))
}

// DeleteImageBuilder answers DELETE /release/api/image-builders/{node}.
func (a API) DeleteImageBuilder(ctx context.Context, call apigen.DeleteImageBuilderCall) (apigen.DeleteImageBuilderAnswer, error) {
	return calls.Refusals[apigen.DeleteImageBuilderAnswer]{403: apigen.DeleteImageBuilder403}.In(ctx, a.Log)(a.deleteImageBuilder(ctx, call))
}

// ListPlacementNodes answers GET /release/api/placement-nodes.
func (a API) ListPlacementNodes(ctx context.Context, call apigen.ListPlacementNodesCall) (apigen.ListPlacementNodesAnswer, error) {
	return calls.Refusals[apigen.ListPlacementNodesAnswer]{}.In(ctx, a.Log)(a.listPlacementNodes(ctx, call))
}

// PutPlacementNodes answers PUT /release/api/placement-nodes.
func (a API) PutPlacementNodes(ctx context.Context, call apigen.PutPlacementNodesCall) (apigen.PutPlacementNodesAnswer, error) {
	return calls.Refusals[apigen.PutPlacementNodesAnswer]{400: apigen.PutPlacementNodes400, 403: apigen.PutPlacementNodes403, 413: apigen.PutPlacementNodes413, 503: apigen.PutPlacementNodes503}.In(ctx, a.Log)(a.putPlacementNodes(ctx, call))
}

// ListProjectReleaseSteps answers GET /release/api/projects/{projectId}/steps.
func (a API) ListProjectReleaseSteps(ctx context.Context, call apigen.ListProjectReleaseStepsCall) (apigen.ListProjectReleaseStepsAnswer, error) {
	return calls.Refusals[apigen.ListProjectReleaseStepsAnswer]{400: apigen.ListProjectReleaseSteps400, 404: apigen.ListProjectReleaseSteps404, 409: apigen.ListProjectReleaseSteps409, 503: apigen.ListProjectReleaseSteps503}.In(ctx, a.Log)(a.listProjectReleaseSteps(ctx, call))
}

// GetProjectReleaseStep answers GET /release/api/projects/{projectId}/steps/{stepRunId}.
func (a API) GetProjectReleaseStep(ctx context.Context, call apigen.GetProjectReleaseStepCall) (apigen.GetProjectReleaseStepAnswer, error) {
	return calls.Refusals[apigen.GetProjectReleaseStepAnswer]{404: apigen.GetProjectReleaseStep404, 409: apigen.GetProjectReleaseStep409, 503: apigen.GetProjectReleaseStep503}.In(ctx, a.Log)(a.getProjectReleaseStep(ctx, call))
}

// ListReleaseRequests answers GET /release/api/release-requests.
func (a API) ListReleaseRequests(ctx context.Context, call apigen.ListReleaseRequestsCall) (apigen.ListReleaseRequestsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestsAnswer]{400: apigen.ListReleaseRequests400, 404: apigen.ListReleaseRequests404, 409: apigen.ListReleaseRequests409, 503: apigen.ListReleaseRequests503}.In(ctx, a.Log)(a.listReleaseRequests(ctx, call))
}

// ListPlacesOfReleaseRequests answers GET /release/api/release-requests/places.
func (a API) ListPlacesOfReleaseRequests(ctx context.Context, call apigen.ListPlacesOfReleaseRequestsCall) (apigen.ListPlacesOfReleaseRequestsAnswer, error) {
	return calls.Refusals[apigen.ListPlacesOfReleaseRequestsAnswer]{400: apigen.ListPlacesOfReleaseRequests400, 404: apigen.ListPlacesOfReleaseRequests404, 409: apigen.ListPlacesOfReleaseRequests409, 503: apigen.ListPlacesOfReleaseRequests503}.In(ctx, a.Log)(a.listPlacesOfReleaseRequests(ctx, call))
}

// GetReleaseRequestByRef answers GET /release/api/release-requests/{ref}.
func (a API) GetReleaseRequestByRef(ctx context.Context, call apigen.GetReleaseRequestByRefCall) (apigen.GetReleaseRequestByRefAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestByRefAnswer]{404: apigen.GetReleaseRequestByRef404, 409: apigen.GetReleaseRequestByRef409}.In(ctx, a.Log)(a.getReleaseRequestByRef(ctx, call))
}

// ListFlakyTests answers GET /release/api/flaky-tests.
func (a API) ListFlakyTests(ctx context.Context, call apigen.ListFlakyTestsCall) (apigen.ListFlakyTestsAnswer, error) {
	return calls.Refusals[apigen.ListFlakyTestsAnswer]{400: apigen.ListFlakyTests400, 404: apigen.ListFlakyTests404, 409: apigen.ListFlakyTests409, 503: apigen.ListFlakyTests503}.In(ctx, a.Log)(a.listFlakyTests(ctx, call))
}

// ListReleaseSteps answers GET /release/api/steps.
func (a API) ListReleaseSteps(ctx context.Context, call apigen.ListReleaseStepsCall) (apigen.ListReleaseStepsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseStepsAnswer]{400: apigen.ListReleaseSteps400, 404: apigen.ListReleaseSteps404, 409: apigen.ListReleaseSteps409, 503: apigen.ListReleaseSteps503}.In(ctx, a.Log)(a.listReleaseSteps(ctx, call))
}

// GetReleaseStep answers GET /release/api/steps/{stepRunId}.
func (a API) GetReleaseStep(ctx context.Context, call apigen.GetReleaseStepCall) (apigen.GetReleaseStepAnswer, error) {
	return calls.Refusals[apigen.GetReleaseStepAnswer]{404: apigen.GetReleaseStep404}.In(ctx, a.Log)(a.getReleaseStep(ctx, call))
}

// ListProjectReleaseRequests answers GET /release/api/projects/{projectId}/release-requests.
func (a API) ListProjectReleaseRequests(ctx context.Context, call apigen.ListProjectReleaseRequestsCall) (apigen.ListProjectReleaseRequestsAnswer, error) {
	return calls.Refusals[apigen.ListProjectReleaseRequestsAnswer]{400: apigen.ListProjectReleaseRequests400, 404: apigen.ListProjectReleaseRequests404, 409: apigen.ListProjectReleaseRequests409, 503: apigen.ListProjectReleaseRequests503}.In(ctx, a.Log)(a.listProjectReleaseRequests(ctx, call))
}

// ListReleaseRequestPlaces answers GET /release/api/projects/{projectId}/release-requests/places.
func (a API) ListReleaseRequestPlaces(ctx context.Context, call apigen.ListReleaseRequestPlacesCall) (apigen.ListReleaseRequestPlacesAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestPlacesAnswer]{400: apigen.ListReleaseRequestPlaces400, 404: apigen.ListReleaseRequestPlaces404, 409: apigen.ListReleaseRequestPlaces409, 503: apigen.ListReleaseRequestPlaces503}.In(ctx, a.Log)(a.listReleaseRequestPlaces(ctx, call))
}

// ListProjectLastReleases answers GET /release/api/projects/{projectId}/last-releases.
func (a API) ListProjectLastReleases(ctx context.Context, call apigen.ListProjectLastReleasesCall) (apigen.ListProjectLastReleasesAnswer, error) {
	return calls.Refusals[apigen.ListProjectLastReleasesAnswer]{404: apigen.ListProjectLastReleases404, 409: apigen.ListProjectLastReleases409, 503: apigen.ListProjectLastReleases503}.In(ctx, a.Log)(a.listProjectLastReleases(ctx, call))
}

// ListProjectFlakyTests answers GET /release/api/projects/{projectId}/flaky-tests.
func (a API) ListProjectFlakyTests(ctx context.Context, call apigen.ListProjectFlakyTestsCall) (apigen.ListProjectFlakyTestsAnswer, error) {
	return calls.Refusals[apigen.ListProjectFlakyTestsAnswer]{404: apigen.ListProjectFlakyTests404, 409: apigen.ListProjectFlakyTests409, 503: apigen.ListProjectFlakyTests503}.In(ctx, a.Log)(a.listProjectFlakyTests(ctx, call))
}

// GetProjectParity answers GET /release/api/projects/{projectId}/parity.
func (a API) GetProjectParity(ctx context.Context, call apigen.GetProjectParityCall) (apigen.GetProjectParityAnswer, error) {
	return calls.Refusals[apigen.GetProjectParityAnswer]{400: apigen.GetProjectParity400, 404: apigen.GetProjectParity404, 409: apigen.GetProjectParity409, 503: apigen.GetProjectParity503}.In(ctx, a.Log)(a.getProjectParity(ctx, call))
}

// FileParityTicket answers POST /release/api/projects/{projectId}/parity/tickets.
func (a API) FileParityTicket(ctx context.Context, call apigen.FileParityTicketCall) (apigen.FileParityTicketAnswer, error) {
	return calls.Refusals[apigen.FileParityTicketAnswer]{400: apigen.FileParityTicket400, 403: apigen.FileParityTicket403, 404: apigen.FileParityTicket404, 409: apigen.FileParityTicket409, 502: apigen.FileParityTicket502, 503: apigen.FileParityTicket503}.In(ctx, a.Log)(a.fileParityTicket(ctx, call))
}

// IgnoreParityEntry answers POST /release/api/projects/{projectId}/parity/ignores.
func (a API) IgnoreParityEntry(ctx context.Context, call apigen.IgnoreParityEntryCall) (apigen.IgnoreParityEntryAnswer, error) {
	return calls.Refusals[apigen.IgnoreParityEntryAnswer]{400: apigen.IgnoreParityEntry400, 403: apigen.IgnoreParityEntry403, 404: apigen.IgnoreParityEntry404, 409: apigen.IgnoreParityEntry409, 502: apigen.IgnoreParityEntry502, 503: apigen.IgnoreParityEntry503}.In(ctx, a.Log)(a.ignoreParityEntry(ctx, call))
}

// GetProjectReleaseRequest answers GET /release/api/projects/{projectId}/release-requests/{ref}.
func (a API) GetProjectReleaseRequest(ctx context.Context, call apigen.GetProjectReleaseRequestCall) (apigen.GetProjectReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.GetProjectReleaseRequestAnswer]{404: apigen.GetProjectReleaseRequest404, 409: apigen.GetProjectReleaseRequest409, 503: apigen.GetProjectReleaseRequest503}.In(ctx, a.Log)(a.getProjectReleaseRequest(ctx, call))
}

// ListRepositoryReleaseRequests answers GET /release/api/repositories/{repoId}/release-requests.
func (a API) ListRepositoryReleaseRequests(ctx context.Context, call apigen.ListRepositoryReleaseRequestsCall) (apigen.ListRepositoryReleaseRequestsAnswer, error) {
	return calls.Refusals[apigen.ListRepositoryReleaseRequestsAnswer]{400: apigen.ListRepositoryReleaseRequests400, 404: apigen.ListRepositoryReleaseRequests404, 409: apigen.ListRepositoryReleaseRequests409, 503: apigen.ListRepositoryReleaseRequests503}.In(ctx, a.Log)(a.listRepositoryReleaseRequests(ctx, call))
}

// CreateReleaseRequest answers POST /release/api/repositories/{repoId}/release-requests.
func (a API) CreateReleaseRequest(ctx context.Context, call apigen.CreateReleaseRequestCall) (apigen.CreateReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.CreateReleaseRequestAnswer]{400: apigen.CreateReleaseRequest400, 403: apigen.CreateReleaseRequest403, 404: apigen.CreateReleaseRequest404, 409: apigen.CreateReleaseRequest409, 503: apigen.CreateReleaseRequest503}.In(ctx, a.Log)(a.createReleaseRequest(ctx, call))
}

// GetReleaseRequest answers GET /release/api/repositories/{repoId}/release-requests/{requestId}.
func (a API) GetReleaseRequest(ctx context.Context, call apigen.GetReleaseRequestCall) (apigen.GetReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestAnswer]{400: apigen.GetReleaseRequest400, 404: apigen.GetReleaseRequest404, 409: apigen.GetReleaseRequest409, 503: apigen.GetReleaseRequest503}.In(ctx, a.Log)(a.getReleaseRequest(ctx, call))
}

// GetReleaseRequestApprovalEligibility answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/approval-eligibility.
func (a API) GetReleaseRequestApprovalEligibility(ctx context.Context, call apigen.GetReleaseRequestApprovalEligibilityCall) (apigen.GetReleaseRequestApprovalEligibilityAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestApprovalEligibilityAnswer]{400: apigen.GetReleaseRequestApprovalEligibility400, 404: apigen.GetReleaseRequestApprovalEligibility404, 409: apigen.GetReleaseRequestApprovalEligibility409, 503: apigen.GetReleaseRequestApprovalEligibility503}.In(ctx, a.Log)(a.getReleaseRequestApprovalEligibility(ctx, call))
}

// ListReleaseRequestApprovals answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/approvals.
func (a API) ListReleaseRequestApprovals(ctx context.Context, call apigen.ListReleaseRequestApprovalsCall) (apigen.ListReleaseRequestApprovalsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestApprovalsAnswer]{400: apigen.ListReleaseRequestApprovals400, 404: apigen.ListReleaseRequestApprovals404, 409: apigen.ListReleaseRequestApprovals409, 503: apigen.ListReleaseRequestApprovals503}.In(ctx, a.Log)(a.listReleaseRequestApprovals(ctx, call))
}

// ApproveReleaseRequest answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/approve.
func (a API) ApproveReleaseRequest(ctx context.Context, call apigen.ApproveReleaseRequestCall) (apigen.ApproveReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.ApproveReleaseRequestAnswer]{400: apigen.ApproveReleaseRequest400, 403: apigen.ApproveReleaseRequest403, 404: apigen.ApproveReleaseRequest404, 409: apigen.ApproveReleaseRequest409, 503: apigen.ApproveReleaseRequest503}.In(ctx, a.Log)(a.approveReleaseRequest(ctx, call))
}

// RevokeReleaseRequestApproval answers DELETE /release/api/repositories/{repoId}/release-requests/{requestId}/approve.
func (a API) RevokeReleaseRequestApproval(ctx context.Context, call apigen.RevokeReleaseRequestApprovalCall) (apigen.RevokeReleaseRequestApprovalAnswer, error) {
	return calls.Refusals[apigen.RevokeReleaseRequestApprovalAnswer]{400: apigen.RevokeReleaseRequestApproval400, 403: apigen.RevokeReleaseRequestApproval403, 404: apigen.RevokeReleaseRequestApproval404, 409: apigen.RevokeReleaseRequestApproval409, 503: apigen.RevokeReleaseRequestApproval503}.In(ctx, a.Log)(a.revokeReleaseRequestApproval(ctx, call))
}

// GetReleaseRequestArtifacts answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/artifacts.
func (a API) GetReleaseRequestArtifacts(ctx context.Context, call apigen.GetReleaseRequestArtifactsCall) (apigen.GetReleaseRequestArtifactsAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestArtifactsAnswer]{400: apigen.GetReleaseRequestArtifacts400, 404: apigen.GetReleaseRequestArtifacts404, 409: apigen.GetReleaseRequestArtifacts409, 503: apigen.GetReleaseRequestArtifacts503}.In(ctx, a.Log)(a.getReleaseRequestArtifacts(ctx, call))
}

// GetReleaseRequestReports answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/reports.
func (a API) GetReleaseRequestReports(ctx context.Context, call apigen.GetReleaseRequestReportsCall) (apigen.GetReleaseRequestReportsAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestReportsAnswer]{400: apigen.GetReleaseRequestReports400, 404: apigen.GetReleaseRequestReports404, 409: apigen.GetReleaseRequestReports409, 503: apigen.GetReleaseRequestReports503}.In(ctx, a.Log)(a.getReleaseRequestReports(ctx, call))
}

// GetReleaseRequestTestReport answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/test-report.
func (a API) GetReleaseRequestTestReport(ctx context.Context, call apigen.GetReleaseRequestTestReportCall) (apigen.GetReleaseRequestTestReportAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestTestReportAnswer]{400: apigen.GetReleaseRequestTestReport400, 404: apigen.GetReleaseRequestTestReport404, 409: apigen.GetReleaseRequestTestReport409, 503: apigen.GetReleaseRequestTestReport503}.In(ctx, a.Log)(a.getReleaseRequestTestReport(ctx, call))
}

// ListReleaseRequestTests answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/test-report/tests.
func (a API) ListReleaseRequestTests(ctx context.Context, call apigen.ListReleaseRequestTestsCall) (apigen.ListReleaseRequestTestsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestTestsAnswer]{400: apigen.ListReleaseRequestTests400, 404: apigen.ListReleaseRequestTests404, 409: apigen.ListReleaseRequestTests409, 503: apigen.ListReleaseRequestTests503}.In(ctx, a.Log)(a.listReleaseRequestTests(ctx, call))
}

// GetReleaseRequestTest answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/test-report/tests/{position}.
func (a API) GetReleaseRequestTest(ctx context.Context, call apigen.GetReleaseRequestTestCall) (apigen.GetReleaseRequestTestAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestTestAnswer]{400: apigen.GetReleaseRequestTest400, 404: apigen.GetReleaseRequestTest404, 409: apigen.GetReleaseRequestTest409, 410: apigen.GetReleaseRequestTest410, 503: apigen.GetReleaseRequestTest503}.In(ctx, a.Log)(a.getReleaseRequestTest(ctx, call))
}

// GetReleaseRequestTestReportDetails answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/test-report/details.
func (a API) GetReleaseRequestTestReportDetails(ctx context.Context, call apigen.GetReleaseRequestTestReportDetailsCall) (apigen.GetReleaseRequestTestReportDetailsAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestTestReportDetailsAnswer]{400: apigen.GetReleaseRequestTestReportDetails400, 404: apigen.GetReleaseRequestTestReportDetails404, 409: apigen.GetReleaseRequestTestReportDetails409, 503: apigen.GetReleaseRequestTestReportDetails503}.In(ctx, a.Log)(a.getReleaseRequestTestReportDetails(ctx, call))
}

// GetReleaseRequestChangedCoverage answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/test-report/changed-coverage.
func (a API) GetReleaseRequestChangedCoverage(ctx context.Context, call apigen.GetReleaseRequestChangedCoverageCall) (apigen.GetReleaseRequestChangedCoverageAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestChangedCoverageAnswer]{400: apigen.GetReleaseRequestChangedCoverage400, 404: apigen.GetReleaseRequestChangedCoverage404, 409: apigen.GetReleaseRequestChangedCoverage409, 503: apigen.GetReleaseRequestChangedCoverage503}.In(ctx, a.Log)(a.getReleaseRequestChangedCoverage(ctx, call))
}

// GetReleaseRequestSizeReport answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/size-report.
func (a API) GetReleaseRequestSizeReport(ctx context.Context, call apigen.GetReleaseRequestSizeReportCall) (apigen.GetReleaseRequestSizeReportAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestSizeReportAnswer]{400: apigen.GetReleaseRequestSizeReport400, 404: apigen.GetReleaseRequestSizeReport404, 409: apigen.GetReleaseRequestSizeReport409, 503: apigen.GetReleaseRequestSizeReport503}.In(ctx, a.Log)(a.getReleaseRequestSizeReport(ctx, call))
}

// ListReleaseRequestAutomations answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/automations.
func (a API) ListReleaseRequestAutomations(ctx context.Context, call apigen.ListReleaseRequestAutomationsCall) (apigen.ListReleaseRequestAutomationsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestAutomationsAnswer]{400: apigen.ListReleaseRequestAutomations400, 404: apigen.ListReleaseRequestAutomations404, 409: apigen.ListReleaseRequestAutomations409, 503: apigen.ListReleaseRequestAutomations503}.In(ctx, a.Log)(a.listReleaseRequestAutomations(ctx, call))
}

// WaiveReleaseRequestAutomations answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/automations/waivers.
func (a API) WaiveReleaseRequestAutomations(ctx context.Context, call apigen.WaiveReleaseRequestAutomationsCall) (apigen.WaiveReleaseRequestAutomationsAnswer, error) {
	return calls.Refusals[apigen.WaiveReleaseRequestAutomationsAnswer]{400: apigen.WaiveReleaseRequestAutomations400, 403: apigen.WaiveReleaseRequestAutomations403, 404: apigen.WaiveReleaseRequestAutomations404, 409: apigen.WaiveReleaseRequestAutomations409, 503: apigen.WaiveReleaseRequestAutomations503}.In(ctx, a.Log)(a.waiveReleaseRequestAutomations(ctx, call))
}

// RerunReleaseRequestAutomation answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/automations/{kind}/runs.
func (a API) RerunReleaseRequestAutomation(ctx context.Context, call apigen.RerunReleaseRequestAutomationCall) (apigen.RerunReleaseRequestAutomationAnswer, error) {
	return calls.Refusals[apigen.RerunReleaseRequestAutomationAnswer]{400: apigen.RerunReleaseRequestAutomation400, 403: apigen.RerunReleaseRequestAutomation403, 404: apigen.RerunReleaseRequestAutomation404, 409: apigen.RerunReleaseRequestAutomation409, 503: apigen.RerunReleaseRequestAutomation503}.In(ctx, a.Log)(a.rerunReleaseRequestAutomation(ctx, call))
}

// ListReleaseRequestChanges answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/changes.
func (a API) ListReleaseRequestChanges(ctx context.Context, call apigen.ListReleaseRequestChangesCall) (apigen.ListReleaseRequestChangesAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestChangesAnswer]{400: apigen.ListReleaseRequestChanges400, 404: apigen.ListReleaseRequestChanges404, 409: apigen.ListReleaseRequestChanges409, 503: apigen.ListReleaseRequestChanges503}.In(ctx, a.Log)(a.listReleaseRequestChanges(ctx, call))
}

// GetReleaseRequestChangeDiff answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/changes/diff.
func (a API) GetReleaseRequestChangeDiff(ctx context.Context, call apigen.GetReleaseRequestChangeDiffCall) (apigen.GetReleaseRequestChangeDiffAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestChangeDiffAnswer]{400: apigen.GetReleaseRequestChangeDiff400, 404: apigen.GetReleaseRequestChangeDiff404, 409: apigen.GetReleaseRequestChangeDiff409, 503: apigen.GetReleaseRequestChangeDiff503}.In(ctx, a.Log)(a.getReleaseRequestChangeDiff(ctx, call))
}

// GetReleaseRequestContractChanges answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/changes/contracts.
func (a API) GetReleaseRequestContractChanges(ctx context.Context, call apigen.GetReleaseRequestContractChangesCall) (apigen.GetReleaseRequestContractChangesAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestContractChangesAnswer]{400: apigen.GetReleaseRequestContractChanges400, 404: apigen.GetReleaseRequestContractChanges404, 409: apigen.GetReleaseRequestContractChanges409, 503: apigen.GetReleaseRequestContractChanges503}.In(ctx, a.Log)(a.getReleaseRequestContractChanges(ctx, call))
}

// GetReleaseRequestSubmoduleChanges answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/changes/submodule.
func (a API) GetReleaseRequestSubmoduleChanges(ctx context.Context, call apigen.GetReleaseRequestSubmoduleChangesCall) (apigen.GetReleaseRequestSubmoduleChangesAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestSubmoduleChangesAnswer]{400: apigen.GetReleaseRequestSubmoduleChanges400, 404: apigen.GetReleaseRequestSubmoduleChanges404, 409: apigen.GetReleaseRequestSubmoduleChanges409, 503: apigen.GetReleaseRequestSubmoduleChanges503}.In(ctx, a.Log)(a.getReleaseRequestSubmoduleChanges(ctx, call))
}

// GetReleaseRequestCheckout answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/checkout.
func (a API) GetReleaseRequestCheckout(ctx context.Context, call apigen.GetReleaseRequestCheckoutCall) (apigen.GetReleaseRequestCheckoutAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestCheckoutAnswer]{400: apigen.GetReleaseRequestCheckout400, 404: apigen.GetReleaseRequestCheckout404, 409: apigen.GetReleaseRequestCheckout409, 503: apigen.GetReleaseRequestCheckout503}.In(ctx, a.Log)(a.getReleaseRequestCheckout(ctx, call))
}

// GetReleaseRequestPipelines answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/pipelines.
func (a API) GetReleaseRequestPipelines(ctx context.Context, call apigen.GetReleaseRequestPipelinesCall) (apigen.GetReleaseRequestPipelinesAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestPipelinesAnswer]{400: apigen.GetReleaseRequestPipelines400, 404: apigen.GetReleaseRequestPipelines404, 409: apigen.GetReleaseRequestPipelines409, 503: apigen.GetReleaseRequestPipelines503}.In(ctx, a.Log)(a.getReleaseRequestPipelines(ctx, call))
}

// GetReleaseRequestBuilds answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/builds.
func (a API) GetReleaseRequestBuilds(ctx context.Context, call apigen.GetReleaseRequestBuildsCall) (apigen.GetReleaseRequestBuildsAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestBuildsAnswer]{400: apigen.GetReleaseRequestBuilds400, 404: apigen.GetReleaseRequestBuilds404, 409: apigen.GetReleaseRequestBuilds409, 503: apigen.GetReleaseRequestBuilds503}.In(ctx, a.Log)(a.getReleaseRequestBuilds(ctx, call))
}

// GetReleaseRequestSteps answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/steps.
func (a API) GetReleaseRequestSteps(ctx context.Context, call apigen.GetReleaseRequestStepsCall) (apigen.GetReleaseRequestStepsAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestStepsAnswer]{400: apigen.GetReleaseRequestSteps400, 404: apigen.GetReleaseRequestSteps404, 409: apigen.GetReleaseRequestSteps409, 503: apigen.GetReleaseRequestSteps503}.In(ctx, a.Log)(a.getReleaseRequestSteps(ctx, call))
}

// GetReleaseRequestUsage answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/usage.
func (a API) GetReleaseRequestUsage(ctx context.Context, call apigen.GetReleaseRequestUsageCall) (apigen.GetReleaseRequestUsageAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestUsageAnswer]{400: apigen.GetReleaseRequestUsage400, 404: apigen.GetReleaseRequestUsage404, 409: apigen.GetReleaseRequestUsage409, 503: apigen.GetReleaseRequestUsage503}.In(ctx, a.Log)(a.getReleaseRequestUsage(ctx, call))
}

// CancelReleaseRequestStep answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/steps/{stepRunId}/cancel.
func (a API) CancelReleaseRequestStep(ctx context.Context, call apigen.CancelReleaseRequestStepCall) (apigen.CancelReleaseRequestStepAnswer, error) {
	return calls.Refusals[apigen.CancelReleaseRequestStepAnswer]{400: apigen.CancelReleaseRequestStep400, 403: apigen.CancelReleaseRequestStep403, 404: apigen.CancelReleaseRequestStep404, 409: apigen.CancelReleaseRequestStep409, 503: apigen.CancelReleaseRequestStep503}.In(ctx, a.Log)(a.cancelReleaseRequestStep(ctx, call))
}

// RerunReleaseRequestStep answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/steps/{stepRunId}/rerun.
func (a API) RerunReleaseRequestStep(ctx context.Context, call apigen.RerunReleaseRequestStepCall) (apigen.RerunReleaseRequestStepAnswer, error) {
	return calls.Refusals[apigen.RerunReleaseRequestStepAnswer]{400: apigen.RerunReleaseRequestStep400, 403: apigen.RerunReleaseRequestStep403, 404: apigen.RerunReleaseRequestStep404, 409: apigen.RerunReleaseRequestStep409, 503: apigen.RerunReleaseRequestStep503}.In(ctx, a.Log)(a.rerunReleaseRequestStep(ctx, call))
}

// RelocateReleaseRequest answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/relocate.
func (a API) RelocateReleaseRequest(ctx context.Context, call apigen.RelocateReleaseRequestCall) (apigen.RelocateReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.RelocateReleaseRequestAnswer]{400: apigen.RelocateReleaseRequest400, 403: apigen.RelocateReleaseRequest403, 404: apigen.RelocateReleaseRequest404, 409: apigen.RelocateReleaseRequest409, 503: apigen.RelocateReleaseRequest503}.In(ctx, a.Log)(a.relocateReleaseRequest(ctx, call))
}

// GetReleaseRequestStepLog answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/steps/{stepRunId}/log.
func (a API) GetReleaseRequestStepLog(ctx context.Context, call apigen.GetReleaseRequestStepLogCall) (apigen.GetReleaseRequestStepLogAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestStepLogAnswer]{400: apigen.GetReleaseRequestStepLog400, 404: apigen.GetReleaseRequestStepLog404, 409: apigen.GetReleaseRequestStepLog409, 410: apigen.GetReleaseRequestStepLog410, 503: apigen.GetReleaseRequestStepLog503}.In(ctx, a.Log)(a.getReleaseRequestStepLog(ctx, call))
}

// GetReleaseRequestSubmoduleChangeDiff answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/changes/submodule/diff.
func (a API) GetReleaseRequestSubmoduleChangeDiff(ctx context.Context, call apigen.GetReleaseRequestSubmoduleChangeDiffCall) (apigen.GetReleaseRequestSubmoduleChangeDiffAnswer, error) {
	return calls.Refusals[apigen.GetReleaseRequestSubmoduleChangeDiffAnswer]{400: apigen.GetReleaseRequestSubmoduleChangeDiff400, 404: apigen.GetReleaseRequestSubmoduleChangeDiff404, 409: apigen.GetReleaseRequestSubmoduleChangeDiff409, 503: apigen.GetReleaseRequestSubmoduleChangeDiff503}.In(ctx, a.Log)(a.getReleaseRequestSubmoduleChangeDiff(ctx, call))
}

// ListReleaseRequestCommits answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/commits.
func (a API) ListReleaseRequestCommits(ctx context.Context, call apigen.ListReleaseRequestCommitsCall) (apigen.ListReleaseRequestCommitsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestCommitsAnswer]{400: apigen.ListReleaseRequestCommits400, 404: apigen.ListReleaseRequestCommits404, 409: apigen.ListReleaseRequestCommits409, 503: apigen.ListReleaseRequestCommits503}.In(ctx, a.Log)(a.listReleaseRequestCommits(ctx, call))
}

// DeclineReleaseRequest answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/decline.
func (a API) DeclineReleaseRequest(ctx context.Context, call apigen.DeclineReleaseRequestCall) (apigen.DeclineReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.DeclineReleaseRequestAnswer]{400: apigen.DeclineReleaseRequest400, 403: apigen.DeclineReleaseRequest403, 404: apigen.DeclineReleaseRequest404, 409: apigen.DeclineReleaseRequest409, 503: apigen.DeclineReleaseRequest503}.In(ctx, a.Log)(a.declineReleaseRequest(ctx, call))
}

// ListReleaseRequestDependencyChanges answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/dependency-changes.
func (a API) ListReleaseRequestDependencyChanges(ctx context.Context, call apigen.ListReleaseRequestDependencyChangesCall) (apigen.ListReleaseRequestDependencyChangesAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestDependencyChangesAnswer]{400: apigen.ListReleaseRequestDependencyChanges400, 404: apigen.ListReleaseRequestDependencyChanges404, 409: apigen.ListReleaseRequestDependencyChanges409, 503: apigen.ListReleaseRequestDependencyChanges503}.In(ctx, a.Log)(a.listReleaseRequestDependencyChanges(ctx, call))
}

// SetReleaseRequestDeployHold answers PUT /release/api/repositories/{repoId}/release-requests/{requestId}/deploy-hold.
func (a API) SetReleaseRequestDeployHold(ctx context.Context, call apigen.SetReleaseRequestDeployHoldCall) (apigen.SetReleaseRequestDeployHoldAnswer, error) {
	return calls.Refusals[apigen.SetReleaseRequestDeployHoldAnswer]{400: apigen.SetReleaseRequestDeployHold400, 403: apigen.SetReleaseRequestDeployHold403, 404: apigen.SetReleaseRequestDeployHold404, 409: apigen.SetReleaseRequestDeployHold409, 503: apigen.SetReleaseRequestDeployHold503}.In(ctx, a.Log)(a.setReleaseRequestDeployHold(ctx, call))
}

// RerunReleasePipelinePhase answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/pipeline/{phase}/rerun.
func (a API) RerunReleasePipelinePhase(ctx context.Context, call apigen.RerunReleasePipelinePhaseCall) (apigen.RerunReleasePipelinePhaseAnswer, error) {
	return calls.Refusals[apigen.RerunReleasePipelinePhaseAnswer]{400: apigen.RerunReleasePipelinePhase400, 403: apigen.RerunReleasePipelinePhase403, 404: apigen.RerunReleasePipelinePhase404, 409: apigen.RerunReleasePipelinePhase409, 503: apigen.RerunReleasePipelinePhase503}.In(ctx, a.Log)(a.rerunReleasePipelinePhase(ctx, call))
}

// AddReleaseRequestSource answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/sources.
func (a API) AddReleaseRequestSource(ctx context.Context, call apigen.AddReleaseRequestSourceCall) (apigen.AddReleaseRequestSourceAnswer, error) {
	return calls.Refusals[apigen.AddReleaseRequestSourceAnswer]{400: apigen.AddReleaseRequestSource400, 403: apigen.AddReleaseRequestSource403, 404: apigen.AddReleaseRequestSource404, 409: apigen.AddReleaseRequestSource409, 503: apigen.AddReleaseRequestSource503}.In(ctx, a.Log)(a.addReleaseRequestSource(ctx, call))
}

// MoveReleaseRequestSource answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/sources/move.
func (a API) MoveReleaseRequestSource(ctx context.Context, call apigen.MoveReleaseRequestSourceCall) (apigen.MoveReleaseRequestSourceAnswer, error) {
	return calls.Refusals[apigen.MoveReleaseRequestSourceAnswer]{400: apigen.MoveReleaseRequestSource400, 403: apigen.MoveReleaseRequestSource403, 404: apigen.MoveReleaseRequestSource404, 409: apigen.MoveReleaseRequestSource409, 503: apigen.MoveReleaseRequestSource503}.In(ctx, a.Log)(a.moveReleaseRequestSource(ctx, call))
}

// SetReleaseSourcePriority answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/sources/priority.
func (a API) SetReleaseSourcePriority(ctx context.Context, call apigen.SetReleaseSourcePriorityCall) (apigen.SetReleaseSourcePriorityAnswer, error) {
	return calls.Refusals[apigen.SetReleaseSourcePriorityAnswer]{400: apigen.SetReleaseSourcePriority400, 403: apigen.SetReleaseSourcePriority403, 404: apigen.SetReleaseSourcePriority404, 409: apigen.SetReleaseSourcePriority409, 503: apigen.SetReleaseSourcePriority503}.In(ctx, a.Log)(a.setReleaseSourcePriority(ctx, call))
}

// ListReleaseRequestThreads answers GET /release/api/repositories/{repoId}/release-requests/{requestId}/threads.
func (a API) ListReleaseRequestThreads(ctx context.Context, call apigen.ListReleaseRequestThreadsCall) (apigen.ListReleaseRequestThreadsAnswer, error) {
	return calls.Refusals[apigen.ListReleaseRequestThreadsAnswer]{400: apigen.ListReleaseRequestThreads400, 404: apigen.ListReleaseRequestThreads404, 409: apigen.ListReleaseRequestThreads409, 503: apigen.ListReleaseRequestThreads503}.In(ctx, a.Log)(a.listReleaseRequestThreads(ctx, call))
}

// StartReleaseRequestThread answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/threads.
func (a API) StartReleaseRequestThread(ctx context.Context, call apigen.StartReleaseRequestThreadCall) (apigen.StartReleaseRequestThreadAnswer, error) {
	return calls.Refusals[apigen.StartReleaseRequestThreadAnswer]{400: apigen.StartReleaseRequestThread400, 403: apigen.StartReleaseRequestThread403, 404: apigen.StartReleaseRequestThread404, 409: apigen.StartReleaseRequestThread409, 503: apigen.StartReleaseRequestThread503}.In(ctx, a.Log)(a.startReleaseRequestThread(ctx, call))
}

// AddReleaseRequestThreadComment answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/threads/{threadId}/comments.
func (a API) AddReleaseRequestThreadComment(ctx context.Context, call apigen.AddReleaseRequestThreadCommentCall) (apigen.AddReleaseRequestThreadCommentAnswer, error) {
	return calls.Refusals[apigen.AddReleaseRequestThreadCommentAnswer]{400: apigen.AddReleaseRequestThreadComment400, 403: apigen.AddReleaseRequestThreadComment403, 404: apigen.AddReleaseRequestThreadComment404, 409: apigen.AddReleaseRequestThreadComment409, 503: apigen.AddReleaseRequestThreadComment503}.In(ctx, a.Log)(a.addReleaseRequestThreadComment(ctx, call))
}

// EditReleaseRequestThreadComment answers PATCH /release/api/repositories/{repoId}/release-requests/{requestId}/threads/{threadId}/comments/{commentId}.
func (a API) EditReleaseRequestThreadComment(ctx context.Context, call apigen.EditReleaseRequestThreadCommentCall) (apigen.EditReleaseRequestThreadCommentAnswer, error) {
	return calls.Refusals[apigen.EditReleaseRequestThreadCommentAnswer]{400: apigen.EditReleaseRequestThreadComment400, 403: apigen.EditReleaseRequestThreadComment403, 404: apigen.EditReleaseRequestThreadComment404, 409: apigen.EditReleaseRequestThreadComment409, 503: apigen.EditReleaseRequestThreadComment503}.In(ctx, a.Log)(a.editReleaseRequestThreadComment(ctx, call))
}

// SetReleaseRequestThreadResolved answers PUT /release/api/repositories/{repoId}/release-requests/{requestId}/threads/{threadId}/resolved.
func (a API) SetReleaseRequestThreadResolved(ctx context.Context, call apigen.SetReleaseRequestThreadResolvedCall) (apigen.SetReleaseRequestThreadResolvedAnswer, error) {
	return calls.Refusals[apigen.SetReleaseRequestThreadResolvedAnswer]{400: apigen.SetReleaseRequestThreadResolved400, 403: apigen.SetReleaseRequestThreadResolved403, 404: apigen.SetReleaseRequestThreadResolved404, 409: apigen.SetReleaseRequestThreadResolved409, 503: apigen.SetReleaseRequestThreadResolved503}.In(ctx, a.Log)(a.setReleaseRequestThreadResolved(ctx, call))
}

// OverrideReleaseRequestUpstream answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/upstream-overrides.
func (a API) OverrideReleaseRequestUpstream(ctx context.Context, call apigen.OverrideReleaseRequestUpstreamCall) (apigen.OverrideReleaseRequestUpstreamAnswer, error) {
	return calls.Refusals[apigen.OverrideReleaseRequestUpstreamAnswer]{400: apigen.OverrideReleaseRequestUpstream400, 403: apigen.OverrideReleaseRequestUpstream403, 404: apigen.OverrideReleaseRequestUpstream404, 409: apigen.OverrideReleaseRequestUpstream409, 503: apigen.OverrideReleaseRequestUpstream503}.In(ctx, a.Log)(a.overrideReleaseRequestUpstream(ctx, call))
}

// WithdrawReleaseRequest answers POST /release/api/repositories/{repoId}/release-requests/{requestId}/withdraw.
func (a API) WithdrawReleaseRequest(ctx context.Context, call apigen.WithdrawReleaseRequestCall) (apigen.WithdrawReleaseRequestAnswer, error) {
	return calls.Refusals[apigen.WithdrawReleaseRequestAnswer]{400: apigen.WithdrawReleaseRequest400, 403: apigen.WithdrawReleaseRequest403, 404: apigen.WithdrawReleaseRequest404, 409: apigen.WithdrawReleaseRequest409, 503: apigen.WithdrawReleaseRequest503}.In(ctx, a.Log)(a.withdrawReleaseRequest(ctx, call))
}

// GetSigningKey answers GET /release/api/signing-keys/android.
func (a API) GetSigningKey(ctx context.Context, call apigen.GetSigningKeyCall) (apigen.GetSigningKeyAnswer, error) {
	return calls.Refusals[apigen.GetSigningKeyAnswer]{404: apigen.GetSigningKey404, 503: apigen.GetSigningKey503}.In(ctx, a.Log)(a.getSigningKey(ctx, call))
}

// CreateSigningKey answers POST /release/api/signing-keys/android.
func (a API) CreateSigningKey(ctx context.Context, call apigen.CreateSigningKeyCall) (apigen.CreateSigningKeyAnswer, error) {
	return calls.Refusals[apigen.CreateSigningKeyAnswer]{409: apigen.CreateSigningKey409, 503: apigen.CreateSigningKey503}.In(ctx, a.Log)(a.createSigningKey(ctx, call))
}

// ImportSigningKey answers PUT /release/api/signing-keys/android/keystore.
func (a API) ImportSigningKey(ctx context.Context, call apigen.ImportSigningKeyCall) (apigen.ImportSigningKeyAnswer, error) {
	return calls.Refusals[apigen.ImportSigningKeyAnswer]{400: apigen.ImportSigningKey400, 409: apigen.ImportSigningKey409, 503: apigen.ImportSigningKey503}.In(ctx, a.Log)(a.importSigningKey(ctx, call))
}

// GetDaemonSigningKeys answers GET /release/api/signing-keys/daemon.
func (a API) GetDaemonSigningKeys(ctx context.Context, call apigen.GetDaemonSigningKeysCall) (apigen.GetDaemonSigningKeysAnswer, error) {
	return calls.Refusals[apigen.GetDaemonSigningKeysAnswer]{}.In(ctx, a.Log)(a.getDaemonSigningKeys(ctx, call))
}

// RotateDaemonSigningKey answers POST /release/api/signing-keys/daemon.
func (a API) RotateDaemonSigningKey(ctx context.Context, call apigen.RotateDaemonSigningKeyCall) (apigen.RotateDaemonSigningKeyAnswer, error) {
	return calls.Refusals[apigen.RotateDaemonSigningKeyAnswer]{503: apigen.RotateDaemonSigningKey503}.In(ctx, a.Log)(a.rotateDaemonSigningKey(ctx, call))
}

// RetireDaemonSigningKey answers DELETE /release/api/signing-keys/daemon/{fingerprint}.
func (a API) RetireDaemonSigningKey(ctx context.Context, call apigen.RetireDaemonSigningKeyCall) (apigen.RetireDaemonSigningKeyAnswer, error) {
	return calls.Refusals[apigen.RetireDaemonSigningKeyAnswer]{404: apigen.RetireDaemonSigningKey404, 409: apigen.RetireDaemonSigningKey409}.In(ctx, a.Log)(a.retireDaemonSigningKey(ctx, call))
}
