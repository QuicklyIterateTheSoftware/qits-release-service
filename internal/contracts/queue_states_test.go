package contracts_test

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The provider state of the project-wide step reads and the request
// lists' order (qits-3953), as landing's Builds page and `qits
// release-request steps` read them: one request built and finalized, one
// whose test runs now, one whose test waits for release memory on the
// same target, and one queued behind it.
const stateQueue = "a project with steps running, next and waiting"

// The provider state of the lists over several projects (qits-5892), as
// landing's Releases pages read them without a project in the path: stateQueue,
// and a second project's request, whose test waits for memory behind csa-rr-3's
// and which a flaky test failed. So the one queue has two next ones.
const (
	stateAcross    = "steps of two projects in one queue"
	secondRequest  = "00000000-0000-4000-8000-000000000025"
	secondProject  = "00000000-0000-4000-8000-000000000021"
	secondNextStep = 342
)

// The requests of stateQueue, oldest first, and the steps the reads name.
const (
	queueDone    = "00000000-0000-4000-8000-000000000021"
	queueRunning = "00000000-0000-4000-8000-000000000022"
	queueNext    = "00000000-0000-4000-8000-000000000023"
	queueQueued  = "00000000-0000-4000-8000-000000000024"
	// nextStep waits for release memory: the stepRunId param.
	nextStep    = 322
	runningStep = 312
)

// The provider state of a REJECTED request's steps in the project-wide
// read (qits-3973): its checkout ran, and its build waits at the
// automations gate that rejected it. Both build steps are STOPPED, with the
// request's detail, and counted apart from WAITING.
const stateStopped = "a project with the steps of a rejected request"

// The provider states of the release preparers (qits-4253). In
// statePreparers the target's preparer runs one checkout while another waits
// for its memory. In stateIdlePreparers one is idle, with its last command,
// and one waits for a target that is gone, which has no name.
const (
	statePreparers     = "a release preparer with a command running and one waiting"
	stateIdlePreparers = "an idle release preparer and one whose target is gone"
)

// The provider state of the nodes for releases (qits-5764), as qits-maintenance
// reads them before it opens a bump: one that takes more, one that is full with a
// request that waits there, one that is not connected, and a request that waits for
// any of them.
const stateNodes = "nodes that take release requests, one of them full and one away"

// The provider state of per-repository historical build memory (qits-6127), as
// qits-maintenance reads it to pack dependency bumps by memory: one repository
// with measured peaks in release_step_memory, and a second repository whose
// build ran in a shared builder (falling back to release_step_run.memory_mb).
const stateBuildMemory = "repositories with measured build memory"

// The preparers' leases, and the target that is gone.
const (
	preparerLease     = "00000000-0000-4000-8000-000000000041"
	gonePreparerLease = "00000000-0000-4000-8000-000000000042"
	goneTargetID      = "00000000-0000-4000-8000-000000000098"
)

// The request of stateStopped and its rejection.
const (
	stoppedRequest = "00000000-0000-4000-8000-000000000031"
	stoppedDetail  = "An automation failed on a1b2c3d: Golden recordings (maven)"
)

// queueNow is the clock of every place and prediction: 100 s after the
// fold.
var queueNow = at.Add(100 * time.Second)

// otherTargetID is a second node, with room: the one a request moves to
// (qits-3964).
const otherTargetID = "00000000-0000-4000-8000-000000000099"

// targetName is the recorded target's name, as in the recordings of qits-system:
// consumers join both by it (qits-4923).
const targetName = "lab"

// namedTargets names the recorded target.
type namedTargets struct{}

func (namedTargets) TargetNames(context.Context) (map[string]string, error) {
	return map[string]string{targetID: targetName, otherTargetID: "laptop"}, nil
}

// The containers of stateQueue: csa-rr-2's runs its test; csa-rr-3's
// holds 1000 MB and waits for 6000 (qits-3961). Their lease ids are no
// UUIDs, so the golden masters' ids of the requests stay as they were.
const (
	runningContainer = "lease-csa-rr-2"
	nextContainer    = "lease-csa-rr-3"
)

