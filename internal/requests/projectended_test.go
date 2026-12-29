package requests_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// endedRequests stores n ended requests of repoID, numbered from first, in
// turn FINALIZED, OBSOLETE and WITHDRAWN; two by two they share an
// updated_at, so the order's tie on the id is read too.
func endedRequests(t *testing.T, env *testkit.Env, repoID, repoName, prefix string, first, n int) {
	t.Helper()
	if _, err := env.Deps.DB.Exec(ctx, `
		insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
			main_branch, fold_branch, state, created_at, updated_at)
		select $1::text || lpad(i::text, 4, '0'), 'p1', 'qits', $2::text, $3::text, 'x', $4::int + i,
			$3::text || '-rr-' || ($4::int + i), 'main', 'rel/' || $1::text || i || '/fold',
			(array['FINALIZED', 'OBSOLETE', 'WITHDRAWN'])[1 + i % 3],
			$6::timestamptz + (i / 2) * interval '1 minute', $6::timestamptz + (i / 2) * interval '1 minute'
		from generate_series(0, $5::int - 1) as i`,
		prefix, repoID, repoName, first, n, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
}

func isOpen(v requests.View) bool { return slices.Contains(requests.ListedOpenStates, v.State) }

func updatedAt(t *testing.T, v requests.View) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, written(v.UpdatedAt))
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// checkAnswer asserts the list's open requests come first and its ended ones
// after them, newest first, ties by id.
func checkAnswer(t *testing.T, list []requests.View) (open, ended int) {
	t.Helper()
	for i, v := range list {
		if isOpen(v) {
			if ended > 0 {
				t.Fatalf("open %s after an ended one at %d", v.ID, i)
			}
			open++
			continue
		}
		if ended > 0 {
			p := list[i-1]
			at, pAt := updatedAt(t, v), updatedAt(t, p)
			if at.After(pAt) || (at.Equal(pAt) && strings.Compare(p.ID, v.ID) > 0) {
				t.Fatalf("ended %s after %s, out of order", v.ID, p.ID)
			}
		}
		ended++
	}
	return open, ended
}

// A project-wide list renders only what it answers (qits-5112): without a
// limit the ProjectEndedLimit newest ended requests and every open one; a
// limit cuts the same order; a repository's list stays whole.
func TestProjectListBoundsEndedRequests(t *testing.T) {
	env, s, gh := setup(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-cd-service", ShortSlug: "cd", Archetype: "SERVICE"})
	gh.Push("r2", "ticket/qits-2")
	other, err := s.Open(ctx, "r2", "ticket/qits-2", "", system)
	if err != nil {
		t.Fatal(err)
	}
	opened := []string{open(t, s, branch(gh, "ticket/qits-1")).Request.ID, other.Request.ID}
	endedRequests(t, env, repo, "qits-ci-service", "end-a-", 1000, requests.ProjectEndedLimit+5)
	endedRequests(t, env, "r2", "qits-cd-service", "end-b-", 1000, 7)
	const allEnded = requests.ProjectEndedLimit + 5 + 7

	full, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all"})
	if err != nil {
		t.Fatal(err)
	}
	open, ended := checkAnswer(t, full)
	if open != len(opened) || ended != requests.ProjectEndedLimit {
		t.Fatalf("project list: %d open, %d ended; want %d and %d", open, ended, len(opened), requests.ProjectEndedLimit)
	}
	for _, id := range opened {
		if !slices.Contains(ids(full), id) {
			t.Fatalf("open %s not listed", id)
		}
	}

	// A limit is the first ones of the same order, whatever it cuts.
	for _, limit := range []int{1, 2, 5, 40} {
		cut, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all", Limit: limit})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(ids(cut), ids(full[:limit])) {
			t.Fatalf("limit %d: %v, want %v", limit, ids(cut), ids(full[:limit]))
		}
	}
	// A limit past the bound reads further, in the same order.
	long, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all", Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if open, ended := checkAnswer(t, long); open != len(opened) || ended != allEnded {
		t.Fatalf("limit 1000: %d open, %d ended; want %d and %d", open, ended, len(opened), allEnded)
	}
	if !slices.Equal(ids(long[:len(full)]), ids(full)) {
		t.Fatal("limit 1000 does not begin with the unlimited list")
	}
	// One ended state alone is bounded the same way.
	withdrawn, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "withdrawn"})
	if err != nil {
		t.Fatal(err)
	}
	allWithdrawn := 0
	for _, v := range long {
		if v.State == requests.Withdrawn {
			allWithdrawn++
		}
	}
	if open, ended := checkAnswer(t, withdrawn); open != 0 || ended != allWithdrawn || ended == 0 {
		t.Fatalf("withdrawn: %d open, %d ended; want 0 and %d", open, ended, allWithdrawn)
	}

	// One repository's history stays whole: r1 has one of the open ones.
	mine, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all", Repository: repo})
	if err != nil {
		t.Fatal(err)
	}
	if open, ended := checkAnswer(t, mine); open != 1 || ended != requests.ProjectEndedLimit+5 {
		t.Fatalf("repository list: %d open, %d ended; want 1 and %d", open, ended, requests.ProjectEndedLimit+5)
	}
	cut, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all", Repository: repo, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(cut), ids(mine[:4])) {
		t.Fatalf("repository limit 4: %v, want %v", ids(cut), ids(mine[:4]))
	}
}

