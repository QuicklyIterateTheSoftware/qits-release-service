package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/shadow"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states this service's consumers name (qits-3669): the shadow
// run's pairs and the mirrored request behind one, as qits-landing-app's
// release pages and the qits CLI's `release-request shadow` commands read
// them, and a project's requests, as landing's component facts read them.
// The names and params are the ones their stand-ins named (landing's
// src/testing/release-golden-masters.ts, qits-3380; the CLI's
// golden-masters-stand-in/qits-release, qits-3548); the data is what this
// service itself stores in each state, written straight into its tables at
// fixed ids and instants, so every answer is the service's own.
//
// The ids are the ones the stand-ins chose, the other providers' frozen ids
// where the views meet: the Java request …0003 in repository …0002 of
// project …0001 (qits-projects), the target …0001 (qits-system). Each is a
// param of its states, so it freezes to itself.

// The states, by name.
const (
	stateGreen        = "a mirrored release request with a green build"
	stateFailed       = "a mirrored release request whose build failed"
	stateVolume       = "a mirrored release request waiting for its volume"
	stateBuilding     = "a mirrored release request building on release memory"
	stateMemory       = "a mirrored release request waiting for release memory"
	stateBlocked      = "a mirrored release request blocked by a step it cannot run"
	stateNotMirrored  = "a release request the shadow run could not mirror"
	stateNoMirror     = "no mirrored release request"
	stateRunGreen     = "a shadow run with a mirrored release request with a green build"
	stateRunEmpty     = "a shadow run with no mirrored release request"
	stateProjectFinal = "a project with a finalized release request"
)

const (
	projectID     = "00000000-0000-4000-8000-000000000001"
	repoID        = "00000000-0000-4000-8000-000000000002"
	javaRequestID = "00000000-0000-4000-8000-000000000003"
	requestID     = "00000000-0000-4000-8000-000000000011"
	openRequestID = "00000000-0000-4000-8000-000000000012"
	approvalID    = "00000000-0000-4000-8000-000000000013"
	targetID      = "00000000-0000-4000-8000-000000000001"

	projectSlug     = "contract"
	repoName        = "contract-suite-app"
	shortSlug       = "csa"
	javaQualifiedID = "contract-suite-app-rr-1"
	qualifiedID     = "csa-rr-1"
	sourceBranch    = "ticket/qits-12"

	// The fold of this service's request, its sources' heads, and the Java
	// request's fold.
	foldSHA     = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"
	mainSHA     = "0badc0de0badc0de0badc0de0badc0de0badc0de"
	sourceSHA   = "f00dfeedc0ffee00112233445566778899aabbcc"
	javaFoldSHA = "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00"
	digest      = "5e1f0c3a9d8b7e6f5a4b3c2d1e0f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c4d3e2f"

	// The step runs of the fold's worktree; failedStep is the stepRunId param.
	foldWorktree   = 11
	sourceWorktree = 12
	failedStep     = 104
)

// at is when the Java request opened and this service's fold landed; every
// other instant is an offset from it, so the times to a verdict are fixed.
var at = time.Date(2026, 12, 8, 16, 50, 0, 0, time.UTC)

// The verdicts' times after the fold (the stand-ins' numbers): the Java
// flow's green, and this service's green and red.
const (
	javaSeconds  = 500
	greenSeconds = 310
	redSeconds   = 240
)

// The failed step's stored log: the tail kept when it failed.
const failedLog = "2026-12-08T16:53:01.000000000Z > npm test\n2026-12-08T16:55:40.000000000Z Killed\n"

type params = map[string]any

// states sets the provider states up on a running service.
type states struct {
	t   *testing.T
	env *testkit.Env
	// prepare adds the recorded caller's bearer: the states of flows_test.go
	// make their rows through the service's own API, as that caller.
	prepare func(*http.Request)
}

