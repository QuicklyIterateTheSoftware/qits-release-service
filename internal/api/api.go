// Package api is the service's route table: the release APIs of the Java
// qits-projects-service, under /release/api in place of /projects/api, with
// the same sub-paths and the same roles. A consumer only swaps the base.
// Each table below is one Java controller; the roles are its @RolesAllowed
// (a method's own list replaces the class's). qits:system is admitted
// everywhere by the guard, as on every platform API (qits-3092).
//
// A route with a handler (Handlers) serves it after the role check. Until the
// task a route names implements it, the route answers 501 after the role
// check, so 401 and 403 are already the real answers.
package api

import (
	"fmt"
	"net/http"

	"qits.wohlben.eu/qits-release-service/internal/app"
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

// Route is one route of the service.
type Route struct {
	// Method is the HTTP method.
	Method string
	// Path is the ServeMux path, the Java path with its parameters.
	Path string
	// Roles admit a caller holding one of them.
	Roles []string
	// Task is the work item that implements the route.
	Task string
}

// Pattern is the route's ServeMux pattern.
func (r Route) Pattern() string { return r.Method + " " + r.Path }

// Table is the routes of one Java controller.
type Table struct {
	Name   string
	Routes []Route
}

// Register registers every route of tables on mux, each behind its role
// check. handlers holds the implemented routes by pattern; every other route
// answers 501.
func Register(mux app.Mux, guard app.Guard, handlers map[string]http.Handler, tables ...Table) {
	for _, t := range tables {
		for _, r := range t.Routes {
			h, ok := handlers[r.Pattern()]
			if !ok {
				h = notImplemented(r.Task)
			}
			mux.Handle(r.Pattern(), guard.Middleware(r.Roles...)(h))
		}
	}
}

// notImplemented answers 501, naming the task that brings the route.
func notImplemented(task string) http.Handler {
	body := app.Problem{Message: fmt.Sprintf("Not implemented yet: %s brings this route.", task), Code: "NOT_IMPLEMENTED"}
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusNotImplemented, body)
	})
}

// The features of epic qits-3367 that implement the routes.
const (
	taskRequests   = "qits-3375" // open, join, move, withdraw and fold
	taskCheckout   = "qits-3376" // the standing checkout and its steps
	taskPipeline   = "qits-3601" // pipelines, jobs and steps
	taskGates      = "qits-3377" // build, gates and approval
	taskAutomation = "qits-3378" // automations as steps of the request
	taskRelease    = "qits-3379" // stamp, tag, publish, deploy and finalize
	taskThreads    = "qits-3639" // review threads on a request
	taskBuilds     = "qits-3929" // a request's history by fold
	taskQueue      = "qits-3953" // the project's steps in execution order
	taskMoves      = "qits-3964" // a request moves to a node with room
	taskReports    = "qits-3721" // a fold's reports: pact parity
	taskPreparers  = "qits-4253" // the targets' release preparers
	taskFlaky      = "qits-4741" // the project's flaky tests
)

// Prefix is where the REST API is served.
const Prefix = "/release/api"

// Tables are every route of the service, one table per Java controller.
var Tables = []Table{
	releaseRequestController,
	projectReleaseRequestsController,
	branchDeliveriesController,
	preparersTable,
	signingKeysTable,
}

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
	// Lifting a gate: a person or the delivery desk.
	gateKeepers = []string{Admin, AdminAgent, DeskAdmin, Desk}
	// The deploy hold: every person and every agent.
	holders = []string{Admin, AdminAgent, DeskAdmin, Desk, Agent}
	// Ignoring a parity entry (qits-3721): a person, never an agent; the
	// exclusions agents wrote to get past the old gate are what the parity
	// view replaces.
	ignorers = []string{Admin}
)

const request = Prefix + "/repositories/{repoId}/release-requests"