// The query picks the states and the last finalized requests (qits-5573): every
// list is the whole one filtered, in its order, by the project's id and slug.
func TestProjectListIsTheWholeListFiltered(t *testing.T) {
	env, s, _ := setup(t)
	endedRequests(t, env, repo, "qits-ci-service", "End-", 1000, 60) // two by two finalized at one time
	endedRequests(t, env, "r2", "qits-cd-service", "end-", 1000, 31)
	if _, err := env.Deps.DB.Exec(ctx, `
		insert into release_request (id, project_id, project_slug, repo_id, repo_name, short_slug, number, qualified_id,
			main_branch, fold_branch, state, created_at, updated_at)
		select 'open-' || i, 'p1', 'qits', 'r' || i, 'repo-' || i, 'x', i, 'repo-' || i || '-rr-1', 'main', 'rel/' || i || '/fold',
			($1::text[])[1 + i % array_length($1::text[], 1)], now() - i * interval '1 minute', now() - i / 3 * interval '1 minute'
		from generate_series(10, 60) as i
		union all
		select 'other', 'p2', 'other', 'r9', 'repo-9', 'x', 1, 'repo-9-rr-1', 'main', 'rel/other/fold', 'FINALIZED', now(), now()`,
		requests.AllStates); err != nil {
		t.Fatal(err)
	}
	whole, err := s.ListProject(ctx, "p1", requests.ProjectList{State: "all", Limit: 1000})
	if err != nil || len(whole) != 60+31+51 {
		t.Fatalf("%d requests, %v", len(whole), err)
	}
	for _, state := range append([]string{"", "all"}, requests.AllStates...) {
		var want []requests.View
		finalized := 0
		for _, v := range whole {
			keep := state == "all" || v.State == state
			if state == "" {
				if keep = isOpen(v); v.State == requests.Finalized {
					finalized++
					keep = finalized <= requests.RecentFinalizedLimit
				}
			}
			if keep {
				want = append(want, v)
			}
		}
		if len(want) == 0 {
			t.Errorf("state %q answers nothing: the case proves nothing", state)
		}
		for _, project := range []string{"p1", "qits"} {
			for _, limit := range []int{0, 1, 7, 45} {
				got, err := s.ListProject(ctx, project, requests.ProjectList{State: state, Limit: limit})
				if err != nil {
					t.Fatal(err)
				}
				first := want
				if limit > 0 && len(want) > limit {
					first = want[:limit]
				}
				if !slices.Equal(ids(got), ids(first)) {
					t.Errorf("state %q, limit %d of %s: %v, want %v", state, limit, project, ids(got), ids(first))
				}
			}
		}
	}
}
