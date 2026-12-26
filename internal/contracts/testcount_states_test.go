package contracts_test

import (
	"fmt"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// The provider states of a request whose running build step counts its tests
// (qits-5228).
const (
	stateCounted       = "a release request whose running build step counted a part of its tests"
	stateCountedOnce   = "a release request whose running build step counts the tests of its repository for the first time"
	stateCountedFailed = "a release request whose running build step counted failed tests"
)

func (s *states) testCountStates() map[string]func() params {
	counted := func(tests string) func() params {
		return func() params {
			s.building(apigen.ReleaseStepStateRunning.String(), 2048, true)
			s.exec(`update release_step_run set tests = $1 where id = 104`, tests)
			return params{"projectId": projectID, "repoId": repoID, "requestId": requestID, "qualifiedId": qualifiedID, "stepRunId": fmt.Sprint(104)}
		}
	}
	return map[string]func() params{
		stateCounted:     counted(`{"attempt": 1, "run": 1812, "failed": 0, "skipped": 3, "expected": 4019, "failedTests": []}`),
		stateCountedOnce: counted(`{"attempt": 1, "run": 1812, "failed": 0, "skipped": 0, "expected": null, "failedTests": []}`),
		stateCountedFailed: counted(`{"attempt": 1, "run": 1812, "failed": 2, "skipped": 0, "expected": 4019,
			"failedTests": ["src/app/page.spec.ts > shows the count", "qits.wohlben.eu/contract-suite/internal/server TestLease/a_waiting_lease_is_ended"]}`),
	}
}
