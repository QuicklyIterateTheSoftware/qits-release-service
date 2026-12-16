package requests_test

import (
	"fmt"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// Each repository's last release request (qits-4011): its newest open
// request, else its newest released one with a version; a withdrawn
// request, a released one without a version and another project's are
// never one.
func TestTheLastReleases(t *testing.T) {
	env, s, _ := setup(t)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	n := 0
	insert := func(project, repoID, state string, minute int, version string) string {
		t.Helper()
		n++
		id, fold := fmt.Sprintf("req-%02d", n), fmt.Sprintf("%040d", n)
		qid := fmt.Sprintf("x-rr-%d", n)
		ts := base.Add(time.Duration(minute) * time.Minute)
		var v *string
		if version != "" {
			v = &version
		}
		if _, err := env.Deps.DB.Exec(ctx, `
			insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
				main_branch, fold_branch, state, merged_sha, version, created_at, updated_at)
			values ($1, $2, $2, $3, $3, 'x', $4, $5, 'main', $6, $7, $8, $9, $10, $10)`,
			id, project, repoID, n, qid, "rel/"+qid+"/fold", state, fold, v, ts); err != nil {
			t.Fatal(err)
		}
		if v != nil {
			if _, err := env.Deps.DB.Exec(ctx, `
				insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at)
				values ($1, $2, $3, $4, $5, $5, '{}', $6, $6)`,
				id, fold, requests.ModeReal, requests.StageFinalized, version, ts); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	// r-open: an open request beats a newer finalized one.
	insert("p1", "r-open", requests.Finalized, 1, "2026.1201.1")
	open := insert("p1", "r-open", requests.Rejected, 2, "")
	insert("p1", "r-open", requests.Finalized, 3, "2026.1201.3")
	// r-released: the newest released one with a version.
	insert("p1", "r-released", requests.Finalized, 1, "2026.1201.1")
	released := insert("p1", "r-released", requests.Released, 2, "2026.1201.2")
	insert("p1", "r-released", requests.Finalized, 3, "")
	insert("p1", "r-released", requests.Withdrawn, 4, "")
	// r-none: nothing to show.
	insert("p1", "r-none", requests.Withdrawn, 1, "")
	// Another project's.
	insert("p2", "r-other", requests.Finalized, 1, "2026.1201.1")

	got, err := s.LastReleases(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"r-open": open, "r-released": released}
	if len(got) != len(want) {
		t.Fatalf("%d requests: %+v", len(got), got)
	}
	for _, v := range got {
		if want[v.RepoID] != v.ID {
			t.Fatalf("%s: %s, want %s", v.RepoID, v.ID, want[v.RepoID])
		}
	}
	if got[1].Version == nil || *got[1].Version != "2026.1201.2" {
		t.Fatalf("the released one's version: %v", got[1].Version)
	}
	if got, err := s.LastReleases(ctx, "nope"); err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}
