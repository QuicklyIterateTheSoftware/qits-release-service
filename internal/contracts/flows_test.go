package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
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
	stateBranch = "a repository with a branch to release"
	stateNoSlug = "a repository without a short slug"
	stateOpen   = "a folded release request with two branches"
	// The names a call may give in the place of the ids.
	stateNamed    = "a release request named by its readable ids"
	stateApproval = "a release request waiting for approval by a person"
	stateApproved = "a release request approved by a person"
	stateThread   = "a release request with a review thread"
	stateResolved = "a release request with a resolved review thread"
	// An agent's comment on a line another agent's branch wrote, the state
	// whose ReleaseRequestThreadCommented has somebody to tell (qits-5244).
	stateThreadOnChange = "a release request with a review thread on a line its branch changed"
	stateBump           = "a release request carrying a dependency bump"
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
	// A release that worked in its fold's worktree and prepared nothing
	// again (qits-4251): its builds hold steps kept from the fold (qits-4253).
	stateKept = "a finalized release request that kept the preparation of its fold"
	// A request main has taken (qits-5176): it still answers the commits,
	// sources and changes it merged.
	stateMerged = "a merged release request"
	// A request on top of stateMerged's release, whose changes take two pages
	// (qits-5227): the first one, and the one read from an offset.
	stateOnRelease = "a folded release request on a released version"
	stateLastPage  = "a folded release request whose changes are read past the first page"
	// A branch merged into another one of the request (qits-5178): the fold
	// names no commit for it, its source keeps its head.
	stateContained = "a folded release request with a branch merged into another"
	// A request one branch of which is gone from the githost when it folds
	// again (qits-5217): state SOURCE_MISSING, its earlier fold kept.
	stateSourceMissing = "a release request one source branch of which is not in the githost"
	// containedBumpID is the dependency bump of that request's fold.
	containedBumpID = "00000000-0000-4000-8000-000000000023"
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
	// bumpManifest is the manifest stateBump's fold changes, by bumpDiff.
	bumpManifest = "package.json"
	// threadDiff is a branch's change of threadFile, over the thread's lines.
	threadDiff = `diff --git a/src/app.go b/src/app.go
index 3c4d5e6..7f8091a 100644
--- a/src/app.go
+++ b/src/app.go
@@ -1,4 +1,5 @@
 package app
 
 func Handle() {
+	serve()
 }
`
	bumpDiff = `diff --git a/package.json b/package.json
index 1a2b3c4..5d6e7f8 100644
--- a/package.json
+++ b/package.json
@@ -1,6 +1,6 @@
 {
   "name": "contract-suite-app",
   "dependencies": {
-    "@qits/ui-components": "2026.1201.90000"
+    "@qits/ui-components": "2026.1209.120000"
   }
 }
`
)

// bumpedFile is stateBump's one changed file.
var bumpedFile = func() githost.FileChange {
	mode, before, after := "100644", "1a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d", "5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f80"
	return githost.FileChange{Path: bumpManifest, ChangeType: "MODIFIED", OldMode: &mode, NewMode: &mode, OldSha: &before, NewSha: &after}
}()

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
		stateNamed: func() params {
			s.opened(branchA, branchB)
			return params{"projectId": projectSlug, "repoId": repoName, "requestId": qualifiedID}
		},
		stateApproval: func() params {
			s.reviewed()
			id, sha := s.open(branchA)
			s.passed(id, sha)
			return params{"projectId": projectID, "repoId": repoID, "requestId": id, "mergedSha": sha}
		},
		stateApproved: func() params {
			s.reviewed()
			id, sha := s.open(branchA)
			s.passed(id, sha)
			s.call("POST", requestPath(id)+"/approve", `{"mergedSha":"`+sha+`","note":"Read it; it does what the ticket says."}`)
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
		stateThreadOnChange: s.threadOnChange,
		stateBump: func() params {
			s.repository(shortSlug)
			s.env.Deps.Requests.Automations = requests.StoredAutomations{Service: s.env.Deps.Requests}
			s.env.Githost.PushFiles(repoID, bumpBranch, bumpManifest)
			// The fold changes the manifest the bump names (qits-4848).
			s.env.Githost.Answer(testkit.ReadChanges, http.StatusOK, map[string]any{"files": []githost.FileChange{bumpedFile},
				"truncated": false, "total": 1})
			s.env.Githost.Answer(testkit.ReadDiff, http.StatusOK, githost.FileDiff{Path: bumpManifest, ChangeType: "MODIFIED", Diff: bumpDiff})
			asked := s.call("POST", requestPath(""), `{"branch":"`+bumpBranch+`","changes":[{"ecosystem":"npm",`+
				`"manifestPath":"package.json","name":"@qits/ui-components","from":"2026.1201.90000","to":"2026.1209.120000"}]}`)
			request, _ := asked["request"].(map[string]any)
			id, sha := s.idOf(request), request["mergedSha"].(string)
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
		stateKept: func() params {
			s.kept()
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID}
		},
		stateContained:     s.contained,
		stateSourceMissing: s.sourceMissing,
		stateMerged: func() params {
			return params{"projectId": projectID, "repoId": repoID, "requestId": s.merged()}
		},
		stateOnRelease: s.onRelease,
		stateLastPage:  s.onRelease,
	}
}

