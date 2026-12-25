package requests_test

import (
	"slices"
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
	for _, nobody := range []string{"01a2aa21-0000-7a48-bf37-e1b4e16ad0f8", "01a2aa21", "dev", "%"} {
		if got := list(requests.ProjectList{State: "all", Agent: nobody}); len(got) != 0 {
			t.Fatalf("%s: %v", nobody, ids(got))
		}
	}
}
