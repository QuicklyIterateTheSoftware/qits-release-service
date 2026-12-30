package requests_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// takesPart names principal as a participant of every request whose id starts
// with prefix.
func takesPart(t *testing.T, env *testkit.Env, prefix, principal string) {
	t.Helper()
	if _, err := env.Deps.DB.Exec(ctx, `insert into release_request_participant (request_id, principal)
		select id, $2 from release_request where starts_with(id, $1)`, prefix, principal); err != nil {
		t.Fatal(err)
	}
}

// An agent's list is every request it takes part in, whichever of its tokens
// it used and however old the request is, and no other agent's (qits-5254).
func TestProjectListOfAnAgent(t *testing.T) {
	env, s, gh := setup(t)
	const (
		agent = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8"
		other = "01a2aa21-3f3e-7a48-bf37-e1b4e16ad0f8"
	)
	opened := open(t, s, branch(gh, "ticket/qits-1")).Request.ID
	takesPart(t, env, opened, "tok-workspace-agent-01a2aa21-3f3d-7a48-5MFQbQB1Zg3BPVePQuQyZw")
	takesPart(t, env, opened, "tok-project-agent-qits-developer")
	endedRequests(t, env, repo, "qits-ci-service", "mine-", 1000, requests.ProjectEndedLimit+5)
	takesPart(t, env, "mine-", "tok-workspace-agent-01a2aa21-3f3d-7a48-sHaoh_5sgQq4iNj6TLG3lg")
	endedRequests(t, env, "r2", "qits-cd-service", "other-", 1000, 3)
	takesPart(t, env, "other-", "tok-workspace-agent-01a2aa21-3f3e-7a48-Suf0rfjITMU_U66S-zAqew")

	list := func(l requests.ProjectList) []requests.View {
		t.Helper()
		views, err := s.ListProject(ctx, "p1", l)
		if err != nil {
			t.Fatal(err)
		}
		return views
	}
	all := list(requests.ProjectList{State: "all", Agent: agent})
	if open, ended := checkAnswer(t, all); open != 1 || ended != requests.ProjectEndedLimit+5 || all[0].ID != opened {
		t.Fatalf("the agent's: %d open, %d ended", open, ended)
	}
	if got := list(requests.ProjectList{State: "all", Agent: "01A2AA21-3F3D-7A48-BF37-E1B4E16AD0F8"}); len(got) != len(all) {
		t.Fatalf("its id in capitals: %d, want %d", len(got), len(all))
	}
	if got := list(requests.ProjectList{Agent: agent}); len(got) != 1+requests.RecentFinalizedLimit {
		t.Fatalf("no state: %d", len(got))
	}
	if got := list(requests.ProjectList{State: "all", Agent: agent, Limit: 3}); !slices.Equal(ids(got), ids(all[:3])) {
		t.Fatalf("limit: %v", ids(got))
	}
	if got := list(requests.ProjectList{State: "all", Agent: other}); len(got) != 3 {
		t.Fatalf("another agent's: %v", ids(got))
	}
	if got := list(requests.ProjectList{State: "all", Agent: other, Repository: repo}); len(got) != 0 {
		t.Fatalf("another agent's in this repository: %v", ids(got))
	}
	if got := list(requests.ProjectList{State: "all", Agent: "developer"}); !slices.Equal(ids(got), []string{opened}) {
		t.Fatalf("a long-running agent's: %v", ids(got))
	}
	// An agent of another project is found by the slug in its subject, whether
	// that project has a request (names) or only a repository (fresh), and by
	// its stored id under any name. A stored id decides before the subject.
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.AddRepository(testkit.Repo{ID: "f1", ProjectID: "p3", ProjectSlug: "fresh", Name: "fresh-service", ShortSlug: "fr"})
	env.Githost.Push("n1", "ticket/names-1")
	if _, err := s.Open(ctx, "n1", "ticket/names-1", "", system); err != nil {
		t.Fatal(err)
	}
	takesPart(t, env, opened, "tok-project-agent-names-builder")
	takesPart(t, env, opened, "tok-project-agent-fresh-painter")
	const standing, taken = "01a2aa21-3f40-7a48-bf37-e1b4e16ad0f8", "01a2aa21-3f41-7a48-bf37-e1b4e16ad0f8"
	if _, err := env.Deps.DB.Exec(ctx, `update release_request_participant set agent_id = $1 where principal = 'tok-project-agent-names-builder'`, standing); err != nil {
		t.Fatal(err)
	}
	takesPart(t, env, opened, "tok-workspace-agent-01a2aa21-3f41-7a48-x")
	if _, err := env.Deps.DB.Exec(ctx, `update release_request_participant set agent_id = $1 where principal = 'tok-workspace-agent-01a2aa21-3f41-7a48-x'`, other); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"builder", "painter", standing, strings.ToUpper(standing)} {
		if got := list(requests.ProjectList{State: "all", Agent: a}); !slices.Equal(ids(got), []string{opened}) {
			t.Fatalf("%s: %v", a, ids(got))
		}
	}
	if got := list(requests.ProjectList{State: "all", Agent: taken}); len(got) != 0 {
		t.Fatalf("a row of another agent's id: %v", ids(got))
	}
	// Without qits-projects the projects with a request are known.
	s.Projects = nil
	if got := list(requests.ProjectList{State: "all", Agent: "builder"}); len(got) != 1 {
		t.Fatalf("without qits-projects: %v", ids(got))
	}
	for _, nobody := range []string{"01a2aa21-0000-7a48-bf37-e1b4e16ad0f8", "01a2aa21", "dev", "%"} {
		if got := list(requests.ProjectList{State: "all", Agent: nobody}); len(got) != 0 {
			t.Fatalf("%s: %v", nobody, ids(got))
		}
	}
}

