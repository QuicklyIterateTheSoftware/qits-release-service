package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states this service's consumers name (qits-3669): release
// requests in each build state (green, failed, volume, building, memory,
// blocked), and a project's requests, as landing's pages and the qits CLI
// read them. The data is what this service itself stores in each state,
// written straight into its tables at fixed ids and instants, so every
// answer is the service's own.
//
// The ids are the other providers' frozen ids where the views meet:
// repository …0002 of project …0001 (qits-projects), target …0001
// (qits-system). Each is a param of its states, so it freezes to itself.

// The states, by name.
const (
	stateGreen        = "a mirrored release request with a green build"
	stateFailed       = "a mirrored release request whose build failed"
	stateVolume       = "a mirrored release request waiting for its volume"
	stateBuilding     = "a mirrored release request building on release memory"
	stateAutomation   = "a mirrored release request whose automation runs"
	stateMemory       = "a mirrored release request waiting for release memory"
	stateBlocked      = "a mirrored release request blocked by a step it cannot run"
	stateProjectFinal = "a project with a finalized release request"
	// The requests an agent takes part in (qits-5254): the two of
	// stateProjectFinal, beside a third that it has no part in.
	stateAgents = "a project with release requests an agent takes part in"
	// The same, beside a request of a second project that it takes part in
	// (qits-5418).
	stateAgentAcross = "release requests of two projects an agent takes part in"
	// The requests of two projects a person takes part in, by qits-idp user UUID.
	stateParticipantAcross = "release requests of two projects a person takes part in"
	// The released request qits-deployments' held deploy issue pass reads
	// by its qualified id (qits-3875).
	stateHeld = "a released request whose deploy is held for a ticket"
)

const (
	projectID     = "00000000-0000-4000-8000-000000000001"
	repoID        = "00000000-0000-4000-8000-000000000002"
	requestID     = "00000000-0000-4000-8000-000000000011"
	openRequestID = "00000000-0000-4000-8000-000000000012"
	approvalID    = "00000000-0000-4000-8000-000000000013"
	targetID      = "00000000-0000-4000-8000-000000000001"

	otherRequestID = "00000000-0000-4000-8000-000000000014"
	agentID        = "00000000-0000-4000-8000-000000000015"

	projectSlug  = "contract"
	repoName     = "contract-suite-app"
	shortSlug    = "csa"
	qualifiedID  = "csa-rr-1"
	sourceBranch = "ticket/qits-12"
	// sourcePath is where a version before qits-5504 put that branch's worktree.
	sourcePath = "/workspace/src/ticket-qits-12-1fda04bd"

	// The fold of this service's request and its sources' heads.
	foldSHA   = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	mainSHA   = "0badc0de0badc0de0badc0de0badc0de0badc0de"
	sourceSHA = "f00dfeedc0ffee00112233445566778899aabbcc"
	digest    = "5e1f0c3a9d8b7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f"

	// The step runs of the fold's worktree; failedStep is the stepRunId param.
	foldWorktree       = 11
	sourceWorktree     = 12
	automationWorktree = 13
	failedStep         = 104
)

// at is when this service's fold landed; every other instant is an offset
// from it, so the times to a verdict are fixed.
var at = time.Date(2026, 12, 8, 16, 50, 0, 0, time.UTC)

// The verdicts' times after the fold: green and red.
const (
	greenSeconds = 310
	redSeconds   = 240
)

// The failed step's stored log: the tail kept when it failed.
const failedLog = "2026-12-08T16:53:01.000000000Z > npm test\n2026-12-08T16:55:40.000000000Z Killed\n"

type params = map[string]any

// states sets the provider states up on a running service.
type states struct {
	t   testing.TB
	env *testkit.Env
	// prepare adds the recorded caller's bearer: the states of flows_test.go
	// make their rows through the service's own API, as that caller.
	prepare func(*http.Request)
	// caller, when set, is the bearer the state's request is asked with
	// instead of the recorded person's: an agent's (parity_states_test.go).
	caller string
}

