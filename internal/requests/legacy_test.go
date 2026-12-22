package requests_test

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// legacyRequest stores an old qits-projects request as V0049 imports it
// (qits-4314), finalized with a release, but with its refs not marked
// deleted and its timing valid, so only the legacy mark keeps it out.
func legacyRequest(t *testing.T, env *testkit.Env, id, repoID, repoName string, number int, version string) {
	t.Helper()
	qid := repoName + "-rr-" + strconv.Itoa(number)
	at := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC).Add(time.Duration(number) * time.Minute)
	fold := id + "000000000000000000000000000000000000000"
	fold = fold[:40]
	if _, err := env.Deps.DB.Exec(ctx, `
		insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
			main_branch, fold_branch, state, merged_sha, version, created_at, updated_at, attempt_started_at,
			attempt_finished_at, state_since, legacy)
		values ($1, 'p1', 'qits', $2, $3, '', $4, $5::varchar, 'main', 'release/' || $5::varchar, 'FINALIZED', $6, $7, $8, $8, $8, $8, $8, true)`,
		id, repoID, repoName, number, qid, fold, version, at); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.DB.Exec(ctx, `
		insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at, merged_at)
		values ($1, $2, $3, $4, $5, $5, '{}', $6, $6, $6)`,
		id, fold, requests.ModeReal, requests.StageFinalized, version, at); err != nil {
		t.Fatal(err)
	}
}

func ids(views []requests.View) []string {
	out := make([]string, 0, len(views))
	for _, v := range views {
		out = append(out, v.ID)
	}
	return out
}

// Legacy requests are history only (qits-4314): listed and found, but never
// a repository's last release, never owing a ref cleanup, never in a
// timing estimate, and their numbers never hold up a new request's.
func TestLegacyRequestsAreHistoryOnly(t *testing.T) {
	env, s, gh := setup(t)
	// r1 had old requests 1 and 2; r-gone was retired with qits-projects.
	legacyRequest(t, env, "old-1", repo, "qits-ci-service", 1, "2026.1101.1")
	legacyRequest(t, env, "old-2", repo, "qits-ci-service", 2, "2026.1101.2")
	legacyRequest(t, env, "old-9", "r-gone", "qits-gone-service", 1, "2026.1101.9")

	// No card for any repository: neither has a request of the service's.
	last, err := s.LastReleases(ctx, "p1")
	if err != nil || len(last) != 0 {
		t.Fatalf("last releases %v %v", ids(last), err)
	}
	// No ref of theirs is deleted, even one the githost still has.
	gh.Push(repo, "release/qits-ci-service-rr-1")
	if err := s.DeleteEndedRefs(ctx); err != nil || len(gh.Deleted()) != 0 {
		t.Fatalf("legacy refs deleted: %v %v", err, gh.Deleted())
	}
	var swept int
	if err := env.Deps.DB.QueryRow(ctx, `select count(*) from release_request
		where legacy and (refs_deleted_at is not null or refs_attempts > 0)`).Scan(&swept); err != nil || swept != 0 {
		t.Fatalf("%d legacy requests swept: %v", swept, err)
	}

	// A new request takes the repository's next number of its own: 1.
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	if r.QualifiedID != "ci-rr-1" {
		t.Fatalf("new request %s", r.QualifiedID)
	}
	// No release time estimate from the old releases.
	if r.P95ReleaseSeconds != nil {
		t.Fatalf("p95 from legacy releases: %d", *r.P95ReleaseSeconds)
	}
	last, err = s.LastReleases(ctx, "p1")
	if err != nil || !slices.Equal(ids(last), []string{r.ID}) {
		t.Fatalf("last releases %v %v", ids(last), err)
	}

	// Listed in the history, found by their qualified ids.
	all, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all"})
	if err != nil {
		t.Fatal(err)
	}
	got := ids(all)
	slices.Sort(got)
	want := []string{"old-1", "old-2", "old-9", r.ID}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	repoAll, err := s.List(ctx, repo, "all")
	if err != nil || len(repoAll) != 3 {
		t.Fatalf("repository history %v %v", ids(repoAll), err)
	}
	old, err := s.GetInProject(ctx, "qits", "QITS-CI-SERVICE-RR-1")
	if err != nil || old.ID != "old-1" || old.State != requests.Finalized {
		t.Fatalf("%+v %v", old, err)
	}
	if v, err := s.GetInProject(ctx, "qits", "ci-rr-1"); err != nil || v.ID != r.ID {
		t.Fatalf("%+v %v", v, err)
	}
}