// thread is a folded request whose build passed, with one review thread
// anchored to threadFile, as its caller starts it.
func (s *states) thread() params {
	return s.threadOf(s.opened(branchA))
}

// threadOf is thread on the request id, folded at sha.
func (s *states) threadOf(id, sha string) params {
	s.passed(id, sha)
	thread := s.call("POST", requestPath(id)+"/threads",
		`{"body":"Why does the handler not check the caller?","anchor":{"path":"`+threadFile+`","lineStart":3,"lineEnd":4}}`)
	comments, _ := thread["comments"].([]any)
	first, _ := comments[0].(map[string]any)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id, "threadId": thread["id"], "commentId": first["id"]}
}

// threadOnChange is thread on a request an agent opened, whose branch wrote
// the lines the thread is on. The state's request is another agent's, so its
// comment is told to the thread's starter and to the agent of the branch. It
// mentions the latter, so both are told by two rules: the pact kit binds no
// list whose elements hold lists of different lengths.
func (s *states) threadOnChange() params {
	s.repository(shortSlug)
	s.env.Githost.PushFiles(repoID, branchA, threadFile)
	s.env.Githost.Answer(testkit.ReadDiff, http.StatusOK, githost.FileDiff{Path: threadFile, ChangeType: "MODIFIED", Diff: threadDiff})
	id, sha := s.openAs(s.agent("tok-workspace-agent-1", "00000000-0000-4000-8000-000000000016"), branchA)
	p := s.threadOf(id, sha)
	s.caller = s.agent("tok-workspace-agent-2", agentID)
	return p
}