func (s *states) handlers() map[string]func() params {
	mirrored := params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "javaRequestId": javaRequestID}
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
		stateRunGreen: func() params {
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
		stateBuilding: func() params {
			s.building(checkout.StepRunning, 2048, true)
			return mirrored
		},
		stateMemory: func() params {
			s.building(checkout.StepLeased, 4096, false)
			return mirrored
		},
		stateBlocked: func() params {
			s.blocked()
			return mirrored
		},
		stateNotMirrored: func() params {
			s.notMirrored()
			return params{"projectId": projectID, "repoId": repoID, "javaRequestId": javaRequestID}
		},
		stateNoMirror: func() params {
			return params{"projectId": projectID, "repoId": repoID}
		},
		stateRunEmpty: func() params {
			return params{}
		},
		stateProjectFinal: func() params {
			s.finalized()
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
	}
	for name, setup := range s.flows() {
		all[name] = setup
	}
	return all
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

// insertRequest stores a request with its two sources (main and the ticket
// branch the shadow run opened it with) and the shadow run as participant.
func (s *states) insertRequest(r request) {
	s.exec(`insert into repository_counter (repo_id, last_number) values ($1, $2)
		on conflict (repo_id) do update set last_number = greatest(repository_counter.last_number, excluded.last_number)`, repoID, r.number)
	s.exec(`insert into release_request (id, repo_id, project_id, project_slug, repo_name, short_slug, number, qualified_id,
		fold_branch, main_branch, state, merged_sha, detail, version, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'main', $10, $11, $12, $13, $14, $15)`,
		r.id, repoID, projectID, projectSlug, repoName, shortSlug, r.number, r.qualifiedID,
		"rel/"+r.qualifiedID+"/fold", r.state, r.mergedSHA, r.detail, r.version, r.created, r.updated)
	var mainHead, sourceHead *string
	if r.mergedSHA != nil {
		mainHead, sourceHead = ptr(mainSHA), ptr(sourceSHA)
	}
	s.exec(`insert into release_request_source (request_id, branch, priority, added_by, added_at, feature, explicit_join, head_sha)
		values ($1, 'main', $2, $3, $4, false, false, $5), ($1, $6, $2, $3, $4, true, false, $7)`,
		r.id, requests.DefaultPriority, shadow.Principal, r.created, mainHead, sourceBranch, sourceHead)
	s.exec(`insert into release_request_participant (request_id, principal) values ($1, $2)`, r.id, shadow.Principal)
	if r.mergedSHA != nil {
		heads, _ := json.Marshal([]map[string]string{{"branch": "main", "sha": mainSHA}, {"branch": sourceBranch, "sha": sourceSHA}})
		s.exec(`insert into release_request_fold (request_id, started_at, finished_at, outcome, sha, parents, heads)
			values ($1, $2, $3, 'FOLDED', $4, $5, $6)`, r.id, r.created, at, *r.mergedSHA, []string{mainSHA, sourceSHA}, string(heads))
	}
}

// pair is the shadow run's pair of the Java request with the request that
// mirrors it (release nil: the mirror could not be opened). javaVerdict is
// GREEN, RED or "" for none yet.
func (s *states) pair(javaState, javaVerdict string, release *string, detail *string) {
	var releaseQID, foldSHA, foldAt, verdictSHA, verdict, verdictAt any
	if release != nil {
		releaseQID = qualifiedID
	}
	if javaVerdict != "" {
		foldSHA, foldAt, verdictSHA, verdict, verdictAt = javaFoldSHA, at, javaFoldSHA, javaVerdict, instant(javaSeconds)
	}
	s.exec(`insert into shadow_pair (java_request_id, java_qualified_id, repo_id, repo_name, project_id, release_request_id,
		release_qualified_id, java_opened_at, java_state, java_fold_sha, java_fold_at, java_verdict, java_verdict_sha,
		java_verdict_at, detail, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $8, $8)`,
		javaRequestID, javaQualifiedID, repoID, repoName, projectID, release, releaseQID, at, javaState,
		foldSHA, foldAt, verdict, verdictSHA, verdictAt, detail)
	if javaVerdict != "" {
		s.exec(`insert into shadow_java_fold (java_request_id, sha, folded_at) values ($1, $2, $3)`, javaRequestID, javaFoldSHA, at)
	}
}

// volume stores the request's volume: held on the recorded target, or
// still commissioning after a failed hold.
func (s *states) volume(held bool) {
	if held {
		s.exec(`insert into release_volume (request_id, work_key, state, target_id, volume_name, synced_sha, attempts, due_at,
			created_at, updated_at) values ($1, $2, $3, $4, $2, $5, 0, $6, $6, $6)`,
			requestID, "rel-"+qualifiedID, checkout.VolumeHeld, targetID, foldSHA, at)
		return
	}
	s.exec(`insert into release_volume (request_id, work_key, state, attempts, detail, due_at, created_at, updated_at)
		values ($1, $2, $3, 2, $4, $5, $6, $6)`,
		requestID, "rel-"+qualifiedID, checkout.VolumeCommissioning,
		"qits-system did not hold the volume; it is asked again: no target has room for the volume", instant(60), at)
}

// worktrees stores the fold's worktree at its second move, in foldState,
// and the ticket branch's, ready.
func (s *states) worktrees(foldState string, foldDetail *string) {
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		detail, updated_at) values ($1, $2, $3, $4, $5, $4, $6, 2, 2, $6, $7, $8, $9)`,
		foldWorktree, requestID, checkout.KindFold, "rel/"+qualifiedID+"/fold", dsl.FoldWorktree, foldSHA, foldState, foldDetail, at)
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values ($1, $2, $3, $4, $5, $4, $6, 1, 1, $6, $7, $8)`,
		sourceWorktree, requestID, checkout.KindSource, sourceBranch, dsl.SourceWorktree(sourceBranch), sourceSHA, checkout.Ready, at)
}