// Uses are the containers.
func (namedTargets) Uses(context.Context) ([]system.Use, error) {
	return []system.Use{
		{ID: runningContainer, WorkKey: "rel-" + shortSlug + "-rr-2", SlotType: "RELEASE", TargetID: targetID, State: system.Running, MemoryMB: 6000},
		{ID: nextContainer, WorkKey: "rel-" + shortSlug + "-rr-3", SlotType: "RELEASE", TargetID: targetID, State: system.Running, MemoryMB: 1000,
			RequestedMB: 6000, Detail: "waits for 6000 MB: target " + targetName + " has 4000 of 10000 MB free"},
	}, nil
}

// EndStep ends nothing: a cancelled step's lease is already gone.
func (endedLeases) EndStep(context.Context, string, string) error { return nil }

// Room: the recorded node is full, and the other one has room and a free
// place for a request (qits-4022), where a request moves.
func (endedLeases) Room(context.Context) ([]system.Room, error) {
	return []system.Room{
		{TargetID: targetID, Name: targetName, Detail: "full"},
		{TargetID: otherTargetID, Name: "laptop", FreeMB: 4000, RequestsFree: 1},
	}, nil
}

// recordedPreparers are a state's release preparers.
type recordedPreparers []system.Preparer

func (p recordedPreparers) Preparers(context.Context) ([]system.Preparer, error) { return p, nil }

// recordedNodes are the nodes that a state's requests may be on.
type recordedNodes []system.Node

func (n recordedNodes) Nodes(context.Context) ([]system.Node, error) { return n, nil }

// takes has nodes-control answer for the state's nodes, and placed for the requests there.
func (s *states) takes(nodes *nodehometest.NodesControl, placed func(context.Context) (room.Placed, error), all ...system.Node) {
	q := s.env.Deps.Requests.Queue
	q.Nodes = recordedNodes(all)
	q.Containers = &room.Containers{API: nodes, Placed: placed,
		Service: func(context.Context) (string, error) { return nodehometest.Service, nil }}
}

// useQueueClock makes the places and predictions of every read fixed, by a
// reader that has read nothing yet, with the given release preparers.
func (s *states) useQueueClock(preparers ...system.Preparer) {
	s.env.Deps.Requests.Queue = &queue.Reader{DB: s.env.Deps.DB, Targets: namedTargets{}, Leases: namedTargets{},
		Preparers: recordedPreparers(preparers), Now: func() time.Time { return queueNow }}
	s.env.Deps.Checkout.TargetNames = s.env.Deps.Requests.Queue.TargetNames
}