// agent is the Authorization of a workspace agent of the project, by the name
// and the id of its token.
func (s *states) agent(subject, id string) string {
	return "Bearer " + s.env.Idp.MintWith(s.t, map[string]any{"sub": subject, "context_kind": "workspace", "project": projectID, "agent_id": id,
		"git_refs": []string{"refs/heads/*"}}, "qits:agent")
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

// kept is the pipeline's request once released and finalized as
// 2026.1208.170000 (qits-4253): the release was tagged on the fold itself
// and lent the fold's worktree (qits-4251), so its move ran the move to the
// release commit and the publish step alone, each dependency step SKIPPED
// with the note checkout.keptFromFold writes. Its jobs follow the fold's in
// the fold's one pipeline.
func (s *states) kept() {
	const version, worktree = "2026.1208.170000", 13
	s.pipeline()
	s.exec(`update release_request set state = $2, version = $3, updated_at = $4 where id = $1`, requestID, requests.Finalized, version, instant(600))
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at,
		publish_state, deploy_state, merged_sha, merged_at, application, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5, '{}', 1, $2, $6, $7, $7, $2, $8, $9, $10, $8)`,
		requestID, foldSHA, requests.ModeReal, requests.StageFinalized, version, instant(400), requests.PhasePassed, instant(600), repoName, instant(390))
	s.exec(`update release_worktree set state = $2, detail = $3 where id = $1`, foldWorktree, checkout.Lent, "Lent to the release "+version+".")
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values ($1, $2, $3, $4, $5, $6, $7, 1, 1, $7, $8, $9)`,
		worktree, requestID, apigen.ReleaseWorktreeKindRelease.String(), version, dsl.FoldWorktree, "rel/"+qualifiedID+"/fold", foldSHA, checkout.Ready, instant(500))
	s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
		values (4, 1, 3, 'checkout in the preparer', $4, $1, 1, $2, $6, $3), (5, 1, 4, 'dependencies in the container', $5, $1, 1, $2, $6, $3),
		       (6, 1, 5, 'publish in the preparer', $4, $1, 1, $2, $6, $3)`,
		worktree, foldSHA, instant(400), apigen.ReleaseStepPlacePreparer.String(), apigen.ReleaseStepPlaceContainer.String(), apigen.ReleaseWorktreeKindRelease.String())
	note := checkout.KeptNote + foldSHA[:12] + " in job 1 of this pipeline; the release is tagged on the fold itself."
	for _, st := range []struct {
		id, job, position int
		phase, name       string
		owner             dsl.Owner
		started, finished int
		kept              bool
	}{
		{id: 106, job: 4, position: 0, phase: string(dsl.Checkout), name: dsl.ReleaseMoveStepName, owner: dsl.OwnerPlatform, started: 410, finished: 412},
		{id: 107, job: 5, position: 1, phase: string(dsl.Dependencies), name: "npm ci", owner: dsl.OwnerArchetype, kept: true},
		{id: 108, job: 6, position: 2, phase: string(dsl.Publish), name: dsl.PublishArtifactsStep, owner: dsl.OwnerPlatform, started: 420, finished: 450},
	} {
		if st.kept {
			s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
				state, attempt, detail, created_at, finished_at, updated_at, job_id)
				values ($1, $2, $3, 1, $4, $5, $6, $7, $8, $9, $10, 1, $11, $12, $12, $12, $13)`,
				st.id, requestID, worktree, st.position, st.phase, st.name, string(st.owner), foldSHA, digest, apigen.ReleaseStepStateSkipped.String(), note, instant(400), st.job)
			continue
		}
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, exit_code, oom_killed, created_at, granted_at, started_at, finished_at, updated_at, memory_mb, target_id, job_id)
			values ($1, $2, $3, 1, $4, $5, $6, $7, $8, $9, $10, $11, 1, 0, false, $12, $13, $13, $14, $14, 320, $15, $16)`,
			st.id, requestID, worktree, st.position, st.phase, st.name, string(st.owner), foldSHA, digest, apigen.ReleaseStepStateSucceeded.String(),
			fmt.Sprintf("00000000-0000-4000-8000-%012d", 100+st.id), instant(400), instant(st.started), instant(st.finished), targetID, st.job)
	}
}

// sourceMissing is a folded request that folds again after one of its two
// branches left the githost, before the push event that takes the branch off
// the request was read.
func (s *states) sourceMissing() params {
	id, _ := s.opened(branchA, branchB)
	s.env.Githost.Delete(repoID, branchB)
	ctx := context.Background()
	if err := s.env.Deps.Requests.BranchMoved(ctx, repoID, branchB); err != nil {
		s.t.Fatal(err)
	}
	if retry, err := s.env.Deps.Requests.Fold(ctx, id); err != nil || retry {
		s.t.Fatalf("contracts: the request did not fold again: retry %v, %v", retry, err)
	}
	var state string
	if err := s.env.Deps.DB.QueryRow(ctx, `select state from release_request where id = $1`, id).Scan(&state); err != nil {
		s.t.Fatal(err)
	}
	if state != requests.SourceMissing {
		s.t.Fatalf("contracts: the request without its branch is %s", state)
	}
	// The recorded release time does not depend on how long the setup took.
	s.exec(`update release_request set attempt_finished_at = attempt_started_at + interval '20 seconds' where id = $1`, id)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id}
}

// merged is a request whose one branch, two commits ahead of main, folded,
// was released on its fold as 2026.1208.170000 and is in main: the fold is
// the branch's tip, and main stands on it.
func (s *states) merged() string {
	const version = "2026.1208.170000"
	s.repository(shortSlug)
	s.env.Githost.SkipContained(true)
	s.env.Githost.PushFiles(repoID, branchA, threadFile)
	id, sha := s.open(branchA)
	if _, err := s.env.Deps.Requests.Githost.Merge(context.Background(), repoID, githost.Merge{Target: "refs/heads/main", Sources: []string{sha}}); err != nil {
		s.t.Fatal(err)
	}
	s.exec(`update release_request set state = $2, version = $3, updated_at = $4, state_since = $4, fold_owed_at = null where id = $1`,
		id, requests.Finalized, version, instant(600))
	s.exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, attempts, release_sha, tagged_at,
		publish_state, deploy_state, merged_sha, merged_at, application, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5, '{}', 1, $2, $6, $7, $7, $2, $8, $9, $10, $8)`,
		id, sha, requests.ModeReal, requests.StageFinalized, version, instant(400), requests.PhasePassed, instant(600), repoName, instant(390))
	return id
}