func (s *states) handlers() map[string]func() params {
	mirrored := params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
	with := func(p params, more params) params {
		out := params{}
		for k, v := range p {
			out[k] = v
		}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	all := map[string]func() params{
		stateGreen: func() params {
			s.green()
			return mirrored
		},
		stateFailed: func() params {
			s.failed()
			return with(mirrored, params{"stepRunId": fmt.Sprint(failedStep)})
		},
		stateVolume: func() params {
			s.waitingForVolume()
			return mirrored
		},
		// The release memory states also hold landing's request page read,
		// getProjectReleaseRequest by the qualified id, with its placement
		// (qits-3961).
		stateBuilding: func() params {
			s.building(apigen.ReleaseStepStateRunning.String(), 2048, true)
			return with(mirrored, params{"qualifiedId": qualifiedID})
		},
		stateAutomation: func() params {
			s.automation()
			return with(mirrored, params{"qualifiedId": qualifiedID})
		},
		stateMemory: func() params {
			s.building(apigen.ReleaseStepStateLeased.String(), 4096, false)
			return with(mirrored, params{"qualifiedId": qualifiedID})
		},
		stateBlocked: func() params {
			s.blocked()
			return mirrored
		},
		stateProjectFinal: func() params {
			s.finalized()
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
		stateAgents: func() params {
			s.finalized()
			s.insertRequest(request{id: otherRequestID, qualifiedID: shortSlug + "-rr-3", number: 3, state: requests.Withdrawn, created: at, updated: at})
			s.exec(`insert into release_request_participant (request_id, principal, agent_id) values ($1, $3, $4), ($2, $3, $4)`,
				requestID, openRequestID, "tok-workspace-agent-"+agentID[:18]+"-sHaoh_5sgQq4iNj6TLG3lg", agentID)
			return params{"projectId": projectID, "agentId": agentID}
		},
		stateAgentAcross: func() params {
			s.finalized()
			other := repoRow{id: "00000000-0000-4000-8000-000000000022", name: "second-service", slug: "sec"}
			s.insertRequestOf(other, request{id: otherRequestID, qualifiedID: "sec-rr-1", number: 1, state: requests.Withdrawn, created: at, updated: at})
			s.exec(`update release_request set project_id = $2, project_slug = 'second' where id = $1`, otherRequestID, "00000000-0000-4000-8000-000000000021")
			s.exec(`insert into release_request_participant (request_id, principal, agent_id) values ($1, $3, $4), ($2, $3, $4)`,
				openRequestID, otherRequestID, "tok-workspace-agent-"+agentID[:18]+"-sHaoh_5sgQq4iNj6TLG3lg", agentID)
			return params{"agentId": agentID}
		},
		stateParticipantAcross: func() params {
			const personID = "00000000-0000-4000-8000-0000000000aa"
			s.finalized()
			other := repoRow{id: "00000000-0000-4000-8000-000000000022", name: "second-service", slug: "sec"}
			s.insertRequestOf(other, request{id: otherRequestID, qualifiedID: "sec-rr-1", number: 1, state: requests.Withdrawn, created: at, updated: at})
			s.exec(`update release_request set project_id = $2, project_slug = 'second' where id = $1`, otherRequestID, "00000000-0000-4000-8000-000000000021")
			s.exec(`insert into release_request_participant (request_id, principal, agent_id) values ($1, $3, null), ($2, $3, null)`,
				openRequestID, otherRequestID, personID)
			return params{"participant": personID}
		},
		stateHeld: func() params {
			s.held()
			return params{"projectId": projectID, "repoId": repoID, "requestId": qualifiedID}
		},
	}
	for name, setup := range s.flows() {
		all[name] = setup
	}
	for name, setup := range s.queueStates() {
		all[name] = setup
	}
	for name, setup := range s.signingKeyStates() {
		all[name] = setup
	}
	for name, setup := range s.imageBuilderStates() {
		all[name] = setup
	}
	for name, setup := range s.placementNodesStates() {
		all[name] = setup
	}
	for name, setup := range s.flakyStates() {
		all[name] = setup
	}
	for name, setup := range s.parityStates() {
		all[name] = setup
	}
	for name, setup := range s.stepReportStates() {
		all[name] = setup
	}
	for name, setup := range s.usageStates() {
		all[name] = setup
	}
	for name, setup := range s.contractChangeStates() {
		all[name] = setup
	}
	for name, setup := range s.testCountStates() {
		all[name] = setup
	}
	for name, setup := range all {
		all[name] = func() params { return s.named(setup()) }
	}
	return all
}

// named adds qualifiedId, the readable id of the state's request, to p: a
// consumer's pact names the request by it (qits-4926). A state without a
// request, or whose request is not there, has none.
func (s *states) named(p params) params {
	id, ok := p["requestId"].(string)
	if !ok {
		return p
	}
	var qualified string
	err := s.env.Deps.DB.QueryRow(context.Background(), `select qualified_id from release_request where $1 in (id, qualified_id)`, id).Scan(&qualified)
	if errors.Is(err, pgx.ErrNoRows) {
		return p
	}
	if err != nil {
		s.t.Fatal(err)
	}
	p = maps.Clone(p)
	p["qualifiedId"] = qualified
	return p
}

// reset empties every table, so each state starts from nothing and its
// fixed ids are free again. The test's githost keeps its repositories: a
// state that reads it puts the repository there afresh (flows_test.go).
func (s *states) reset() {
	s.t.Helper()
	// Only the bump's state reads its fold's automations, and only the
	// upstream-held state wires a downstream graph.
	s.env.Deps.Requests.Automations = nil
	s.env.Deps.Requests.Downstream = nil
	// Only the bump's state fixes the githost's answers.
	for _, read := range []string{testkit.ReadChanges, testkit.ReadDiff} {
		s.env.Githost.Answer(read, 0, nil)
	}
	s.env.Githost.ChangesPage(0)
	// Only the parity states file tickets and write commits, and only one
	// asks as another caller.
	s.env.Deps.Requests.Work = nil
	s.env.Deps.Requests.Releases = nil
	s.caller = ""
	// Only the scenarios release, announce a stall and ask the platform's
	// wrapper what its desk approves (scenarios_test.go).
	rs := s.env.Deps.Requests
	rs.Publish, rs.Clock = nil, nil
	rs.StallPending, rs.StallReady, rs.StallReleased = 0, 0, 0
	s.env.Githost.RemoveRepository(platformRepoID)
	// The reader keeps the nodes' answers a few seconds by a clock that
	// stands still here: each state reads its own.
	s.useQueueClock()
	ctx := context.Background()
	rows, err := s.env.Deps.DB.Query(ctx, "select tablename from pg_tables where schemaname = current_schema() and tablename <> 'schema_migrations'")
	if err != nil {
		s.t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			s.t.Fatal(err)
		}
		tables = append(tables, name)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		s.t.Fatal(err)
	}
	if len(tables) > 0 {
		s.exec("truncate " + strings.Join(tables, ", ") + " restart identity cascade")
	}
}

func (s *states) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.env.Deps.DB.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatalf("contracts: setting a provider state up: %v\n%s", err, sql)
	}
}