// ReleaseRequestController: /repositories/{repoId}/release-requests.
var releaseRequestController = Table{"ReleaseRequestController", []Route{
	{Method: "POST", Path: request, Roles: callers, Task: taskRequests},
	{Method: "GET", Path: request, Roles: callersAndCI, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}", Roles: callers, Task: taskRequests},
	{Method: "POST", Path: request + "/{requestId}/sources", Roles: callers, Task: taskRequests},
	{Method: "POST", Path: request + "/{requestId}/sources/priority", Roles: callers, Task: taskRequests},
	{Method: "POST", Path: request + "/{requestId}/sources/move", Roles: callers, Task: taskRequests},
	{Method: "POST", Path: request + "/{requestId}/withdraw", Roles: callers, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}/commits", Roles: callersAndCI, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}/changes", Roles: callers, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}/changes/diff", Roles: callers, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}/changes/submodule", Roles: callers, Task: taskRequests},
	{Method: "GET", Path: request + "/{requestId}/changes/submodule/diff", Roles: callers, Task: taskRequests},
	// The standing checkout is new: the Java flow has no such reads.
	{Method: "GET", Path: request + "/{requestId}/checkout", Roles: callers, Task: taskCheckout},
	{Method: "GET", Path: request + "/{requestId}/steps", Roles: callers, Task: taskCheckout},
	{Method: "GET", Path: request + "/{requestId}/pipelines", Roles: callers, Task: taskPipeline},
	// Every fold of the request with its release and build attempts (new
	// with qits-3929): the request's own read shows the current fold only.
	{Method: "GET", Path: request + "/{requestId}/builds", Roles: callers, Task: taskBuilds},
	// A step run's log, paged (new with qits-3377).
	{Method: "GET", Path: request + "/{requestId}/steps/{stepRunId}/log", Roles: callers, Task: taskGates},
	// A step's cancel and rerun (new with qits-3953): the rerun's roles.
	{Method: "POST", Path: request + "/{requestId}/steps/{stepRunId}/cancel", Roles: callers, Task: taskQueue},
	{Method: "POST", Path: request + "/{requestId}/steps/{stepRunId}/rerun", Roles: callers, Task: taskQueue},
	// A request's move to another node on command (new with qits-3964): the
	// rerun's roles.
	{Method: "POST", Path: request + "/{requestId}/relocate", Roles: callers, Task: taskMoves},
	// The bumps a fold carries are the dependency-bump automation's.
	{Method: "GET", Path: request + "/{requestId}/dependency-changes", Roles: callers, Task: taskAutomation},
	{Method: "POST", Path: request + "/{requestId}/approve", Roles: approvers, Task: taskGates},
	{Method: "POST", Path: request + "/{requestId}/decline", Roles: approvers, Task: taskGates},
	{Method: "GET", Path: request + "/{requestId}/approval-eligibility", Roles: callers, Task: taskGates},
	{Method: "GET", Path: request + "/{requestId}/approvals", Roles: callers, Task: taskGates},
	{Method: "POST", Path: request + "/{requestId}/pipeline/{phase}/rerun", Roles: callers, Task: taskGates},
	{Method: "POST", Path: request + "/{requestId}/upstream-overrides", Roles: gateKeepers, Task: taskGates},
	// The kinds of the request's fold; Java's maintenance read admits the
	// desk too.
	{Method: "GET", Path: request + "/{requestId}/automations", Roles: callersAndDesk, Task: taskAutomation},
	{Method: "POST", Path: request + "/{requestId}/automations/{kind}/runs", Roles: callers, Task: taskAutomation},
	{Method: "POST", Path: request + "/{requestId}/automations/waivers", Roles: gateKeepers, Task: taskAutomation},
	{Method: "PUT", Path: request + "/{requestId}/deploy-hold", Roles: holders, Task: taskRelease},
	{Method: "GET", Path: request + "/{requestId}/artifacts", Roles: callers, Task: taskRelease},
	// The reports the fold submitted (new with qits-3721): the request
	// reads' roles.
	{Method: "GET", Path: request + "/{requestId}/reports", Roles: callers, Task: taskReports},
	// Review threads (qits-3639) have no Java equivalent: no Java
	// controller serves them, and nothing is ported. They take approve's
	// roles: people and agents, no machine.
	{Method: "GET", Path: request + "/{requestId}/threads", Roles: approvers, Task: taskThreads},
	{Method: "POST", Path: request + "/{requestId}/threads", Roles: approvers, Task: taskThreads},
	{Method: "POST", Path: request + "/{requestId}/threads/{threadId}/comments", Roles: approvers, Task: taskThreads},
	{Method: "PATCH", Path: request + "/{requestId}/threads/{threadId}/comments/{commentId}", Roles: approvers, Task: taskThreads},
	{Method: "PUT", Path: request + "/{requestId}/threads/{threadId}/resolved", Roles: approvers, Task: taskThreads},
}}

// ProjectReleaseRequestsController: a project's release requests, across
// its repositories.
var projectReleaseRequestsController = Table{"ProjectReleaseRequestsController", []Route{
	{Method: "GET", Path: Prefix + "/projects/{projectId}/release-requests", Roles: callers, Task: taskRequests},
	{Method: "GET", Path: Prefix + "/projects/{projectId}/release-requests/{ref}", Roles: callers, Task: taskRequests},
	// Each repository's last release request (new with qits-4011): what a
	// repository's card shows, without the project's whole history.
	{Method: "GET", Path: Prefix + "/projects/{projectId}/last-releases", Roles: callers, Task: taskRequests},
	// Each repository's pact parity at its newest release (new with
	// qits-3721): the request reads' roles.
	{Method: "GET", Path: Prefix + "/projects/{projectId}/parity", Roles: callers, Task: taskReports},
	// The project's flaky tests (new with qits-4741): the request reads' roles.
	{Method: "GET", Path: Prefix + "/projects/{projectId}/flaky-tests", Roles: callers, Task: taskFlaky},
	// The parity view's actions (new with qits-3721): an add or remove
	// ticket, which every person and agent may file; and an ignore, which
	// commits an exclusion and so is a person's alone.
	{Method: "POST", Path: Prefix + "/projects/{projectId}/parity/tickets", Roles: holders, Task: taskReports},
	{Method: "POST", Path: Prefix + "/projects/{projectId}/parity/ignores", Roles: ignorers, Task: taskReports},
	// The project's step runs in execution order, and one of them (new
	// with qits-3953): the request reads' roles.
	{Method: "GET", Path: Prefix + "/projects/{projectId}/steps", Roles: callers, Task: taskQueue},
	{Method: "GET", Path: Prefix + "/projects/{projectId}/steps/{stepRunId}", Roles: callers, Task: taskQueue},
}}

// BranchDeliveriesController: where a branch stands in each repository.
var branchDeliveriesController = Table{"BranchDeliveriesController", []Route{
	// A branch's steps run to RELEASED and LIVE, which the release brings.
	{Method: "GET", Path: Prefix + "/branch-deliveries", Roles: callers, Task: taskRelease},
}}

// The release preparers (qits-4253), of every project: the step reads' roles.
var preparersTable = Table{"Preparers", []Route{
	{Method: "GET", Path: Prefix + "/preparers", Roles: callers, Task: taskPreparers},
}}
