package contracts_test

import "time"

// stateFlaky is a project in which one test failed twice and passed on the
// same commit each time, with its ticket filed (qits-4741).
const stateFlaky = "a project with a flaky test"

func (s *states) flakyStates() map[string]func() params {
	return map[string]func() params{
		stateFlaky: func() params {
			s.repository(shortSlug)
			const name = "qits.wohlben.eu/contract-suite/internal/server.TestLease/a_waiting_lease_is_ended"
			at := func(n int) time.Time { return time.Date(2026, 12, 22, 10, n, 0, 0, time.UTC) }
			for i := range 2 {
				s.exec(`insert into release_test_failure (project_id, project_slug, repo_id, repo_name, request_id, qualified_id, step_run_id,
					step, attempt, sha, name, lines, failed_at, passed_at, flaky, reported_at)
					values ($1, $2, $3, $4, $5, $6, $7, 'build', 1, $8, $9, '["lease_test.go:27: got RUNNING, want QUEUED"]', $10, $11, true, $11)`,
					projectID, projectSlug, repoID, repoName, requestID, shortSlug+"-rr-1", 7+i, foldSHA, name, at(10*i), at(10*i+5))
			}
			s.exec(`insert into release_flaky_ticket (repo_id, name, ticket, filed_at) values ($1, $2, $3, $4)`, repoID, name, filedTicket, at(6))
			return params{"projectId": projectID}
		},
	}
}