func instant(seconds int) time.Time { return at.Add(time.Duration(seconds) * time.Second) }

// request is one request of the repository as the service stores it.
type request struct {
	id, qualifiedID, state string
	number                 int
	mergedSHA, detail      *string
	version                *string
	created, updated       time.Time
}

func ptr[T any](v T) *T { return &v }

// repoRow is a repository of the project, as a request names it.
type repoRow struct{ id, name, slug string }

// insertRequest stores a request of the repository with its two sources
// (main and the ticket branch) and person as participant.
func (s *states) insertRequest(r request) {
	s.insertRequestOf(repoRow{id: repoID, name: repoName, slug: shortSlug}, r)
}

// insertRequestOf is insertRequest for a request of repo.
func (s *states) insertRequestOf(repo repoRow, r request) {
	s.exec(`insert into repository_counter (repo_id, last_number) values ($1, $2)
		on conflict (repo_id) do update set last_number = greatest(repository_counter.last_number, excluded.last_number)`, repo.id, r.number)
	s.exec(`insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
		fold_branch, main_branch, state, merged_sha, detail, version, created_at, updated_at, attempt_started_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'main', $10, $11, $12, $13, $14, $15, $14)`,
		r.id, repo.id, projectID, projectSlug, repo.name, repo.slug, r.number, r.qualifiedID,
		"rel/"+r.qualifiedID+"/fold", r.state, r.mergedSHA, r.detail, r.version, r.created, r.updated)
	var mainHead, sourceHead *string
	if r.mergedSHA != nil {
		mainHead, sourceHead = ptr(mainSHA), ptr(sourceSHA)
	}
	s.exec(`insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join, head_sha)
		values ($1, 'main', $2, $3, $4, false, false, $5), ($1, $6, $2, $3, $4, true, false, $7)`,
		r.id, requests.DefaultPriority, person, r.created, mainHead, sourceBranch, sourceHead)
	s.exec(`insert into release_request_participant (request_id, principal) values ($1, $2)`, r.id, person)
	if r.mergedSHA != nil {
		heads, _ := json.Marshal([]map[string]string{{"branch": "main", "sha": mainSHA}, {"branch": sourceBranch, "sha": sourceSHA}})
		s.exec(`insert into release_request_fold (request_id, started_at, finished_at, outcome, sha, parents, heads)
			values ($1, $2, $3, 'FOLDED', $4, $5, $6)`, r.id, r.created, at, *r.mergedSHA, []string{mainSHA, sourceSHA}, string(heads))
	}
}