// An agent's list of all projects is its lists of the single projects together
// (qits-5418), each request with its project, and is never cut without a word:
// every open one, and the newest ended ones up to the project list's limit.
func TestListOfAnAgentInAllProjects(t *testing.T) {
	env, s, gh := setup(t)
	const (
		agent = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8"
		token = "tok-workspace-agent-01a2aa21-3f3d-7a48-x"
	)
	here := open(t, s, branch(gh, "ticket/qits-1")).Request.ID
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.Push("n1", "ticket/names-1")
	asked, err := s.Open(ctx, "n1", "ticket/names-1", "", system)
	if err != nil {
		t.Fatal(err)
	}
	there := asked.Request.ID
	takesPart(t, env, there, token)
	list := func(agent, state string, limit int) []requests.View {
		t.Helper()
		views, err := s.ListAcross(ctx, nil, agent, "", state, limit)
		if err != nil {
			t.Fatal(err)
		}
		return views
	}
	if got := list(agent, "", 0); !slices.Equal(ids(got), []string{there}) {
		t.Fatalf("the request it has no part in is there: %v", ids(got))
	}
	takesPart(t, env, here, token)
	takesPart(t, env, here, "tok-project-agent-names-builder")
	endedRequests(t, env, repo, "qits-ci-service", "mine-", 1000, requests.ProjectEndedLimit+5)
	takesPart(t, env, "mine-", token)

	slugs := map[string]string{}
	for _, v := range list(agent, "", 0) {
		if v.ProjectSlug != nil {
			slugs[v.ID] = *v.ProjectSlug
		}
	}
	if len(slugs) != 2+requests.RecentFinalizedLimit || slugs[here] != "qits" || slugs[there] != "names" {
		t.Fatalf("no state: %v", slugs)
	}
	// The list of one project has only that project's.
	for _, project := range []string{"p2", "names"} {
		if got, err := s.ListProject(ctx, project, requests.ProjectList{State: "all", Agent: agent}); err != nil || !slices.Equal(ids(got), []string{there}) {
			t.Fatalf("the list of %s: %v %v", project, ids(got), err)
		}
	}
	// An open request stands first, however long ago it changed.
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set updated_at = '2026-11-01T00:00:00Z' where id in ($1, $2)`, here, there); err != nil {
		t.Fatal(err)
	}
	all := list(agent, "all", 0)
	if open, ended := checkAnswer(t, all); open != 2 || ended != requests.ProjectEndedLimit {
		t.Fatalf("without a limit: %d open, %d ended", open, ended)
	}
	if got := list(agent, "all", 1000); len(got) != 2+requests.ProjectEndedLimit+5 || !slices.Equal(ids(got[:len(all)]), ids(all)) {
		t.Fatalf("a limit reads further: %d", len(got))
	}
	if got := list(agent, "all", 3); !slices.Equal(ids(got), ids(all[:3])) {
		t.Fatalf("limit: %v", ids(got))
	}
	if got := list(agent, "all", 1); !slices.Equal(ids(got), ids(all[:1])) {
		t.Fatalf("a limit below the open ones: %v", ids(got))
	}
	if got := list("builder", "all", 0); !slices.Equal(ids(got), []string{here}) {
		t.Fatalf("a long-running agent of another project: %v", ids(got))
	}
	for agent, state := range map[string]string{"": "nonsense", "builder": "nonsense"} {
		var p *requests.Problem
		if _, err := s.ListAcross(ctx, nil, agent, "", state, 0); !errors.As(err, &p) || p.Status != http.StatusBadRequest {
			t.Fatalf("agent %q, state %q: %v", agent, state, err)
		}
	}
}

func TestListOfAParticipantInAllProjects(t *testing.T) {
	env, s, gh := setup(t)
	const personID = "00000000-0000-4000-8000-0000000000aa"
	here := open(t, s, branch(gh, "ticket/qits-1")).Request.ID
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.Push("n1", "ticket/names-1")
	asked, err := s.Open(ctx, "n1", "ticket/names-1", "", system)
	if err != nil {
		t.Fatal(err)
	}
	there := asked.Request.ID
	takesPart(t, env, there, personID)
	views, err := s.ListAcross(ctx, nil, "", strings.ToUpper(personID), "all", 0)
	if err != nil || !slices.Equal(ids(views), []string{there}) {
		t.Fatalf("participant across all: %v %v", ids(views), err)
	}
	takesPart(t, env, here, personID)
	if got, err := s.ListProject(ctx, "names", requests.ProjectList{State: "all", Participant: personID}); err != nil || !slices.Equal(ids(got), []string{there}) {
		t.Fatalf("participant in one project: %v %v", ids(got), err)
	}
	var p *requests.Problem
	if _, err := s.ListAcross(ctx, nil, "builder", personID, "all", 0); !errors.As(err, &p) || p.Status != http.StatusBadRequest {
		t.Fatalf("agent + participant: %v", err)
	}
	if _, err := s.ListProject(ctx, "names", requests.ProjectList{Last: true, Participant: personID}); !errors.As(err, &p) || p.Status != http.StatusBadRequest {
		t.Fatalf("last + participant: %v", err)
	}
}
