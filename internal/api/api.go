// Package api is the operations of docs/openapi.yml: who may call each, and what
// it answers. They are the release APIs of the Java qits-projects-service, under
// /release/api in place of /projects/api, with the same sub-paths and the same
// roles: a consumer only swaps the base. The operations stand by the Java
// controllers they come from; the roles are those of its @RolesAllowed (a
// method's own list replaces the class's). qits:system is admitted everywhere by
// the guard, as on every platform API (qits-3092).
package api

import (
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/calls"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// The roles the Java controllers name.
const (
	Admin      = "qits:admin"
	AdminAgent = "qits:admin-agent"
	DeskAdmin  = "qits:desk-admin"
	Desk       = "qits:desk"
	Agent      = "qits:agent"
	System     = "qits:system"
	CIRun      = "qits:ci-run"
)

// Route is an operation and the roles that admit a caller holding one of them.
type Route struct {
	Operation    apicall.Operation
	Method, Path string
	Roles        []string
}

// Pattern is the operation's pattern in docs/openapi.yml: "METHOD path".
func (r Route) Pattern() string { return r.Operation.Pattern }

func op(o apicall.Operation, roles ...string) Route {
	method, path, _ := strings.Cut(o.Pattern, " ")
	return Route{Operation: o, Method: method, Path: path, Roles: roles}
}

// Prefix is where the REST API is served.
const Prefix = "/release/api"

// Role lists the Java controllers name.
var (
	// The class roles of all three controllers.
	callers = []string{Admin, AdminAgent, DeskAdmin, System, Agent}
	// The class roles and a CI step's run token: two reads only.
	callersAndCI = []string{Admin, AdminAgent, DeskAdmin, System, Agent, CIRun}
	// Approve and decline: people and agents, no machine.
	approvers = []string{Admin, AdminAgent, DeskAdmin, Agent}
	// The automations' read: the class roles and the delivery desk.
	callersAndDesk = []string{Admin, AdminAgent, DeskAdmin, System, Agent, Desk}
	// Lifting a gate: a person, an admin agent or the delivery desk.
	gateKeepers = []string{Admin, AdminAgent, DeskAdmin, Desk}
	// The deploy hold: every person and every agent.
	holders = []string{Admin, AdminAgent, DeskAdmin, Desk, Agent}
	// Ignoring a parity entry (qits-3721), and the signing key's writes
	// (qits-4180, epic qits-2397): a person's admin sign-in or an admin
	// agent, its equal (owner, 2026-12-27, qits-5558). The desk and ordinary
	// agents are refused.
	admins = []string{Admin, AdminAgent}
)

// Routes are the operations of docs/openapi.yml, all but the step-nonce doors.
var Routes = []Route{
	// ReleaseRequestController: /repositories/{repoId}/release-requests.
	op(apigen.OpCreateReleaseRequest, callers...),
	op(apigen.OpListRepositoryReleaseRequests, callersAndCI...),
	op(apigen.OpGetReleaseRequest, callers...),
	op(apigen.OpAddReleaseRequestSource, callers...),
	op(apigen.OpSetReleaseSourcePriority, callers...),
	op(apigen.OpMoveReleaseRequestSource, callers...),
	op(apigen.OpWithdrawReleaseRequest, callers...),
	op(apigen.OpListReleaseRequestCommits, callersAndCI...),
	op(apigen.OpListReleaseRequestChanges, callers...),
	op(apigen.OpGetReleaseRequestChangeDiff, callers...),
	op(apigen.OpGetReleaseRequestContractChanges, callers...),
	op(apigen.OpGetReleaseRequestSubmoduleChanges, callers...),
	op(apigen.OpGetReleaseRequestSubmoduleChangeDiff, callers...),
	// The standing checkout is new: the Java flow has no such reads.
	op(apigen.OpGetReleaseRequestCheckout, callers...),
	op(apigen.OpGetReleaseRequestSteps, callers...),
	op(apigen.OpGetReleaseRequestUsage, callers...),
	op(apigen.OpGetReleaseRequestPipelines, callers...),
	// Every fold of the request with its release and build attempts (new
	// with qits-3929): the request's own read shows the current fold only.
	op(apigen.OpGetReleaseRequestBuilds, callers...),
	// A step run's log, paged (new with qits-3377).
	op(apigen.OpGetReleaseRequestStepLog, callers...),
	// A step's cancel and rerun (new with qits-3953): the rerun's roles.
	op(apigen.OpCancelReleaseRequestStep, callers...),
	op(apigen.OpRerunReleaseRequestStep, callers...),
	// A request's move to another node on command (new with qits-3964): the
	// rerun's roles.
	op(apigen.OpRelocateReleaseRequest, callers...),
	// The bumps a fold carries are the dependency-bump automation's.
	op(apigen.OpListReleaseRequestDependencyChanges, callers...),
	op(apigen.OpApproveReleaseRequest, approvers...),
	op(apigen.OpRevokeReleaseRequestApproval, approvers...),
	op(apigen.OpDeclineReleaseRequest, approvers...),
	op(apigen.OpGetReleaseRequestApprovalEligibility, callers...),
	op(apigen.OpListReleaseRequestApprovals, callers...),
	op(apigen.OpRerunReleasePipelinePhase, callers...),
	op(apigen.OpOverrideReleaseRequestUpstream, gateKeepers...),
	// The kinds of the request's fold; Java's maintenance read admits the
	// desk too.
	op(apigen.OpListReleaseRequestAutomations, callersAndDesk...),
	op(apigen.OpRerunReleaseRequestAutomation, callers...),
	op(apigen.OpWaiveReleaseRequestAutomations, gateKeepers...),
	op(apigen.OpSetReleaseRequestDeployHold, holders...),
	op(apigen.OpGetReleaseRequestArtifacts, callers...),
	// The reports the fold submitted (new with qits-3721): the request
	// reads' roles.
	op(apigen.OpGetReleaseRequestReports, callers...),
	// The full test report of its newest build (new with qits-5225): the
	// request reads' roles.
	op(apigen.OpGetReleaseRequestTestReport, callers...),
	op(apigen.OpGetReleaseRequestChangedCoverage, callers...),
	op(apigen.OpListReleaseRequestTests, callers...),
	op(apigen.OpGetReleaseRequestTest, callers...),
	op(apigen.OpGetReleaseRequestTestReportDetails, callers...),
	op(apigen.OpGetReleaseRequestSizeReport, callers...),
	// Review threads (qits-3639) have no Java equivalent: no Java
	// controller serves them, and nothing is ported. They take approve's
	// roles: people and agents, no machine.
	op(apigen.OpListReleaseRequestThreads, approvers...),
	op(apigen.OpStartReleaseRequestThread, approvers...),
	op(apigen.OpAddReleaseRequestThreadComment, approvers...),
	op(apigen.OpEditReleaseRequestThreadComment, approvers...),
	op(apigen.OpSetReleaseRequestThreadResolved, approvers...),
	// ProjectReleaseRequestsController: a project's release requests, across its
	// repositories.
	op(apigen.OpListProjectReleaseRequests, callers...),
	// Those of some projects or all of them, an agent's alone too (qits-5418),
	// and what goes with them (new with qits-5892): each with the roles of its
	// twin that has the project in its path.
	op(apigen.OpListReleaseRequests, callers...),
	op(apigen.OpListPlacesOfReleaseRequests, callers...),
	op(apigen.OpGetReleaseRequestByRef, callers...),
	op(apigen.OpListFlakyTests, callers...),
	op(apigen.OpListReleaseSteps, callers...),
	op(apigen.OpGetReleaseStep, callers...),
	op(apigen.OpGetProjectReleaseRequest, callers...),
	// Where some of them stand (new with qits-5566): the project list's roles.
	op(apigen.OpListReleaseRequestPlaces, callers...),
	// Each repository's last release request (new with qits-4011): what a
	// repository's card shows, without the project's whole history.
	op(apigen.OpListProjectLastReleases, callers...),
	// Each repository's pact parity at its newest release (new with
	// qits-3721): the request reads' roles.
	op(apigen.OpGetProjectParity, callers...),
	// The project's flaky tests (new with qits-4741): the request reads' roles.
	op(apigen.OpListProjectFlakyTests, callers...),
	// The parity view's actions (new with qits-3721): an add or remove
	// ticket, which every person and agent may file; and an ignore, which
	// commits an exclusion and so is an admin's alone.
	op(apigen.OpFileParityTicket, holders...),
	op(apigen.OpIgnoreParityEntry, admins...),
	// The project's step runs in execution order, and one of them (new
	// with qits-3953): the request reads' roles.
	op(apigen.OpListProjectReleaseSteps, callers...),
	op(apigen.OpGetProjectReleaseStep, callers...),
	// Every change of a request, or which of a project's changed (new with
	// qits-5566): the roles of getReleaseRequest and of the project's list.
	op(apigen.OpStreamReleaseRequests, callers...),
	// BranchDeliveriesController: where a branch stands in each repository.
	// A branch's steps run to RELEASED and LIVE, which the release brings.
	op(apigen.OpGetBranchDeliveries, callers...),
	// A work item's branches in every project (new with qits-5428).
	op(apigen.OpGetBranchFamily, callers...),
	// The release preparers (qits-4253), of every project: the step reads' roles.
	op(apigen.OpGetReleasePreparers, callers...),
	// Which nodes take release requests (qits-5764) and each repository's learned build
	// memory (qits-6127): the reads' roles. qits-maintenance comes as every service does,
	// with qits:system.
	op(apigen.OpListReleaseNodes, callers...),
	op(apigen.OpListRepositoryBuildMemory, callers...),
	// The shared image builders (qits-5760): the reads' roles and the desks; and who
	// may switch a node, which is the whole platform's.
	op(apigen.OpListImageBuilders, callersAndDesk...),
	op(apigen.OpPutImageBuilder, Admin, AdminAgent, DeskAdmin),
	op(apigen.OpDeleteImageBuilder, Admin, AdminAgent, DeskAdmin),
	// The nodes at nodes-control (qits-5342): as the image builders.
	op(apigen.OpListPlacementNodes, callersAndDesk...),
	op(apigen.OpPutPlacementNodes, Admin, AdminAgent, DeskAdmin),
	// The signing key (qits-4180).
	op(apigen.OpGetSigningKey, callers...),
	op(apigen.OpCreateSigningKey, admins...),
	op(apigen.OpImportSigningKey, admins...),
	// The daemon release-signing keys (qits-6018).
	op(apigen.OpGetDaemonSigningKeys, Admin, AdminAgent, Agent, System),
	op(apigen.OpRotateDaemonSigningKey, admins...),
	op(apigen.OpRetireDaemonSigningKey, admins...),
}

// Roles lets the callers of an operation's roles in, then serves what then makes
// of the operation. An operation without roles panics when it is registered.
func Roles(guard app.Guard, then apicall.Gate) apicall.Gate {
	roles := make(map[apicall.Operation][]string, len(Routes))
	for _, r := range Routes {
		roles[r.Operation] = r.Roles
	}
	checked := apicall.Roles(guard.Middleware, roles)
	return func(o apicall.Operation, next http.Handler) http.Handler { return checked(o, then(o, next)) }
}

// wire is how the service reads calls and writes answers.
var wire = apicall.Options{TextAfterBody: true}

// Register registers the operations of docs/openapi.yml on mux, each behind its
// role check.
func Register(mux app.Mux, guard app.Guard, a API) {
	gate := Roles(guard, func(_ apicall.Operation, next http.Handler) http.Handler { return a.named(next) })
	failed := calls.Failed(a.Log)
	apigen.RegisterReleaseRequestController(mux, a, gate, failed, wire)
	apigen.RegisterProjectReleaseRequestsController(mux, a, gate, failed, wire)
	apigen.RegisterLive(mux, a, gate, failed, wire)
	apigen.RegisterBranchDeliveriesController(mux, a, gate, failed, wire)
	apigen.RegisterReleasePreparers(mux, a, gate, failed, wire)
	apigen.RegisterReleaseNodes(mux, a, gate, failed, wire)
	apigen.RegisterImageBuilders(mux, a, gate, failed, wire)
	apigen.RegisterPlacementNodes(mux, a, gate, failed, wire)
	apigen.RegisterSigningKeys(mux, a, gate, failed, wire)
	// It has no roles and is not in Routes: its caller has no token.
	apigen.RegisterStepReports(mux, a, apicall.Open, failed, wire)
}

// named puts the ids in the place of the names in the path, so that every
// operation, and every check of who may do what, reads ids only. It also tells,
// behind the role check, which project is the platform's own, so that its
// delivery desk is known (qits-5058).
func (a API) named(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.Requests != nil {
			r = r.WithContext(a.Requests.WithPlatformProject(r.Context()))
		}
		if err := a.name(r); err != nil {
			calls.Fail(w, r, a.Log, err)
			return
		}
		next.ServeHTTP(w, calls.WithRequest(r))
	})
}

func (a API) name(r *http.Request) error {
	ctx := r.Context()
	if project := r.PathValue("projectId"); project == requests.AnyProject && r.PathValue("stepRunId") != "" {
		// A step run's id is unique on the platform (qits-5074).
		r.SetPathValue("projectId", "")
	} else if project != "" {
		id, err := a.Requests.ResolveProject(ctx, project)
		if err != nil {
			return err
		}
		r.SetPathValue("projectId", id)
	}
	if repository := r.PathValue("repoId"); repository != "" {
		repoID, requestID, err := a.Requests.Resolve(ctx, requests.Named{Project: r.URL.Query().Get("project"), Repository: repository,
			Request: r.PathValue("requestId"), Step: r.PathValue("stepRunId")})
		if err != nil {
			return err
		}
		r.SetPathValue("repoId", repoID)
		r.SetPathValue("requestId", requestID)
	}
	return nil
}