// step is one run of a step of the fold's worktree.
type step struct {
	id, position int
	generation   int
	phase, name  string
	owner        dsl.Owner
	state        string
	memoryMB     *int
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
		var lease, target any
		var started, finished any
		if st.leased || st.placed {
			lease = fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+st.id)
		}
		if st.placed {
			target = targetID
		}
		switch st.state {
		case checkout.StepQueued, checkout.StepStarting, checkout.StepLeased, checkout.StepOwed:
		default:
			started = instant(65)
		}
		switch st.state {
		case checkout.StepSucceeded, checkout.StepFailed, checkout.StepSkipped:
			finished = instant(135)
		}
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, exit_code, oom_killed, detail, created_at, started_at, finished_at, updated_at, failure,
			log_tail, memory_mb, target_id) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14, $15, $16,
			$17, $18, $16, $19, $20, $21, $22)`,
			st.id, requestID, foldWorktree, generation, st.position, st.phase, st.name, string(st.owner), foldSHA, digest,
			st.state, lease, st.exitCode, st.oomKilled, st.detail, instant(60), started, finished, st.failure, st.logTail,
			st.memoryMB, target)
	}
}

// prepared are the steps every move of the fold runs first, done: the
// checkout and the dependencies, and the checkout of the move before.
func prepared() []step {
	return []step{
		{id: 103, position: 1, phase: string(dsl.Dependencies), name: "npm ci", owner: dsl.OwnerArchetype,
			state: checkout.StepSucceeded, memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		{id: 102, position: 0, phase: string(dsl.Checkout), name: "checkout", owner: dsl.OwnerPlatform,
			state: checkout.StepSucceeded, memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		// An earlier move's run of the same step.
		{id: 90, position: 0, generation: 1, phase: string(dsl.Checkout), name: "checkout", owner: dsl.OwnerPlatform,
			state: checkout.StepSucceeded, memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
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

// green: the mirror's build passed on its fold and nothing holds it, so it
// is READY; the Java flow's build passed too, later.
func (s *states) green() {
	s.insertRequest(folded(requests.Ready, nil))
	s.pair(requests.Pending, requests.VerdictGreen, ptr(requestID), nil)
	s.volume(true)
	s.worktrees(checkout.Ready, nil)
	s.steps(append([]step{
		{id: 105, position: 3, phase: string(dsl.Build), name: "submit reports", owner: dsl.OwnerPlatform,
			state: checkout.StepSucceeded, memoryMB: ptr(0), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
		{id: 104, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: checkout.StepSucceeded, memoryMB: ptr(2048), placed: true, exitCode: ptr(0), oomKilled: ptr(false)},
	}, prepared()...)...)
	s.gates(requests.GatePassed, "The build of {sha} passed.", requests.GatePassed, "No approval is required.")
	s.verdict(requests.VerdictGreen, greenSeconds, nil, nil, nil)
}

// failed: the kernel stopped the mirror's npm test for its memory, so its
// build is red and the request REJECTED; the Java flow's build passed.
func (s *states) failed() {
	stepDetail := "The kernel stopped the step: it used more than 2048 MB."
	verdictDetail := "build/npm test failed: " + stepDetail
	buildDetail := "The build of {sha} failed (" + checkout.FailMemory + "): " + verdictDetail
	s.insertRequest(folded(requests.Rejected, ptr(strings.ReplaceAll(buildDetail, "{sha}", foldSHA[:10]))))
	s.pair(requests.Pending, requests.VerdictGreen, ptr(requestID), nil)
	s.volume(true)
	s.worktrees(checkout.Failed, ptr(verdictDetail))
	s.steps(append([]step{
		{id: failedStep, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: checkout.StepFailed, memoryMB: ptr(2048), placed: true, exitCode: ptr(137), oomKilled: ptr(true),
			failure: ptr(checkout.FailMemory), detail: ptr(stepDetail), logTail: ptr(failedLog)},
	}, prepared()...)...)
	s.gates(requests.GateFailed, buildDetail, requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictRed, redSeconds, ptr(checkout.FailMemory), ptr(failedStep), ptr(verdictDetail))
}

// waitingForVolume: the mirror is open, its first fold not made yet, and
// qits-system has not held its volume: no worktree, no step, no verdict.
func (s *states) waitingForVolume() {
	s.insertRequest(request{id: requestID, qualifiedID: qualifiedID, number: 1, state: requests.Pending,
		created: at, updated: at})
	s.pair(requests.Pending, "", ptr(requestID), nil)
	s.volume(false)
}

// building: the mirror's npm test asked for release memory: RUNNING on its
// lease, or LEASED while its lease waits at qits-system for a target with
// room for it.
func (s *states) building(state string, memoryMB int, placed bool) {
	s.insertRequest(folded(requests.Folded, ptr("Building "+foldSHA[:10]+".")))
	s.pair(requests.Pending, "", ptr(requestID), nil)
	s.volume(true)
	s.worktrees(checkout.InBuild, nil)
	steps := []step{
		{id: 104, position: 2, phase: string(dsl.Build), name: "npm test", owner: dsl.OwnerArchetype,
			state: state, memoryMB: ptr(memoryMB), leased: true, placed: placed},
	}
	if state == checkout.StepRunning {
		steps = append([]step{{id: 105, position: 3, phase: string(dsl.Build), name: "submit reports", owner: dsl.OwnerPlatform,
			state: checkout.StepQueued}}, steps...)
	}
	s.steps(append(steps, prepared()...)...)
	s.gates(requests.GatePending, "Building {sha}.", requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictRunning, 120, nil, nil, nil)
}

// blocked: the mirror's build reached a step a build step cannot run yet
// (an image build), which is OWED; the Java flow's build passed.
func (s *states) blocked() {
	stepDetail := "Building images needs BuildKit and a credential, which a build step does not get yet."
	verdictDetail := "build/build image: " + stepDetail
	s.insertRequest(folded(requests.Folded, ptr("The build of "+foldSHA[:10]+" is blocked: "+verdictDetail)))
	s.pair(requests.Pending, requests.VerdictGreen, ptr(requestID), nil)
	s.volume(true)
	s.worktrees(checkout.Ready, nil)
	s.steps(append([]step{
		{id: 104, position: 2, phase: string(dsl.Build), name: "build image", owner: dsl.OwnerArchetype,
			state: checkout.StepOwed, failure: ptr(checkout.FailBuildkit), detail: ptr(stepDetail)},
	}, prepared()...)...)
	s.gates(requests.GatePending, "The build of {sha} is blocked: "+verdictDetail, requests.GatePending, waitsForGates)
	s.verdict(requests.VerdictBlocked, 140, ptr(checkout.FailBuildkit), ptr(104), ptr(verdictDetail))
}

// notMirrored: the repository has no short slug, so the shadow run could
// not open a mirror; the pair keeps the refusal.
func (s *states) notMirrored() {
	detail := "open with " + sourceBranch + ": 409 Repository " + repoName + " has no short slug yet, so its requests have no name. " +
		"Set one in the githost (PUT /githost/api/repository-records/" + repoID + "/short-slug), then ask again."
	s.pair(requests.Pending, "", nil, &detail)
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

// endedLeases is qits-system once the steps' leases ended: no log page, so
// a step's log is the tail it stored.
type endedLeases struct{ system.System }

func (endedLeases) LogPage(context.Context, string, string) (system.LogPage, error) {
	return system.LogPage{}, system.ErrNoLog
}
