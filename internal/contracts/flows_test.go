package contracts_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states of the rest of the API (qits-3669): a request's
// whole life, from the branch it is opened with to its review threads, its
// approval and its automations, and the refusals of an unknown request.
// A request is made the way the service makes it, through its own API
// against the test's githost (testkit.Githost) as the recorded caller, so
// the rows are the ones the service writes; only what another component
// decides (a build's verdict, an automation's run) is written straight into
// its table. The pipeline runner's build extends states_test.go's green
// build. The repository is the one of states_test.go: …0002 in project
// …0001, named contract-suite-app, csa.

// The states, by name.
const (
	stateBranch   = "a repository with a branch to release"
	stateNoSlug   = "a repository without a short slug"
	stateOpen     = "a folded release request with two branches"
	stateApproval = "a release request waiting for approval by a person"
	stateThread   = "a release request with a review thread"
	stateResolved = "a release request with a resolved review thread"
	stateBump     = "a release request carrying a dependency bump"
	// The branch a dependency bump pushed, not asked for yet: the state of
	// qits-maintenance's ask, with its priority and changes (qits-3875).
	stateBumpBranch = "a repository with a dependency bump to release"
	// A folded request nobody has asked for a memory limit yet: the state of
	// qits-maintenance's ask for the memory-limit kind (qits-3831).
	stateMemoryLimit = "a release request not yet asked for a memory limit"
	// memoryLimitID is the memory-limit automation of that request's fold.
	memoryLimitID     = "00000000-0000-4000-8000-000000000022"
	bumpBranch        = "maintenance/bump-qits-integrations"
	stateMissing      = "no release request with the given id"
	stateNoDelivery   = "a branch with no delivery"
	stateUpstreamHeld = "a release request held by an upstream request"
	// The same request with its gates read: its upstream gate PENDING,
	// listing the upstream request as its one check (qits-3942).
	stateUpstreamWaiting = "a release request waiting for an upstream request"
	statePipeline        = "a release request whose build ran as a pipeline"
	// The pipeline's request folded again after its release failed
	// (qits-3929): its builds by fold.
	stateRefolded = "a release request folded again after its release failed"
	// earlierSHA is stateRefolded's earlier fold.
	earlierSHA        = "b2c3d4e5f60718293a4b5c6d7e8f9012345678a1"
	upstreamRepoID    = "00000000-0000-4000-8000-000000000004"
	upstreamRepoName  = "contract-suite-lib"
	upstreamShortSlug = "csl"
	person            = "a-person"
	branchA, branchB  = sourceBranch, "ticket/qits-13"
	branchC           = "ticket/qits-14"
	// missingID names no request: the refusals' id.
	missingID = "00000000-0000-4000-8000-000000000099"
	// automationID is the failed automation of the bump's fold.
	automationID = "00000000-0000-4000-8000-000000000021"
	// threadFile is the file on main a review thread is anchored to.
	threadFile = "src/app.go"
)

