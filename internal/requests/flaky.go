package requests

import (
	"context"
	"encoding/json"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"slices"
)

// FlakyTest is a test that failed and passed on the same commit, after it
// had passed before (qits-4741).
type FlakyTest = apigen.FlakyTestDto

// FlakyTests are a project's, the newest failure first.
type FlakyTests = apigen.ProjectFlakyTestsDto

// ProjectFlakyTests lists the flaky tests of project, an id or a slug.
func (s *Service) ProjectFlakyTests(ctx context.Context, project string) (FlakyTests, error) {
	rows, err := s.queries().ListFlakyTests(ctx, project)
	if err != nil {
		return FlakyTests{}, err
	}
	out := FlakyTests{Tests: []FlakyTest{}}
	for _, r := range rows {
		t := FlakyTest{RepoName: r.RepoName, Name: r.Name, Failures: r.Failures, FirstFailedAt: r.FirstFailedAt.UTC(),
			LastFailedAt: r.LastFailedAt.UTC(), Sha: r.Sha, RequestQualifiedID: r.QualifiedID, Step: r.Step, Lines: []string{}, Ticket: r.Ticket}
		if err := json.Unmarshal(r.Lines, &t.Lines); err != nil {
			return FlakyTests{}, err
		}
		out.Tests = append(out.Tests, t)
	}
	slices.SortStableFunc(out.Tests, func(a, b FlakyTest) int { return b.LastFailedAt.Compare(a.LastFailedAt) })
	return out, nil
}