// volume stores the request's volume: held on the recorded target, or
// still commissioning after a failed hold.
func (s *states) volume(held bool) {
	if held {
		s.exec(`insert into release_volume (request_id, work_key, state, target_id, volume_name, synced_sha, attempts, due_at,
			created_at, updated_at) values ($1, $2, $3, $4, $2, $5, 0, $6, $6, $6)`,
			requestID, "rel-"+qualifiedID, apigen.ReleaseVolumeStateHeld.String(), targetID, foldSHA, at)
		return
	}
	s.exec(`insert into release_volume (request_id, work_key, state, attempts, detail, due_at, created_at, updated_at)
		values ($1, $2, $3, 2, $4, $5, $6, $6)`,
		requestID, "rel-"+qualifiedID, apigen.ReleaseVolumeStateCommissioning.String(),
		"qits-system did not hold the volume; it is asked again: no target has room for the volume", instant(60), at)
}

// worktrees stores the fold's worktree at its second move, in foldState,
// and the ticket branch's, ready.
func (s *states) worktrees(foldState string, foldDetail *string) {
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		detail, updated_at) values ($1, $2, $3, $4, $5, $4, $6, 2, 2, $6, $7, $8, $9)`,
		foldWorktree, requestID, apigen.ReleaseWorktreeKindFold.String(), "rel/"+qualifiedID+"/fold", dsl.FoldWorktree, foldSHA, foldState, foldDetail, at)
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values ($1, $2, $3, $4, $5, $4, $6, 1, 1, $6, $7, $8)`,
		sourceWorktree, requestID, apigen.ReleaseWorktreeKindSource.String(), sourceBranch, sourcePath, sourceSHA, checkout.Ready, at)
}

// step is one run of a step of the fold's worktree.
type step struct {
	id, position int
	generation   int
	// worktree is the fold's when it is 0.
	worktree    int
	phase, name string
	owner       dsl.Owner
	state       string
	memoryMB    *int
	// leased: the step holds a lease at qits-system; placed: on a target.
	leased, placed bool
	exitCode       *int
	oomKilled      *bool
	failure        *string
	detail         *string
	logTail        *string
}

