package requests_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// listed is a qits-projects that counts how often it is asked.
type listed struct {
	all   []projects.Project
	ids   map[string]string // by slug
	err   error
	asked int
}

func (l *listed) Projects(context.Context) ([]projects.Project, error) {
	l.asked++
	return l.all, l.err
}

func (l *listed) ProjectID(_ context.Context, slug string) (string, error) {
	l.asked++
	if id := l.ids[slug]; id != "" || l.err != nil {
		return id, l.err
	}
	return "", projects.ErrNotFound
}

// The githost names a repository's project by its slug. The id a request is
// stored with is the one qits-projects has for the slug, asked once; what
// the repository's own requests say needs nobody.
func TestTheProjectOfARepository(t *testing.T) {
	env, s, gh := setup(t)
	at := &listed{err: errors.New("down")}
	s.Projects = at
	stored := func() (ids []string) {
		t.Helper()
		rows, err := env.Deps.DB.Query(ctx, `select project_id from release_request where repo_id = $1 union all
			select project_id from branch_delivery where repo_id = $1 and step = 'PUSHED'`, repo)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		return ids
	}

	// Not known: refused, and nothing is written.
	_, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", system)
	refusal(t, err, http.StatusServiceUnavailable, "qits-projects could not be read to find the project qits")
	at.err = nil
	at.all = []projects.Project{{Slug: "other", Name: "qits"}}
	at.ids = map[string]string{"other": "p9"}
	_, err = s.Open(ctx, repo, "ticket/qits-1", "", system)
	refusal(t, err, http.StatusConflict, "in the project qits, which qits-projects does not have")
	if got := stored(); len(got) != 0 {
		t.Fatalf("stored %v", got)
	}

	at.ids["qits"] = "p1"
	open(t, s, "ticket/qits-1")
	if got := stored(); len(got) != 1 || got[0] != "p1" {
		t.Fatalf("stored %v", got)
	}
	// From here the repository's own request answers.
	at.err, at.asked = errors.New("down"), 0
	open(t, s, branch(gh, "ticket/qits-2"))
	if at.asked != 0 {
		t.Fatalf("asked %d times", at.asked)
	}
}

// A repository whose project's slug the githost does not know is in the
// project of its own requests, and without one in none.
func TestTheProjectOfARepositoryWithoutASlug(t *testing.T) {
	env, s, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: "bare", ProjectID: "p7", Name: "bare", ShortSlug: "ba"})
	_, err := s.Open(ctx, "bare", "main", "", system)
	refusal(t, err, http.StatusConflict, "knows no project slug for repository bare")
	if _, err := env.Deps.DB.Exec(ctx, `insert into branch_delivery (project_id, repo_id, repo_name, branch, step, changed_at)
		values ('p7', 'bare', 'bare', 'ticket/qits-0', 'WITHDRAWN', now())`); err != nil {
		t.Fatal(err)
	}
	a, err := s.Open(ctx, "bare", "main", "", system)
	if err != nil {
		t.Fatal(err)
	}
	var id string
	if err := env.Deps.DB.QueryRow(ctx, `select project_id from release_request where id = $1`, a.Request.ID).Scan(&id); err != nil || id != "p7" {
		t.Fatalf("project %s %v", id, err)
	}
	// A bound agent of another project is refused by that id.
	var p *requests.Problem
	_, err = s.Open(ctx, "bare", "ticket/qits-3", "", requests.Caller{Roles: []string{"qits:agent"}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-4"}})
	if !errors.As(err, &p) || p.Status != http.StatusForbidden {
		t.Fatalf("%v", err)
	}
}