func (s *states) queueStates() map[string]func() params {
	return map[string]func() params{
		stateQueue: func() params {
			s.queue()
			return params{"projectId": projectID, "repoId": repoID, "requestId": queueNext, "stepRunId": fmt.Sprint(nextStep)}
		},
		stateAcross: func() params {
			s.queue()
			s.secondProject()
			return params{"projectSlug": projectSlug, "otherProjectSlug": "second", "repoId": secondRepo.id, "requestId": secondRequest, "stepRunId": fmt.Sprint(secondNextStep)}
		},
		stateStopped: func() params {
			s.stopped()
			return params{"projectId": projectID, "repoId": repoID, "requestId": stoppedRequest}
		},
		statePreparers: func() params {
			s.queue()
			s.preparing()
			s.useQueueClock(system.Preparer{LeaseID: preparerLease, TargetID: targetID, State: system.Running,
				Detail: "waits for 2000 MB: target " + targetName + " has 500 of 10000 MB free",
				HeldMB: 1000, AskedMB: 2000, LimitMB: ptr(1000), StartedAt: ptr(instant(-86400))})
			return params{"projectId": projectID, "targetId": targetID, "leaseId": preparerLease}
		},
		stateNodes: func() params {
			s.queue()
			// csa-rr-2 runs on the target and csa-rr-3 waits there; csa-rr-4 has no node yet.
			s.exec(`insert into release_volume (request_id, work_key, state, attempts, due_at, created_at, updated_at)
				values ($1, $2, $3, 0, $4, $4, $4)`, queueQueued, "rel-"+shortSlug+"-rr-4", apigen.ReleaseVolumeStateCommissioning.String(), at)
			s.useQueueClock()
			nodes := nodehometest.New()
			nodes.Node(targetID, targetName, 3000)
			nodes.Node(otherTargetID, "laptop", 8000)
			// nodes-control does not have the spare one.
			s.takes(nodes, func(context.Context) (room.Placed, error) {
				return room.Placed{Listed: map[string]bool{targetID: true, otherTargetID: true, goneTargetID: true},
					HeldMB: map[string][]int{targetID: {4000, 4000}, otherTargetID: {4000}}}, nil
			}, system.Node{ID: targetID, Name: targetName}, system.Node{ID: otherTargetID, Name: "laptop"}, system.Node{ID: goneTargetID, Name: "spare"})
			return params{"projectId": projectID}
		},
		stateBuildMemory: func() params {
			s.queue()
			// Measured peaks for contract-suite-app's active build step (npm test):
			// peak 2000 MB -> 2000 + 25% = 2500 -> rounded up to 64 MB = 2560 MB.
			s.exec(`update release_step_run set memory_declared_mb = 6000 where id = 302`)
			s.exec(`insert into release_step_memory (repo_id, phase, step, owner, peak_mb, limit_mb, oom_killed, step_run_id, recorded_at)
				values ($1, $2, 'npm test', $3, 1800, 6000, false, 302, $4),
				       ($1, $2, 'npm test', $3, 2000, 6000, false, 302, $5)`,
				repoID, string(dsl.Build), string(dsl.OwnerArchetype), instant(-3200), instant(-3100))
			// A second repository whose build has no release_step_memory rows (shared builder):
			// falls back to release_step_run.memory_mb (1536 MB).
			const qid = "sec-rr-1"
			s.insertRequestOf(secondRepo, request{id: secondRequest, qualifiedID: qid, number: 1, state: requests.Finalized, mergedSHA: ptr(foldSHA),
				created: instant(-3000), updated: instant(-2900)})
			s.exec(`update release_request set project_id = $2, project_slug = 'second' where id = $1`, secondRequest, secondProject)
			s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
				updated_at) values (36, $1, $2, $3, $4, $3, $5, 1, 1, $5, $6, $7)`,
				secondRequest, apigen.ReleaseWorktreeKindFold.String(), "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, checkout.Ready, at)
			s.exec(`insert into release_pipeline (id, request_id, fold_sha, created_at) values (36, $1, $2, $3)`, secondRequest, foldSHA, at)
			s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
				values (361, 36, 1, 'build in the container', $1, 36, 1, $2, $3, $4)`,
				apigen.ReleaseStepPlaceContainer.String(), foldSHA, apigen.ReleaseWorktreeKindFold.String(), at)
			s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
				state, attempt, exit_code, created_at, started_at, finished_at, updated_at, memory_mb, memory_declared_mb, target_id, job_id)
				values (342, $1, 36, 1, 1, $2, 'docker build', $3, $4, $5, $6, 1, 0, $7, $7, $8, $8, 1536, 4000, $9, 361)`,
				secondRequest, string(dsl.Build), string(dsl.OwnerArchetype), foldSHA, digest, apigen.ReleaseStepStateSucceeded.String(),
				instant(-3000), instant(-2900), targetID)
			s.useQueueClock()
			return params{"repoId": repoID, "secondRepoId": secondRepo.id}
		},
		stateIdlePreparers: func() params {
			s.queue()
			s.useQueueClock(
				system.Preparer{LeaseID: gonePreparerLease, TargetID: goneTargetID, State: system.Queued, Detail: "the target it is pinned to is gone"},
				system.Preparer{LeaseID: preparerLease, TargetID: targetID, State: system.Running, LimitMB: ptr(128), StartedAt: ptr(instant(-86400))})
			return params{"projectId": projectID, "targetId": targetID, "leaseId": preparerLease}
		},
	}
}

// preparing adds to stateQueue a source of csa-rr-2, whose checkout runs in
// the target's preparer, and one of csa-rr-3, whose checkout waits for the
// preparer's memory.
func (s *states) preparing() {
	for _, c := range []struct {
		request                                string
		worktree, pipeline, position, job, run int
		state                                  string
		started                                any
		detail                                 *string
	}{
		{queueRunning, 34, 32, 3, 341, 331, apigen.ReleaseStepStateRunning.String(), instant(95), nil},
		{queueNext, 35, 33, 3, 351, 341, apigen.ReleaseStepStateLeased.String(), nil, ptr("Waiting: its container waits for 2000 MB of release memory")},
	} {
		s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, state,
			updated_at) values ($1, $2, $3, $4, $5, $4, $6, 1, 1, $7, $8)`,
			c.worktree, c.request, apigen.ReleaseWorktreeKindSource.String(), sourceBranch, sourcePath, sourceSHA, checkout.InBuild, at)
		s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
			values ($1, $2, $3, 'checkout in the preparer', $4, $5, 1, $6, $7, $8)`,
			c.job, c.pipeline, c.position, apigen.ReleaseStepPlacePreparer.String(), c.worktree, sourceSHA, apigen.ReleaseWorktreeKindSource.String(), at)
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, detail, created_at, started_at, updated_at, memory_mb, target_id, granted_at, job_id)
			values ($1, $2, $3, 1, 0, $4, 'checkout', $5, $6, $7, $8, $9, 1, $10, $11, $12, $11, 320, $13, $12, $14)`,
			c.run, c.request, c.worktree, string(dsl.Checkout), string(dsl.OwnerPlatform), sourceSHA, digest, c.state,
			fmt.Sprintf("00000000-0000-4000-8000-%012d", c.run), c.detail, at, c.started, targetID, c.job)
	}
}