// onRelease is a folded request with three changed files on the release of
// merged, at a githost that answers two changed files a page.
func (s *states) onRelease() params {
	s.merged()
	s.env.Githost.PushFiles(repoID, branchB, threadFile, "src/bookings/store.go")
	id, _ := s.open(branchB)
	s.env.Githost.ChangesPage(2)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id}
}

// contained is a request with three branches: branchA with three commits of
// its own, branchB with five, and branchC with one, merged into branchB
// between its fourth and its fifth commit, so main..branchB also holds the
// merge commit and branchC's. The request folded as the branches joined,
// again once branchC was merged, and last took in its dependency bump: the
// fold is the bump's commit, on top of the "Release request ..." merge.
func (s *states) contained() params {
	ctx, gh, rs := context.Background(), s.env.Githost, s.env.Deps.Requests
	s.repository(shortSlug)
	gh.SkipContained(true)
	rs.Automations = requests.StoredAutomations{Service: rs}
	push := func(branch, message string, files ...string) { gh.PushMessage(repoID, branch, message, files...) }
	push(branchA, "feat(qits-12): read the opening hours from the settings", "src/hours/settings.go")
	push(branchA, "test(qits-12): cover a day with no opening hours", "src/hours/settings_test.go")
	push(branchA, "docs(qits-12): say where the opening hours are set", "README.md")
	push(branchB, "feat(qits-13): add the table of bookings", "migrations/V0007__bookings.sql")
	push(branchB, "feat(qits-13): store a booking", "src/bookings/store.go")
	push(branchB, "feat(qits-13): refuse a booking outside the opening hours", "src/bookings/store.go", "src/bookings/rules.go")
	push(branchB, "test(qits-13): two bookings of one table at one time", "src/bookings/store_test.go")
	push(branchC, "fix(qits-14): read the time zone of the restaurant", "src/clock/zone.go")

	var request map[string]any
	for i, b := range []string{branchA, branchB, branchC} {
		path := requestPath("")
		if i > 0 {
			path = requestPath(s.idOf(request)) + "/sources"
		}
		request, _ = s.call("POST", path, `{"branch":"`+b+`"}`)["request"].(map[string]any)
	}
	id := s.idOf(request)
	// refolded folds the request again and answers its fold.
	refolded := func() string {
		s.exec(`update release_request set fold_owed_at = clock_timestamp() where id = $1`, id)
		rs.FoldOwed(ctx)
		r, err := store.New(s.env.Deps.DB).GetRequest(ctx, id)
		if err != nil || r.State != requests.Folded || r.MergedSha == nil || r.FoldOwedAt != nil {
			s.t.Fatalf("contracts: the request did not fold again: %v %+v", err, r)
		}
		return *r.MergedSha
	}

	if _, err := rs.Githost.Merge(ctx, repoID, githost.Merge{Target: "refs/heads/" + branchB,
		Message: "Merge branch '" + branchC + "' into " + branchB, Sources: []string{"refs/heads/" + branchB, "refs/heads/" + branchC}}); err != nil {
		s.t.Fatal(err)
	}
	push(branchB, "feat(qits-13): show a booking in the restaurant's time zone", "src/bookings/view.go")
	merge := refolded()

	r, err := store.New(s.env.Deps.DB).GetRequest(ctx, id)
	if err != nil {
		s.t.Fatal(err)
	}
	const bump = "dependency-bump"
	branch := requests.AutomationBranch(r, bump)
	gh.PushAt(repoID, branch, merge, "bump(qits-12, qits-13, qits-14): 1 dependencies", bumpManifest)
	s.exec(`insert into release_automation_fold (request_id, sha, automation_only, decided_at) values ($1, $2, false, $3)`, id, merge, at)
	s.exec(`insert into release_automation (id, request_id, sha, kind, state, trigger, result_sha, paths, created_at, updated_at)
		values ($1, $2, $3, $4, $5, 'FOLD', $6, $7, $8, $8)`,
		containedBumpID, id, merge, bump, automations.Committed, gh.Head(repoID, branch), []string{bumpManifest}, at)
	sha := refolded()
	if sha != gh.Head(repoID, branch) {
		s.t.Fatalf("contracts: the fold %s is not the bump's commit", sha)
	}
	// The sources' heads are params because params are frozen first, in key
	// order: so every recording of this state gives a commit the same number,
	// and a consumer can find a source's head in the list of commits.
	return params{"projectId": projectID, "repoId": repoID, "requestId": id, "qualifiedId": qualifiedID, "mergedSha": sha,
		"sourceShaMain": gh.Head(repoID, "main"), "sourceShaQits12": gh.Head(repoID, branchA),
		"sourceShaQits13": gh.Head(repoID, branchB), "sourceShaQits14": gh.Head(repoID, branchC)}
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
	upID, upQID, upSHA := s.idOf(upReq), upReq["qualifiedId"].(string), upReq["mergedSha"].(string)
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		upID, upSHA, requests.VerdictRunning, at, at)
	id, _ := s.open(branchA)
	return params{"projectId": projectID, "repoId": repoID, "requestId": id, "upstreamRequestId": upQID}
}