func (s *states) flows() map[string]func() params {
	repo := params{"projectId": projectID, "repoId": repoID}
	return map[string]func() params{
		stateBranch: func() params {
			s.repository(shortSlug)
			s.env.Githost.Push(repoID, branchA)
			return repo
		},
		stateNoSlug: func() params {
			s.repository("")
			s.env.Githost.Push(repoID, branchA)
			return repo
		},
		stateOpen: func() params {
			id, sha := s.opened(branchA, branchB)
			s.env.Githost.Push(repoID, branchC)
			return params{"projectId": projectID, "repoId": repoID, "requestId": id, "qualifiedId": qualifiedID, "mergedSha": sha, "branch": branchA}
		},
		stateApproval: func() params {
			s.repository(shortSlug)
			s.env.Githost.SetFile(repoID, ".config/qits/release-requests.yml", "manual-review: true\n")
			id, sha := s.open(branchA)
			s.passed(id, sha)
			return params{"projectId": projectID, "repoId": repoID, "requestId": id, "mergedSha": sha}
		},
		stateThread: s.thread,
		// The thread of stateThread, resolved by its starter: the state a
		// thread is opened again in (qits-3716).
		stateResolved: func() params {
			p := s.thread()
			s.call("PUT", requestPath(p["requestId"].(string))+"/threads/"+p["threadId"].(string)+"/resolved", `{"resolved":true}`)
			return p
		},
		stateBump: func() params {
			s.repository(shortSlug)
			s.env.Deps.Requests.Automations = requests.StoredAutomations{Service: s.env.Deps.Requests}
			s.env.Githost.Push(repoID, bumpBranch)
			asked := s.call("POST", requestPath(""), `{"branch":"`+bumpBranch+`","changes":[{"ecosystem":"npm",`+
				`"manifestPath":"package.json","name":"@qits/ui-components","from":"2026.1201.90000","to":"2026.1209.120000"}]}`)
			request, _ := asked["request"].(map[string]any)
			id, sha := request["id"].(string), request["mergedSha"].(string)
			s.exec(`insert into release_automation_fold (request_id, sha, automation_only, decided_at) values ($1, $2, false, $3)`, id, sha, at)
			s.exec(`insert into release_automation (id, request_id, sha, kind, state, detail, trigger, created_at, updated_at)
				values ($1, $2, $3, 'cli-tapes', 'FAILED', 'The tapes differ from the recorded ones.', 'FOLD', $4, $4)`, automationID, id, sha, at)
			return params{"projectId": projectID, "repoId": repoID, "requestId": id, "foldSha": sha}
		},
		stateMemoryLimit: func() params {
			id, sha := s.opened(branchA)
			s.exec(`insert into release_automation_fold (request_id, sha, automation_only, decided_at) values ($1, $2, false, $3)`, id, sha, at)
			s.exec(`insert into release_automation (id, request_id, sha, kind, state, detail, trigger, created_at, updated_at)
				values ($1, $2, $3, $4, $5, $6, 'FOLD', $7, $7)`,
				memoryLimitID, id, sha, automations.MemoryLimitKind, automations.NotApplicable, automations.MemoryLimitUnasked, at)
			return params{"projectId": projectID, "repoId": repoID, "requestId": id, "foldSha": sha}
		},
		stateBumpBranch: func() params {
			s.repository(shortSlug)
			s.env.Deps.Requests.Automations = requests.StoredAutomations{Service: s.env.Deps.Requests}
			s.env.Githost.Push(repoID, bumpBranch)
			return repo
		},
		stateMissing: func() params {
			s.repository(shortSlug)
			return params{"projectId": projectID, "repoId": repoID, "requestId": missingID}
		},
		stateNoDelivery: func() params {
			return params{"branch": branchA}
		},
		stateUpstreamHeld: func() params {
			return s.upstreamHeld()
		},
		stateUpstreamWaiting: func() params {
			p := s.upstreamHeld()
			if err := s.env.Deps.Requests.Evaluate(context.Background(), p["requestId"].(string)); err != nil {
				s.t.Fatal(err)
			}
			return p
		},
		statePipeline: func() params {
			s.pipeline()
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
		stateRefolded: func() params {
			s.refolded()
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
	}
}

// thread is a folded request whose build passed, with one review thread
// anchored to threadFile, as its caller starts it.
func (s *states) thread() params {
	id, sha := s.opened(branchA)
	s.passed(id, sha)
	thread := s.call("POST", requestPath(id)+"/threads",
		`{"body":"Why does the handler not check the caller?","anchor":{"path":"`+threadFile+`","lineStart":3,"lineEnd":4}}`)
	comments, _ := thread["comments"].([]any)
	first, _ := comments[0].(map[string]any)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id, "threadId": thread["id"], "commentId": first["id"]}
}

// pipeline is the green build of states_test.go as the pipeline runner
// (qits-3601) records it: the fold's one pipeline (qits-4251), the fold
// worktree's move adding two jobs to it, its checkout and dependencies a
// job in the target's preparer, its build a job in the request's container.
func (s *states) pipeline() {
	s.green()
	s.exec(`insert into release_pipeline (id, request_id, fold_sha, created_at, cli_version) values (1, $1, $2, $3, '2026.1201.1')`,
		requestID, foldSHA, instant(60))
	s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
		values (1, 1, 1, 'prepare', 'PREPARER', $1, 2, $2, 'FOLD', $3), (2, 1, 2, 'build', 'CONTAINER', $1, 2, $2, 'FOLD', $3)`,
		foldWorktree, foldSHA, instant(60))
	s.exec(`update release_step_run set job_id = case when phase = $1 then 2 else 1 end where request_id = $2 and generation = 2`,
		string(dsl.Build), requestID)
}

// refolded is the pipeline's request as it stands after folding again
// (qits-3929): its earlier fold, earlierSHA, built GREEN in a pipeline of
// its own and its release FAILED when main moved past it; the request then
// folded onto foldSHA, whose build ran as the pipeline of pipeline(). The
// earlier fold's pipeline holds the job of its fold worktree's move.
func (s *states) refolded() {
	s.pipeline()
	s.exec(`insert into release_request_fold (request_id, started_at, finished_at, outcome, sha, parents, heads)
		values ($1, $2, $2, 'FOLDED', $3, '{}', '[]'), ($1, $4, $4, 'FOLDED', $5, '{}', '[]')`,
		requestID, instant(-600), earlierSHA, instant(-60), foldSHA)
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		requestID, earlierSHA, requests.VerdictGreen, instant(-590), instant(-480))
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, detail, created_at, updated_at)
		values ($1, $2, $3, $4, '2026.1208.164100', '2026.1208.164100', '{}', 1, $5, $6, $7)`,
		requestID, earlierSHA, requests.ModeReal, requests.StageFailed,
		"Main moved since the fold: the request folds again.", instant(-470), instant(-460))
	s.exec(`insert into release_pipeline (id, request_id, fold_sha, created_at) values (2, $1, $2, $3)`,
		requestID, earlierSHA, instant(-590))
	s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
		values (3, 2, 1, 'checkout in the preparer', 'PREPARER', $1, 1, $2, 'FOLD', $3)`,
		foldWorktree, earlierSHA, instant(-590))
}

// upstreamHeld is a folded request whose upstream request, csl-rr-1 of
// upstreamRepoID, is building; its gates are not read yet.
func (s *states) upstreamHeld() params {
	s.repository(shortSlug)
	s.env.Githost.AddRepository(testkit.Repo{ID: upstreamRepoID, ProjectID: projectID, ProjectSlug: projectSlug, Name: upstreamRepoName, ShortSlug: upstreamShortSlug})
	s.env.Deps.Requests.Downstream = staticDownstream{upstreamRepoID: {repoName}}
	s.env.Githost.Push(upstreamRepoID, branchA)
	upAsked := s.call("POST", "/release/api/repositories/"+upstreamRepoID+"/release-requests", `{"branch":"`+branchA+`"}`)
	upReq, _ := upAsked["request"].(map[string]any)
	upID, upQID, upSHA := upReq["id"].(string), upReq["qualifiedId"].(string), upReq["mergedSha"].(string)
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		upID, upSHA, requests.VerdictRunning, at, at)
	id, _ := s.open(branchA)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id, "upstreamRequestId": upQID}
}

// requestPath is the path of request id of the repository; "" the
// repository's requests.
func requestPath(id string) string {
	p := "/release/api/repositories/" + repoID + "/release-requests"
	if id != "" {
		p += "/" + id
	}
	return p
}

// repository puts the repository on the test's githost, with main at its
// first commit and a file a thread can be anchored to: with shortSlug, or
// without one ("").
func (s *states) repository(slug string) {
	s.env.Githost.AddRepository(testkit.Repo{ID: repoID, ProjectID: projectID, ProjectSlug: projectSlug, Name: repoName, ShortSlug: slug})
	s.env.Githost.SetFile(repoID, threadFile, "package app\n\nfunc Handle() {\n\tserve()\n}\n")
}

// opened is a repository whose first request was opened with branches,
// each pushed first, and folded: its id and fold.
func (s *states) opened(branches ...string) (string, string) {
	s.repository(shortSlug)
	return s.open(branches...)
}

// open pushes branches and asks for them, the first opening the request
// and the others joining it: the request's id and its fold.
func (s *states) open(branches ...string) (string, string) {
	var request map[string]any
	for i, b := range branches {
		s.env.Githost.Push(repoID, b)
		path := requestPath("")
		if i > 0 {
			path = requestPath(request["id"].(string)) + "/sources"
		}
		request, _ = s.call("POST", path, `{"branch":"`+b+`"}`)["request"].(map[string]any)
	}
	sha, _ := request["mergedSha"].(string)
	if request["state"] != requests.Folded || sha == "" {
		s.t.Fatalf("contracts: the request did not fold: %v", request)
	}
	return request["id"].(string), sha
}

// passed is the fold's build passed, as the checkout records it, and the
// gates read again.
func (s *states) passed(id, sha string) {
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		id, sha, requests.VerdictGreen, at, instant(greenSeconds))
	if err := s.env.Deps.Requests.Evaluate(context.Background(), id); err != nil {
		s.t.Fatal(err)
	}
}

// call asks the service's API as the recorded caller and answers the JSON
// it answered; anything but a 2xx fails the state.
func (s *states) call(method, path, body string) map[string]any {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, s.env.URL+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	s.prepare(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode/100 != 2 {
		s.t.Fatalf("contracts: setting a provider state up: %s %s answered %d: %s", method, path, res.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		s.t.Fatalf("contracts: setting a provider state up: %s %s answered no JSON: %s", method, path, raw)
	}
	return out
}

// staticDownstream answers the downstream closure of each upstream repo for
// the upstream-held golden-master state.
type staticDownstream map[string][]string

func (d staticDownstream) Of(_ context.Context, repoID string) ([]string, error) {
	return d[repoID], nil
}

func (d staticDownstream) Direct(ctx context.Context, repoID string) ([]string, error) {
	return d.Of(ctx, repoID)
}