func (s *states) steps(steps ...step) {
	for _, st := range steps {
		generation := st.generation
		if generation == 0 {
			generation = 2
		}
		worktree := st.worktree
		if worktree == 0 {
			worktree = foldWorktree
		}
		var lease, target any
		var started, finished any
		if st.leased || st.placed {
			lease = fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+st.id)
		}
		if st.placed {
			target = targetID
		}
		switch st.state {
		case apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateStarting.String(), apigen.ReleaseStepStateLeased.String(), apigen.ReleaseStepStateOwed.String():
		default:
			started = instant(65)
		}
		switch st.state {
		case apigen.ReleaseStepStateSucceeded.String(), apigen.ReleaseStepStateFailed.String(), apigen.ReleaseStepStateSkipped.String():
			finished = instant(135)
		}
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, exit_code, oom_killed, detail, created_at, started_at, finished_at, updated_at, failure,
			log_tail, memory_mb, target_id) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14, $15, $16,
			$17, $18, $16, $19, $20, $21, $22)`,
			st.id, requestID, worktree, generation, st.position, st.phase, st.name, string(st.owner), foldSHA, digest,
			st.state, lease, st.exitCode, st.oomKilled, st.detail, instant(60), started, finished, st.failure, st.logTail,
			st.memoryMB, target)
	}
}

// prepared are the steps every move of the fold runs first, done: the
// checkout and the dependencies, and the checkout of the move before.
func prepared() []step {
	return []step{
		{id: 103, position: 1, phase: string(dsl.Dependencies), name: "npm ci", owner: dsl.OwnerArchetype,
			state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		{id: 102, position: 0, phase: string(dsl.Checkout), name: "checkout", owner: dsl.OwnerPlatform,
			state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		// An earlier move's run of the same step.
		{id: 90, position: 0, generation: 1, phase: string(dsl.Checkout), name: "checkout", owner: dsl.OwnerPlatform,
			state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
	}
}

// gates stores the fold's four gates, as the evaluation stores them.
func (s *states) gates(build, buildDetail, approval, approvalDetail string) {
	short := foldSHA[:10]
	rows := []struct{ kind, state, detail string }{
		{requests.KindAutomations, requests.GatePassed, "No automation is owed on this fold."},
		{requests.KindUpstream, requests.GatePassed, "No upstream release is in flight."},
		{requests.KindBuild, build, strings.ReplaceAll(buildDetail, "{sha}", short)},
		{requests.KindApproval, approval, approvalDetail},
	}
	for _, g := range rows {
		s.exec(`insert into release_gate (request_id, sha, kind, state, detail, updated_at) values ($1, $2, $3, $4, $5, $6)`,
			requestID, foldSHA, g.kind, g.state, g.detail, at)
	}
}

// verdict stores the build verdict of the fold, decided seconds after it.
func (s *states) verdict(state string, seconds int, reason *string, stepRunID *int, detail *string) {
	s.exec(`insert into release_build_verdict (request_id, sha, state, reason, step_run_id, detail, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8)`, requestID, foldSHA, state, reason, stepRunID, detail, at, instant(seconds))
}

// folded is the mirror at its fold, in state.
func folded(state string, detail *string) request {
	return request{id: requestID, qualifiedID: qualifiedID, number: 1, state: state, mergedSHA: ptr(foldSHA), detail: detail,
		created: instant(-60), updated: at}
}

const waitsForGates = "Waits for the gates before it."

// green: the request's build passed on its fold and nothing holds it, so it
// is READY.
func (s *states) green() {
	s.insertRequest(folded(requests.Ready, nil))
	s.volume(true)
	s.worktrees(checkout.Ready, nil)
	s.steps(append([]step{
		{id: 105, position: 3, phase: string(dsl.Build), name: "submit reports", owner: dsl.OwnerPlatform,
			state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		{id: 104, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(2048), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
	}, prepared()...)...)
	s.gates(requests.GatePassed, "The build of {sha} passed.", requests.GatePassed, "No approval is required.")
	s.verdict(requests.VerdictGreen, greenSeconds, nil, nil, nil)
}

// failed: the kernel stopped npm test for its memory, so its build is red
// and the request REJECTED.
func (s *states) failed() {
	stepDetail := "The kernel stopped the step: it used more than 2048 MB."
	verdictDetail := "build/npm test failed: " + stepDetail
	buildDetail := "The build of {sha} failed (" + checkout.FailMemory + "): " + verdictDetail
	s.insertRequest(folded(requests.Rejected, ptr(strings.ReplaceAll(buildDetail, "{sha}", foldSHA[:10]))))
	s.volume(true)
	s.worktrees(checkout.Failed, ptr(verdictDetail))
	s.steps(append([]step{
		{id: failedStep, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: apigen.ReleaseStepStateFailed.String(), memoryMB: ptr(2048), placed: true, exitCode: ptr(137), oomKilled: ptr(true),
			failure: ptr(checkout.FailMemory), detail: ptr(stepDetail), logTail: ptr(failedLog)},
	}, prepared()...)...)
	s.gates(requests.GateFailed, buildDetail, requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictRed, redSeconds, ptr(checkout.FailMemory), ptr(failedStep), ptr(verdictDetail))
}

// waitingForVolume: the request is open, its first fold not made yet, and
// qits-system has not held its volume: no worktree, no step, no verdict.
func (s *states) waitingForVolume() {
	s.insertRequest(request{id: requestID, qualifiedID: qualifiedID, number: 1, state: requests.Pending,
		created: at, updated: at})
	s.volume(false)
}

// building: npm test asked for release memory: RUNNING on its lease, or
// LEASED while its lease waits at qits-system for a target with room for it.
func (s *states) building(state string, memoryMB int, placed bool) {
	s.insertRequest(folded(requests.Folded, ptr("Building "+foldSHA[:10]+".")))
	s.volume(true)
	s.worktrees(checkout.InBuild, nil)
	steps := []step{
		{id: 104, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: state, memoryMB: ptr(memoryMB), leased: true, placed: placed},
	}
	if state == apigen.ReleaseStepStateRunning.String() {
		steps = append([]step{{id: 105, position: 3, phase: string(dsl.Build), name: "submit reports", owner: dsl.OwnerPlatform,
			state: apigen.ReleaseStepStateQueued.String()}}, steps...)
	}
	s.steps(append(steps, prepared()...)...)
	s.gates(requests.GatePending, "Building {sha}.", requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictRunning, 120, nil, nil, nil)
}

// automation: an automation of the fold runs in its own worktree, and the
// fold's build waits for it (qits-5146).
func (s *states) automation() {
	const kind = "screenshot-baselines"
	waiting := "Waiting for: " + kind + "."
	branch := "rel/" + qualifiedID + "/auto/" + kind
	s.insertRequest(folded(requests.Folded, ptr(waiting)))
	s.volume(true)
	s.worktrees(checkout.InBuild, nil)
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values ($1, $2, $3, $4, $5, $6, $7, 1, 1, $7, $8, $9)`,
		automationWorktree, requestID, apigen.ReleaseWorktreeKindAutomation.String(), kind, dsl.AutomationWorktree(kind), branch, foldSHA, checkout.InAutomation, at)
	s.steps(append([]step{
		{id: 104, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype, state: apigen.ReleaseStepStateQueued.String(), memoryMB: ptr(2048)},
		{id: 108, position: 2, generation: 1, worktree: automationWorktree, phase: string(dsl.Automation), name: "publish " + kind,
			owner: dsl.OwnerPlatform, state: apigen.ReleaseStepStateQueued.String()},
		{id: 107, position: 1, generation: 1, worktree: automationWorktree, phase: string(dsl.Automation), name: "run " + kind,
			owner: dsl.OwnerPlatform, state: apigen.ReleaseStepStateRunning.String(), memoryMB: ptr(6000), leased: true, placed: true},
		{id: 106, position: 0, generation: 1, worktree: automationWorktree, phase: string(dsl.Checkout), name: "checkout",
			owner: dsl.OwnerPlatform, state: apigen.ReleaseStepStateSucceeded.String(), memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
	}, prepared()...)...)
	s.gates(requests.GatePending, "Waiting for the build of {sha} to start.", requests.GatePending, waitsForGates)
	s.exec(`update release_gate set state = $1, detail = $2 where request_id = $3 and kind = $4`,
		requests.GatePending, waiting, requestID, requests.KindAutomations)
}