// idOf is the stored id of an answered request, which no answer has (qits-4928).
func (s *states) idOf(request map[string]any) (id string) {
	s.t.Helper()
	if err := s.env.Deps.DB.QueryRow(context.Background(), `select id from release_request where qualified_id = $1`,
		request["qualifiedId"]).Scan(&id); err != nil {
		s.t.Fatalf("contracts: the request of %v: %v", request, err)
	}
	return id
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
	// The githost is every state's: merged and contained turn this on.
	s.env.Githost.SkipContained(false)
	s.env.Githost.AddRepository(testkit.Repo{ID: repoID, ProjectID: projectID, ProjectSlug: projectSlug, Name: repoName, ShortSlug: slug})
	s.env.Githost.SetFile(repoID, threadFile, "package app\n\nfunc Handle() {\n\tserve()\n}\n")
}

// opened is a repository whose first request was opened with branches,
// each pushed first, and folded: its id and fold.
func (s *states) opened(branches ...string) (string, string) {
	s.repository(shortSlug)
	return s.open(branches...)
}

// reviewed is the repository asking a person to review every release.
func (s *states) reviewed() {
	s.repository(shortSlug)
	s.env.Githost.SetFile(repoID, ".config/qits/release-requests.yml", "manual-review: true\n")
}

// openAs is open as the caller of authorization.
func (s *states) openAs(authorization string, branches ...string) (string, string) {
	person := s.prepare
	defer func() { s.prepare = person }()
	s.prepare = func(r *http.Request) { r.Header.Set("Authorization", authorization) }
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
			path = requestPath(s.idOf(request)) + "/sources"
		}
		request, _ = s.call("POST", path, `{"branch":"`+b+`"}`)["request"].(map[string]any)
	}
	sha, _ := request["mergedSha"].(string)
	if request["state"] != requests.Folded || sha == "" {
		s.t.Fatalf("contracts: the request did not fold: %v", request)
	}
	return s.idOf(request), sha
}

// passed is the fold's build passed, as the checkout records it, and the
// gates read again.
func (s *states) passed(id, sha string) {
	s.built(id, sha)
	if err := s.env.Deps.Requests.Evaluate(context.Background(), id); err != nil {
		s.t.Fatal(err)
	}
}

// built is the fold's build passed, its gates not read again.
func (s *states) built(id, sha string) {
	s.exec(`insert into release_build_verdict (request_id, sha, state, created_at, updated_at) values ($1, $2, $3, $4, $5)`,
		id, sha, requests.VerdictGreen, at, instant(greenSeconds))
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