// secondRepo is the second project's repository.
var secondRepo = repoRow{id: "00000000-0000-4000-8000-000000000026", name: "second-service", slug: "sec"}

// secondProject adds to stateQueue the second project's part of stateAcross.
func (s *states) secondProject() {
	const qid = "sec-rr-1"
	s.insertRequestOf(secondRepo, request{id: secondRequest, qualifiedID: qid, number: 1, state: requests.Folded, mergedSHA: ptr(foldSHA),
		created: instant(-30), updated: instant(-30)})
	s.exec(`update release_request set project_id = $2, project_slug = 'second' where id = $1`, secondRequest, secondProject)
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values (36, $1, $2, $3, $4, $3, $5, 1, 1, $5, $6, $7)`,
		secondRequest, apigen.ReleaseWorktreeKindFold.String(), "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, checkout.InBuild, at)
	s.exec(`insert into release_pipeline (id, request_id, fold_sha, created_at) values (36, $1, $2, $3)`, secondRequest, foldSHA, at)
	s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
		values (361, 36, 1, 'build in the container', $1, 36, 1, $2, $3, $4)`,
		apigen.ReleaseStepPlaceContainer.String(), foldSHA, apigen.ReleaseWorktreeKindFold.String(), at)
	s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
		state, lease_id, attempt, detail, created_at, updated_at, memory_mb, target_id, job_id)
		values ($1, $2, 36, 1, 1, $3, 'go test', $4, $5, $6, $7, $8, 1, $9, $10, $10, 6000, $11, 361)`,
		secondNextStep, secondRequest, string(dsl.Build), string(dsl.OwnerArchetype), foldSHA, digest, apigen.ReleaseStepStateLeased.String(),
		fmt.Sprintf("00000000-0000-4000-8000-%012d", secondNextStep), "Waiting: target "+targetName+" has 4000 of 10000 MB free", instant(60), targetID)
	for i, f := range []struct{ project, slug, repo, repoName, request, qid, name string }{
		{projectID, projectSlug, repoID, repoName, queueRunning, shortSlug + "-rr-2", "TestLease"},
		{secondProject, "second", secondRepo.id, secondRepo.name, secondRequest, qid, "TestOrder"},
	} {
		failed := instant(-3000 + 60*i)
		s.exec(`insert into release_test_failure (project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id,
			step, attempt, sha, name, lines, failed_at, passed_at, flaky, reported_at)
			values ($1, $2, $3, $4, $5, $6, $7, 'build', 1, $8, $9, '["got 1, want 2"]', $10, $11, true, $11)`,
			f.project, f.slug, f.repo, f.repoName, f.request, f.qid, 9+i, foldSHA, f.name, failed, failed.Add(time.Minute))
		s.exec(`insert into release_flaky_ticket (repo_id, name, ticket, filed_at) values ($1, $2, $3, $4)`, f.repo, f.name, filedTicket, failed)
	}
}

// stopped writes stateStopped.
func (s *states) stopped() {
	qid := shortSlug + "-rr-5"
	s.insertRequest(request{id: stoppedRequest, qualifiedID: qid, number: 5, state: requests.Rejected, mergedSHA: ptr(foldSHA),
		detail: ptr(stoppedDetail), created: instant(-600), updated: instant(-300)})
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values (51, $1, $2, $3, $4, $3, $5, 1, 1, $5, $6, $7)`,
		stoppedRequest, apigen.ReleaseWorktreeKindFold.String(), "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, checkout.InBuild, at)
	step := func(id, position int, phase, name, state string, detail *string, started, finished, exitCode, target any) {
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, attempt, exit_code, detail, created_at, started_at, finished_at, updated_at, memory_mb, target_id, granted_at)
			values ($1, $2, 51, 1, $3, $4, $5, $6, $7, $8, $9, 1, $10, $11, $12, $13, $14, $12, 0, $15, $13)`,
			id, stoppedRequest, position, phase, name, string(dsl.OwnerArchetype), foldSHA, digest, state, exitCode, detail, at,
			started, finished, target)
	}
	step(511, 0, string(dsl.Checkout), "checkout", apigen.ReleaseStepStateSucceeded.String(), nil, instant(0), instant(30), 0, targetID)
	step(512, 1, string(dsl.Build), "npm test", apigen.ReleaseStepStateQueued.String(), ptr("the automations gate: Failed: Golden recordings (maven)"),
		nil, nil, nil, nil)
	step(513, 2, string(dsl.Build), "submit reports", apigen.ReleaseStepStateQueued.String(), nil, nil, nil, nil, nil)
}

// queue writes stateQueue.
func (s *states) queue() {
	type run struct {
		id, job, worktree, generation, position int
		phase, name, state                      string
		memoryMB                                int
		started, finished                       *int
		exitCode                                *int
		failure, detail                         *string
		placed                                  bool
	}
	requestOf := map[int]string{}
	fold := func(id string, worktree, number int, state string, generation int, wtState string) {
		qid := fmt.Sprintf("%s-rr-%d", shortSlug, number)
		s.insertRequest(request{id: id, qualifiedID: qid, number: number, state: state, mergedSHA: ptr(foldSHA),
			created: instant(-7200 + 60*number), updated: instant(-3600 + 60*number)})
		s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
			updated_at) values ($1, $2, $3, $4, $5, $4, $6, $7, $7, $6, $8, $9)`,
			worktree, id, apigen.ReleaseWorktreeKindFold.String(), "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, generation, wtState, at)
		requestOf[worktree] = id
		s.exec(`insert into release_pipeline (id, request_id, fold_sha, created_at) values ($1, $2, $3, $4)`, worktree, id, foldSHA, at)
	}
	// Every step has its job (qits-4253): each run of a move's steps in one
	// place, as planJobs makes them. A consumer's pact binds a field only
	// where every recorded step fills it.
	job := func(id, worktree, generation, position int, name, place string) {
		s.exec(`insert into release_job (id, pipeline_id, position, name, place, worktree_id, generation, sha, kind, created_at)
			values ($1, $2, $3, $4, $5, $2, $6, $7, $8, $9)`, id, worktree, position, name, place, generation, foldSHA, apigen.ReleaseWorktreeKindFold.String(), at)
	}
	fold(queueDone, 31, 1, requests.Finalized, 2, checkout.Ready)
	fold(queueRunning, 32, 2, requests.Folded, 1, checkout.InBuild)
	fold(queueNext, 33, 3, requests.Folded, 1, checkout.InBuild)
	// Where csa-rr-2 and csa-rr-3 run (qits-3961): their volumes on the
	// target, and a container each.
	for i, c := range []struct{ request, number, container string }{{queueRunning, "2", runningContainer}, {queueNext, "3", nextContainer}} {
		key := "rel-" + shortSlug + "-rr-" + c.number
		s.exec(`insert into release_volume (request_id, work_key, state, target_id, volume_name, attempts, due_at, created_at, updated_at)
			values ($1, $2, 'HELD', $3, $2, 0, $4, $4, $4)`, c.request, key, targetID, at)
		s.exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
			values ($1, $2, $3, $4, 1, 'LIVE', $5, $5)`, c.request, fmt.Sprintf("%s-c%d", key, i+1), c.container, "registry.example/qits/ci-slot@sha256:"+digest, at)
	}
	job(310, 31, 1, 1, "build in the container", apigen.ReleaseStepPlaceContainer.String())
	for _, j := range []struct{ id, worktree, generation, position int }{{311, 31, 2, 2}, {321, 32, 1, 1}, {331, 33, 1, 1}} {
		job(j.id, j.worktree, j.generation, j.position, "checkout in the preparer", apigen.ReleaseStepPlacePreparer.String())
		job(j.id+1, j.worktree, j.generation, j.position+1, "build in the container", apigen.ReleaseStepPlaceContainer.String())
	}
	s.insertRequest(request{id: queueQueued, qualifiedID: shortSlug + "-rr-4", number: 4, state: requests.Queued,
		created: instant(-60), updated: instant(-60)})
	s.exec(`update release_request set queued_behind = $1 where id = $2`, queueNext, queueQueued)
	waiting := "Waiting: target " + targetName + " has 4000 of 10000 MB free"
	runs := []run{
		// csa-rr-1: its test failed once, then passed in 300 s: the time
		// the others' tests are expected to take.
		{id: 300, job: 310, worktree: 31, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: apigen.ReleaseStepStateFailed.String(),
			memoryMB: 6000, started: ptr(-4000), finished: ptr(-3900), exitCode: ptr(1), failure: ptr(checkout.FailStep),
			detail: ptr("It exited with 1."), placed: true},
		{id: 301, job: 311, worktree: 31, generation: 2, position: 0, phase: string(dsl.Checkout), name: "checkout", state: apigen.ReleaseStepStateSucceeded.String(),
			started: ptr(-3500), finished: ptr(-3440), exitCode: ptr(0), placed: true},
		{id: 302, job: 312, worktree: 31, generation: 2, position: 1, phase: string(dsl.Build), name: "npm test", state: apigen.ReleaseStepStateSucceeded.String(),
			memoryMB: 6000, started: ptr(-3400), finished: ptr(-3100), exitCode: ptr(0), placed: true},
		// csa-rr-2: its test runs; its report waits for it.
		{id: 311, job: 321, worktree: 32, generation: 1, position: 0, phase: string(dsl.Checkout), name: "checkout", state: apigen.ReleaseStepStateSucceeded.String(),
			started: ptr(0), finished: ptr(30), exitCode: ptr(0), placed: true},
		{id: runningStep, job: 322, worktree: 32, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: apigen.ReleaseStepStateRunning.String(),
			memoryMB: 6000, started: ptr(40), placed: true},
		{id: 313, job: 322, worktree: 32, generation: 1, position: 2, phase: string(dsl.Build), name: "submit reports", state: apigen.ReleaseStepStateQueued.String()},
		// csa-rr-3: its test waits for release memory on the same target.
		{id: 321, job: 331, worktree: 33, generation: 1, position: 0, phase: string(dsl.Checkout), name: "checkout", state: apigen.ReleaseStepStateSucceeded.String(),
			started: ptr(10), finished: ptr(50), exitCode: ptr(0), placed: true},
		{id: nextStep, job: 332, worktree: 33, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: apigen.ReleaseStepStateLeased.String(),
			memoryMB: 6000, detail: ptr(waiting), placed: true},
	}
	for _, r := range runs {
		var started, finished, target, lease any
		if r.started != nil {
			started = instant(*r.started)
		}
		if r.finished != nil {
			finished = instant(*r.finished)
		}
		if r.placed {
			target = targetID
		}
		if r.state == apigen.ReleaseStepStateRunning.String() || r.state == apigen.ReleaseStepStateLeased.String() {
			lease = fmt.Sprintf("00000000-0000-4000-8000-%012d", r.id)
		}
		created := instant(-7200)
		if r.worktree != 31 {
			created = at
		}
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, exit_code, detail, created_at, started_at, finished_at, updated_at, failure, memory_mb,
			target_id, granted_at, job_id) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14, $15, $16, $17, $15, $18,
			$19, $20, $16, $21)`,
			r.id, requestOf[r.worktree], r.worktree, r.generation, r.position, r.phase, r.name, string(dsl.OwnerArchetype), foldSHA,
			digest, r.state, lease, r.exitCode, r.detail, created, started, finished, r.failure, r.memoryMB, target, r.job)
	}
}
