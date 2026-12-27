package contracts_test

import (
	"fmt"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// stateUsage: the build failed on a node that was full of other work, that of
// csa-rr-0 (qits-5539).
const stateUsage = "a failed release request with its measured use"

func (s *states) usageStates() map[string]func() params {
	return map[string]func() params{stateUsage: func() params {
		s.useQueueClock()
		s.failed()
		s.insertRequest(request{id: otherRequestID, qualifiedID: shortSlug + "-rr-0", number: 0, state: requests.Folded, mergedSHA: ptr(mainSHA),
			created: instant(-900), updated: instant(-900)})
		// sample is sec seconds in: of the node's 12 cores the container uses
		// one, waits for more half of the time, and writes 1 MB each second.
		sample := func(sec int) string {
			return fmt.Sprintf(`{"at": %q, "cores": 12, "memoryBytes": 32000000000,
				"own": {"cpuMs": %d, "readBytes": 0, "writeBytes": %d, "memoryBytes": %d, "waitCpuMs": %d, "waitDiskMs": 0, "waitMemoryMs": 0},
				"node": {"cpuMs": %d, "readBytes": 0, "writeBytes": %d, "memoryBytes": 20000000000, "waitCpuMs": 0, "waitDiskMs": 0, "waitMemoryMs": 0}}`,
				instant(sec).UTC().Format("2006-01-02T15:04:05Z"), sec*1000, sec*1_000_000, 1_000_000_000+sec*1_000_000, sec*500, sec*12_000, sec*3_000_000)
		}
		points := "[" + sample(0) + "," + sample(30) + "," + sample(60) + "]"
		for lease, id := range map[string]string{"rl-usage-1": requestID, "rl-usage-0": otherRequestID} {
			s.exec(`insert into release_usage (lease_id, request_id, every_seconds, points, started_at, updated_at) values ($1, $2, 30, $3, $5, $4)`,
				lease, id, points, instant(60), instant(0))
		}
		s.exec(`update release_step_run set target_id = $1, usage = $2, started_at = $4, finished_at = $5 where id = $3`,
			targetID, `{"start": `+sample(0)+`, "end": `+sample(60)+`}`, failedStep, instant(0), instant(60))
		s.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, wanted_sha, generation, planned, sha, state, updated_at)
			values (90, $1, 'FOLD', 'fold', 'fold', 'rel/csa-rr-0', $2, 1, 1, $2, 'IN_BUILD', $3)`, otherRequestID, mainSHA, at)
		s.exec(`insert into release_step_run (id, request_id, worktree_id, generation, position, phase, step, owner, sha, state, lease_id, attempt, digest,
			created_at, updated_at, started_at, target_id) values (900, $1, 90, 1, 1, 'build', 'npm test', 'archetype', $2, 'RUNNING', 'step-900-1', 1, '', $3, $3, $3, $4)`,
			otherRequestID, mainSHA, at, targetID)
		return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "qualifiedId": qualifiedID}
	}}
}
