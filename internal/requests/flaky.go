package requests

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// FlakyTest is a test that failed and passed on the same commit, after it
// had passed before (qits-4741).
type FlakyTest struct {
	RepoID   string  `json:"repoId"`
	RepoName *string `json:"repoName"`
	Name     string  `json:"name"`
	// Failures is how often it failed so.
	Failures      int32     `json:"failures"`
	FirstFailedAt time.Time `json:"firstFailedAt"`
	LastFailedAt  time.Time `json:"lastFailedAt"`
	// The newest failure: its commit, request, step and error lines.
	Sha                string   `json:"sha"`
	RequestID          string   `json:"requestId"`
	RequestQualifiedID string   `json:"requestQualifiedId"`
	Step               string   `json:"step"`
	Lines              []string `json:"lines"`
	// Ticket is its newest ticket; null until it is filed.
	Ticket *string `json:"ticket"`
}

// FlakyTests are a project's, the newest failure first.
type FlakyTests struct {
	Tests []FlakyTest `json:"tests"`
}

// ProjectFlakyTests lists the flaky tests of project, an id or a slug.
func (s *Service) ProjectFlakyTests(ctx context.Context, project string) (FlakyTests, error) {
	rows, err := s.queries().ListFlakyTests(ctx, project)
	if err != nil {
		return FlakyTests{}, err
	}
	out := FlakyTests{Tests: []FlakyTest{}}
	for _, r := range rows {
		t := FlakyTest{RepoID: r.RepoID, RepoName: r.RepoName, Name: r.Name, Failures: r.Failures, FirstFailedAt: r.FirstFailedAt.UTC(),
			LastFailedAt: r.LastFailedAt.UTC(), Sha: r.Sha, RequestID: r.RequestID, RequestQualifiedID: r.QualifiedID, Step: r.Step, Lines: []string{}, Ticket: r.Ticket}
		if err := json.Unmarshal(r.Lines, &t.Lines); err != nil {
			return FlakyTests{}, err
		}
		out.Tests = append(out.Tests, t)
	}
	slices.SortStableFunc(out.Tests, func(a, b FlakyTest) int { return b.LastFailedAt.Compare(a.LastFailedAt) })
	return out, nil
}
