package contracts_test

import (
	"context"
	"fmt"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The provider state of the project-wide step reads and the request
// lists' order (qits-3953), as landing's Builds page and `qits
// release-request steps` read them: one request built and finalized, one
// whose test runs now, one whose test waits for release memory on the
// same target, and one queued behind it.
const stateQueue = "a project with steps running, next and waiting"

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

// targetName is the recorded target's name at qits-system.
const targetName = "workstation"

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

// Uses are the containers' leases at qits-system.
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
func (endedLeases) Room(context.Context, bool) ([]system.Room, error) {
	return []system.Room{
		{TargetID: targetID, Name: targetName, Detail: "full"},
		{TargetID: otherTargetID, Name: "laptop", FreeMB: 4000, RequestsFree: 1},
	}, nil
}

// useQueueClock makes the places and predictions of every read fixed.
func (s *states) useQueueClock() {
	s.env.Deps.Requests.Queue = &queue.Reader{DB: s.env.Deps.DB, Targets: namedTargets{}, Leases: namedTargets{}, Now: func() time.Time { return queueNow }}
}

func (s *states) queueStates() map[string]func() params {
	return map[string]func() params{
		stateQueue: func() params {
			s.queue()
			return params{"projectId": projectID, "repoId": repoID, "requestId": queueNext, "stepRunId": fmt.Sprint(nextStep)}
		},
		stateStopped: func() params {
			s.stopped()
			return params{"projectId": projectID, "repoId": repoID, "requestId": stoppedRequest}
		},
	}
}

// stopped writes stateStopped.
func (s *states) stopped() {
	qid := shortSlug + "-rr-5"
	s.insertRequest(request{id: stoppedRequest, qualifiedID: qid, number: 5, state: requests.Rejected, mergedSHA: ptr(foldSHA),
		detail: ptr(stoppedDetail), created: instant(-600), updated: instant(-300)})
	s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
		updated_at) values (51, $1, $2, $3, $4, $3, $5, 1, 1, $5, $6, $7)`,
		stoppedRequest, checkout.KindFold, "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, checkout.InBuild, at)
	step := func(id, position int, phase, name, state string, detail *string, started, finished, exitCode, target any) {
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, attempt, exit_code, detail, created_at, started_at, finished_at, updated_at, memory_mb, target_id, granted_at)
			values ($1, $2, 51, 1, $3, $4, $5, $6, $7, $8, $9, 1, $10, $11, $12, $13, $14, $12, 0, $15, $13)`,
			id, stoppedRequest, position, phase, name, string(dsl.OwnerArchetype), foldSHA, digest, state, exitCode, detail, at,
			started, finished, target)
	}
	step(511, 0, string(dsl.Checkout), "checkout", checkout.StepSucceeded, nil, instant(0), instant(30), 0, targetID)
	step(512, 1, string(dsl.Build), "npm test", checkout.StepQueued, ptr("the automations gate: Failed: Golden recordings (maven)"),
		nil, nil, nil, nil)
	step(513, 2, string(dsl.Build), "submit reports", checkout.StepQueued, nil, nil, nil, nil, nil)
}

// queue writes stateQueue.
func (s *states) queue() {
	type run struct {
		id, worktree, generation, position int
		phase, name, state                 string
		memoryMB                           int
		started, finished                  *int
		exitCode                           *int
		failure, detail                    *string
		placed                             bool
	}
	requestOf := map[int]string{}
	fold := func(id string, worktree, number int, state string, generation int, wtState string) {
		qid := fmt.Sprintf("%s-rr-%d", shortSlug, number)
		s.insertRequest(request{id: id, qualifiedID: qid, number: number, state: state, mergedSHA: ptr(foldSHA),
			created: instant(-7200 + 60*number), updated: instant(-3600 + 60*number)})
		s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state,
			updated_at) values ($1, $2, $3, $4, $5, $4, $6, $7, $7, $6, $8, $9)`,
			worktree, id, checkout.KindFold, "rel/"+qid+"/fold", dsl.FoldWorktree, foldSHA, generation, wtState, at)
		requestOf[worktree] = id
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
	s.insertRequest(request{id: queueQueued, qualifiedID: shortSlug + "-rr-4", number: 4, state: requests.Queued,
		created: instant(-60), updated: instant(-60)})
	s.exec(`update release_request set queued_behind = $1 where id = $2`, queueNext, queueQueued)
	waiting := "Waiting: target " + targetName + " has 4000 of 10000 MB free"
	runs := []run{
		// csa-rr-1: its test failed once, then passed in 300 s: the time
		// the others' tests are expected to take.
		{id: 300, worktree: 31, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: checkout.StepFailed,
			memoryMB: 6000, started: ptr(-4000), finished: ptr(-3900), exitCode: ptr(1), failure: ptr(checkout.FailStep),
			detail: ptr("It exited with 1."), placed: true},
		{id: 301, worktree: 31, generation: 2, position: 0, phase: string(dsl.Checkout), name: "checkout", state: checkout.StepSucceeded,
			started: ptr(-3500), finished: ptr(-3440), exitCode: ptr(0), placed: true},
		{id: 302, worktree: 31, generation: 2, position: 1, phase: string(dsl.Build), name: "npm test", state: checkout.StepSucceeded,
			memoryMB: 6000, started: ptr(-3400), finished: ptr(-3100), exitCode: ptr(0), placed: true},
		// csa-rr-2: its test runs; its report waits for it.
		{id: 311, worktree: 32, generation: 1, position: 0, phase: string(dsl.Checkout), name: "checkout", state: checkout.StepSucceeded,
			started: ptr(0), finished: ptr(30), exitCode: ptr(0), placed: true},
		{id: runningStep, worktree: 32, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: checkout.StepRunning,
			memoryMB: 6000, started: ptr(40), placed: true},
		{id: 313, worktree: 32, generation: 1, position: 2, phase: string(dsl.Build), name: "submit reports", state: checkout.StepQueued},
		// csa-rr-3: its test waits for release memory on the same target.
		{id: 321, worktree: 33, generation: 1, position: 0, phase: string(dsl.Checkout), name: "checkout", state: checkout.StepSucceeded,
			started: ptr(10), finished: ptr(50), exitCode: ptr(0), placed: true},
		{id: nextStep, worktree: 33, generation: 1, position: 1, phase: string(dsl.Build), name: "npm test", state: checkout.StepLeased,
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
		if r.state == checkout.StepRunning || r.state == checkout.StepLeased {
			lease = fmt.Sprintf("00000000-0000-4000-8000-%012d", r.id)
		}
		created := instant(-7200)
		if r.worktree != 31 {
			created = at
		}
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, digest,
			state, lease_id, attempt, exit_code, detail, created_at, started_at, finished_at, updated_at, failure, memory_mb,
			target_id, granted_at) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14, $15, $16, $17, $15, $18,
			$19, $20, $16)`,
			r.id, requestOf[r.worktree], r.worktree, r.generation, r.position, r.phase, r.name, string(dsl.OwnerArchetype), foldSHA,
			digest, r.state, lease, r.exitCode, r.detail, created, started, finished, r.failure, r.memoryMB, target)
	}
}
