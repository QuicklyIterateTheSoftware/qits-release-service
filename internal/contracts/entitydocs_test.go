package contracts_test

import (
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/entitydocs"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// entityDocs are this service's entity docs: the ER diagram of its database and
// the entity exposure map, from the migrations and the sqlc models.
// .config/qits/release.yml declares the files (contracts.entities,
// contracts.database), so the release publishes them.
var entityDocs = entitydocs.Options{
	Units:   []entitydocs.Unit{{Name: "release", Schema: "migrations"}},
	OpenAPI: contracts.OpenAPIFile,
	Tables: map[string]entitydocs.Marking{
		"branch_delivery":              entitydocs.Domain("getBranchDeliveries", "getBranchFamily"),
		"daemon_signing_key":           entitydocs.Domain("getDaemonSigningKeys", "rotateDaemonSigningKey", "retireDaemonSigningKey"),
		"release_approval":             entitydocs.Domain("approveReleaseRequest", "declineReleaseRequest", "revokeReleaseRequestApproval", "listReleaseRequestApprovals", "getReleaseRequest", "getProjectReleaseRequest"),
		"release_approval_notice":      entitydocs.Technical("Bookkeeping of approval-waiting notices already emitted so each is sent once; no API hands it out"),
		"release_approval_reading":     entitydocs.Technical("Cached reading of approval requirements per fold so evaluations do not repeat; no API hands it out"),
		"release_approval_requirement": entitydocs.Domain("getReleaseRequestApprovalEligibility", "listReleaseRequestApprovals", "getReleaseRequest", "getProjectReleaseRequest"),
		"release_automation":           entitydocs.Domain("listReleaseRequestAutomations", "rerunReleaseRequestAutomation", "waiveReleaseRequestAutomations", "getReleaseRequest", "getProjectReleaseRequest"),
		"release_automation_ask":       entitydocs.Technical("Queued automation asks waiting to be claimed and executed; bookkeeping no API hands it out"),
		"release_automation_fold":      entitydocs.Technical("Tracks which fold SHA each automation ran against so reruns know when to re-execute; bookkeeping no API hands it out"),
		"release_automation_waiver":    entitydocs.Domain("waiveReleaseRequestAutomations", "listReleaseRequestAutomations"),
		"release_build_verdict":        entitydocs.Domain("getReleaseRequest", "getProjectReleaseRequest", "getReleaseRequestPipelines"),
		"release_container":            entitydocs.Technical("Active and ended step container leases managed by the checkout runner; bookkeeping no API hands it out"),
		"release_daemon_step":          entitydocs.Domain("getReleaseStep", "getProjectReleaseStep", "listReleaseSteps", "listProjectReleaseSteps"),
		"release_daemon_token":         entitydocs.Technical("Short-lived bearer tokens authenticating step daemons to the release service; no API hands them out"),
		"release_dependency_bump":      entitydocs.Domain("listReleaseRequestDependencyChanges"),
		"release_deployed_pacts":       entitydocs.Technical("Cached snapshot of deployed consumer pacts used during parity and contract checks; no API hands it out"),
		"release_flaky_ticket":         entitydocs.Domain("listFlakyTests", "listProjectFlakyTests"),
		"release_gate":                 entitydocs.Domain("getReleaseRequest", "getProjectReleaseRequest", "getReleaseRequestApprovalEligibility"),
		"release_image_build":          entitydocs.Domain("getReleaseRequestBuilds"),
		"release_image_build_log": entitydocs.Technical("Line-by-line container image build output stored for inspection; no API hands it out").
			NotBackedUp("ephemeral container image build logs, not needed to run or restore releases"),
		"release_image_builder":     entitydocs.Domain("listImageBuilders", "putImageBuilder", "deleteImageBuilder"),
		"release_image_builder_key": entitydocs.Technical("Internal credentials and keys for image builder nodes; no API hands them out"),
		"release_image_pins":        entitydocs.Technical("Cached image digest pins recorded during build and publish; bookkeeping no API hands it out"),
		"release_job":               entitydocs.Technical("Internal pipeline job execution records driving step scheduling; bookkeeping no API hands it out"),
		"release_jobless_move":      entitydocs.Technical("Bookkeeping of source branch moves that did not require a pipeline job; no API hands it out"),
		"release_node":              entitydocs.Domain("listReleaseNodes", "listPlacementNodes", "putPlacementNodes"),
		"release_node_command":      entitydocs.Technical("Queued maintenance and cleanup commands sent to release nodes; bookkeeping no API hands it out"),
		"release_node_container":    entitydocs.Technical("Inventory of containers tracked on release nodes for cleanup and accounting; bookkeeping no API hands it out"),
		"release_node_directory":    entitydocs.Technical("Inventory of working directories tracked on release nodes for cleanup; bookkeeping no API hands it out"),
		"release_node_memory":       entitydocs.Technical("Observed memory availability and reservations on release nodes for step scheduling; bookkeeping no API hands it out"),
		"release_node_standing":     entitydocs.Technical("Standing checkout state on release nodes for warm build reuse; bookkeeping no API hands it out"),
		"release_node_volume":       entitydocs.Technical("Inventory of build volumes tracked on release nodes for cleanup; bookkeeping no API hands it out"),
		"release_parity_action":     entitydocs.Domain("getProjectParity", "ignoreParityEntry", "fileParityTicket"),
		"release_pipeline":          entitydocs.Domain("getReleaseRequestPipelines", "rerunReleasePipelinePhase"),
		"release_preparer_spec":     entitydocs.Domain("getReleasePreparers"),
		"release_queue_wait":        entitydocs.Technical("Recorded queue wait durations for release-time metrics; bookkeeping no API hands it out"),
		"release_release":           entitydocs.Domain("listProjectLastReleases", "getReleaseRequest", "getProjectReleaseRequest", "listReleaseRequests", "listProjectReleaseRequests", "listRepositoryReleaseRequests", "getReleaseRequestArtifacts", "getReleaseCommitFiles"),
		"release_report":            entitydocs.Domain("getReleaseRequestReports", "getReleaseRequestTestReport", "getReleaseRequestTestReportDetails", "getReleaseRequestChangedCoverage", "getReleaseRequestSizeReport", "putStepReport"),
		"release_report_test": entitydocs.Domain("listReleaseRequestTests", "getReleaseRequestTest", "getReleaseRequestTestReportDetails").
			NotBackedUp("history of individual test results, nothing needs it to run"),
		"release_report_totals":       entitydocs.Domain("getReleaseRequestReports", "getReleaseRequestTestReport", "getReleaseRequestTestReportDetails", "getReleaseRequestSizeReport"),
		"release_request":             entitydocs.Domain("createReleaseRequest", "getReleaseRequest", "getProjectReleaseRequest", "getReleaseRequestByRef", "listReleaseRequests", "listProjectReleaseRequests", "listRepositoryReleaseRequests", "withdrawReleaseRequest", "setReleaseRequestDeployHold", "relocateReleaseRequest", "streamReleaseRequests"),
		"release_request_fold":        entitydocs.Domain("getReleaseRequest", "getProjectReleaseRequest", "getReleaseRequestCheckout", "listReleaseRequestChanges", "listReleaseRequestCommits", "getReleaseRequestChangeDiff", "getReleaseRequestSubmoduleChanges", "getReleaseRequestSubmoduleChangeDiff", "getReleaseRequestContractChanges"),
		"release_request_participant": entitydocs.Domain("getReleaseRequest", "getProjectReleaseRequest", "listReleaseRequests", "listProjectReleaseRequests"),
		"release_request_report":      entitydocs.Domain("getReleaseRequestReports", "getReleaseRequestTestReport"),
		"release_request_source":      entitydocs.Domain("createReleaseRequest", "addReleaseRequestSource", "moveReleaseRequestSource", "setReleaseSourcePriority", "getReleaseRequest", "getProjectReleaseRequest"),
		"release_request_source_move": entitydocs.Technical("Audit log of source branch moves between release requests; bookkeeping no API hands it out"),
		"release_rerun":               entitydocs.Technical("Recorded step and phase reruns for release-time metrics; bookkeeping no API hands it out"),
		"release_shared_build":        entitydocs.Technical("Deduplication records for shared image builds across release requests; bookkeeping no API hands it out"),
		"release_step_log": entitydocs.Domain("getReleaseRequestStepLog").
			NotBackedUp("ephemeral step log output, nothing needs it to run"),
		"release_step_memory": entitydocs.Domain("listRepositoryBuildMemory"),
		"release_step_run":    entitydocs.Domain("getReleaseRequestSteps", "getReleaseStep", "getProjectReleaseStep", "listReleaseSteps", "listProjectReleaseSteps", "cancelReleaseRequestStep", "rerunReleaseRequestStep", "listReleaseRequestPlaces", "listPlacesOfReleaseRequests", "listRepositoryBuildMemory"),
		"release_test_failure": entitydocs.Domain("listFlakyTests", "listProjectFlakyTests").
			NotBackedUp("per-test failure history for flaky detection, nothing needs it to run"),
		"release_test_pass": entitydocs.Technical("Per-test pass history used alongside release_test_failure to detect flakiness; no API hands it out").
			NotBackedUp("per-test pass history for flaky detection, nothing needs it to run"),
		"release_thread":              entitydocs.Domain("listReleaseRequestThreads", "startReleaseRequestThread", "setReleaseRequestThreadResolved"),
		"release_thread_comment":      entitydocs.Domain("listReleaseRequestThreads", "startReleaseRequestThread", "addReleaseRequestThreadComment", "editReleaseRequestThreadComment"),
		"release_thread_comment_read": entitydocs.Technical("Per-reader read watermarks on review thread comments; bookkeeping no API hands it out"),
		"release_upstream_override":   entitydocs.Domain("overrideReleaseRequestUpstream", "getReleaseRequest", "getProjectReleaseRequest"),
		"release_usage":               entitydocs.Domain("getReleaseRequestUsage"),
		"release_volume":              entitydocs.Technical("Standing build volumes managed by the checkout runner; bookkeeping no API hands it out"),
		"release_worktree":            entitydocs.Domain("getReleaseRequestCheckout"),
		"repository_counter":          entitydocs.Technical("Monotonic per-repository counter allocating release request sequence numbers; no API hands it out"),
		"sealing_check":               entitydocs.Technical("Records of signing-key sealing verification checks; bookkeeping no API hands it out"),
		"signing_key":                 entitydocs.Domain("createSigningKey", "getSigningKey", "importSigningKey"),
	},
}

// TestEntityDiagram keeps docs/database/release.md current. The entity-diagram
// automation runs it with QITS_GOLDEN_UPDATE=true.
func TestEntityDiagram(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.Database(t, nil)
	entitydocs.CheckDiagrams(t, o)
}

// TestEntityExposure keeps docs/entities.json current and every table marked.
// The entity-exposure automation runs it with QITS_GOLDEN_UPDATE=true.
func TestEntityExposure(t *testing.T) {
	o := entityDocs
	o.DSN = pgtest.Database(t, nil)
	entitydocs.CheckExposure(t, o)
}