// blocked: the build reached a step a build step cannot run yet (an image
// build), which is OWED.
func (s *states) blocked() {
	stepDetail := "Building images needs BuildKit and a credential, which a build step does not get yet."
	verdictDetail := "build/build image: " + stepDetail
	s.insertRequest(folded(requests.Folded, ptr("The build of "+foldSHA[:10]+" is blocked: "+verdictDetail)))
	s.volume(true)
	s.worktrees(checkout.Ready, nil)
	s.steps(append([]step{
		{id: 104, position: 2, phase: string(dsl.Build), name: "build image", owner: dsl.OwnerArchetype,
			state: apigen.ReleaseStepStateOwed.String(), failure: ptr(checkout.FailBuildkit), detail: ptr(stepDetail)},
	}, prepared()...)...)
	s.gates(requests.GatePending, "The build of {sha} is blocked: "+verdictDetail, requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictBlocked, 140, ptr(checkout.FailBuildkit), ptr(104), ptr(verdictDetail))
}

// finalized: the project's repository has a FINALIZED request, opened at
// 10:00, its build green at 10:10, approved at 10:40 and on main at 11:00,
// released as 2026.1209.104500; and an open one, not folded yet.
func (s *states) finalized() {
	day := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	minutes := func(n int) time.Time { return day.Add(time.Duration(n) * time.Minute) }
	version := "2026.1209.104500"
	s.insertRequest(request{id: requestID, qualifiedID: qualifiedID, number: 1, state: requests.Finalized, mergedSHA: ptr(foldSHA),
		version: &version, created: day, updated: minutes(60)})
	s.insertRequest(request{id: openRequestID, qualifiedID: shortSlug + "-rr-2", number: 2, state: requests.Pending,
		created: minutes(120), updated: minutes(120)})
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		requestID, foldSHA, requests.VerdictGreen, minutes(1), minutes(10))
	s.exec(`insert into release_approval_requirement (request_id, sha, requirement_id, position, reason, admits, excludes_authors, detail)
		values ($1, $2, 'person', 0, 'A person approves every release of this repository.', $3, false, $4)`,
		requestID, foldSHA, []string{"qits:admin", "qits:admin-agent"}, []string{})
	s.exec(`insert into release_approval_reading (request_id, sha, read_at) values ($1, $2, $3)`, requestID, foldSHA, minutes(10))
	s.exec(`insert into release_approval (id, request_id, merged_sha, decision, actor, roles, decided_at)
		values ($1, $2, $3, $4, 'a-person', $5, $6)`, approvalID, requestID, foldSHA, requests.DecisionApproved,
		[]string{"qits:admin"}, minutes(40))
	for kind, detail := range map[string]string{
		requests.KindAutomations: "No automation is owed on this fold.",
		requests.KindUpstream:    "No upstream release is in flight.",
		requests.KindBuild:       "The build of " + foldSHA[:10] + " passed.",
		requests.KindApproval:    "Approved by a-person.",
	} {
		s.exec(`insert into release_gate (request_id, sha, kind, state, detail, updated_at) values ($1, $2, $3, $4, $5, $6)`,
			requestID, foldSHA, kind, requests.GatePassed, detail, minutes(40))
	}
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at,
		publish_state, deploy_state, merged_sha, merged_at, application, created_at, updated_at)
		values ($1, $2, $9, $10, $3, $3, '{}', 1, $4, $5, $11, $11, $4, $6, $7, $8, $6)`,
		requestID, foldSHA, version, mainSHA, minutes(45), minutes(60), repoName, minutes(41),
		requests.ModeReal, requests.StageFinalized, requests.PhasePassed)
}

// heldReason is the reason the deploy of stateHeld was held with.
const heldReason = "Hold it until qits-12 is verified on dev."

// held: the request carrying ticket/qits-12 (a branch naming work item
// qits-12) was held for its deploy by a-person before it released, then
// released as 2026.1208.170000: tagged and published, its deploy waiting.
func (s *states) held() {
	version := "2026.1208.170000"
	s.insertRequest(request{id: requestID, qualifiedID: qualifiedID, number: 1, state: requests.Released, mergedSHA: ptr(foldSHA),
		version: &version, created: instant(-60), updated: instant(600)})
	s.exec(`update release_request set deploy_hold = true, deploy_hold_by = $2, deploy_hold_at = $3, deploy_hold_reason = $4 where id = $1`,
		requestID, person, instant(30), heldReason)
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		requestID, foldSHA, requests.VerdictGreen, at, instant(greenSeconds))
	for kind, detail := range map[string]string{
		requests.KindAutomations: "No automation is owed on this fold.",
		requests.KindUpstream:    "No upstream release is in flight.",
		requests.KindBuild:       "The build of " + foldSHA[:10] + " passed.",
		requests.KindApproval:    "No approval is required.",
	} {
		s.exec(`insert into release_gate (request_id, sha, kind, state, detail, updated_at) values ($1, $2, $3, $4, $5, $6)`,
			requestID, foldSHA, kind, requests.GatePassed, detail, instant(greenSeconds))
	}
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at,
		publish_state, deploy_state, application, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5, '{}', 1, $6, $7, $8, $9, $10, $11, $12)`,
		requestID, foldSHA, requests.ModeReal, requests.StageDeploying, version, mainSHA, instant(400),
		requests.PhasePassed, requests.PhasePending, repoName, instant(320), instant(600))
}

// endedLeases are the containers once the steps ended: no log page, so
// a step's log is the tail it stored.
type endedLeases struct{ system.System }

func (endedLeases) LogPage(context.Context, string, string) (system.LogPage, error) {
	return system.LogPage{}, system.ErrNoLog
}
