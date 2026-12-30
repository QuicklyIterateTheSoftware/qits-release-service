package requests_test

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// Lists over several projects (qits-5892).

// leased makes every other running step of the seed one that waits for its lease.
func leased(t *testing.T, env *testkit.Env) {
	t.Helper()
	if _, err := env.Deps.DB.Exec(ctx, `update release_step_run set state = 'LEASED', granted_at = null, started_at = null where state = 'RUNNING' and id % 3 > 0`); err != nil {
		t.Fatal(err)
	}
}

// unplaced is v without what alone depends on the queue it is placed in: its
// number there and the times predicted from the steps before it.
func unplaced(t *testing.T, v requests.View) string {
	t.Helper()
	v.Queue.Position, v.Queue.PredictedStartAt, v.Queue.PredictedFinishAt = nil, nil, nil
	return asJSON(t, v)
}

// The merged list is the lists of the projects put together: each request once,
// with the state, gates, approvals, reasons and placement it has in its own
// project's list and on its page; and the next ones are numbered through.
func TestTheListOfSeveralProjects(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	leased(t, env)
	for _, state := range []string{"", "all", "FOLDED", "FINALIZED", "RELEASED"} {
		limit := 0
		if state != "" {
			limit = 1000
		}
		want, open := map[string]requests.View{}, 0
		for _, p := range []string{"p1", "p2"} {
			list, err := s.ListProject(ctx, p, requests.ProjectList{State: state, Limit: limit})
			if err != nil {
				t.Fatal(err)
			}
			one, err := s.ListAcross(ctx, []string{p}, "", "", state, limit)
			if err != nil {
				t.Fatal(err)
			}
			if asJSON(t, one) != asJSON(t, list) {
				t.Errorf("state %q: the list of %s alone is not its own", state, p)
			}
			for _, v := range list {
				want[v.ID] = v
				if slices.Contains(requests.ListedOpenStates, v.State) {
					open++
				}
			}
		}
		all, err := s.ListAcross(ctx, nil, "", "", state, limit)
		if err != nil {
			t.Fatal(err)
		}
		both, err := s.ListAcross(ctx, []string{"other", "p1"}, "", "", state, limit)
		if err != nil {
			t.Fatal(err)
		}
		if asJSON(t, all) != asJSON(t, both) {
			t.Errorf("state %q: every project named is not all of them", state)
		}
		expected := len(want)
		if state == "" { // the newest finalized ones of both together
			expected = open + requests.RecentFinalizedLimit
		}
		if len(all) != expected {
			t.Fatalf("state %q: %d requests, want %d", state, len(all), expected)
		}
		var next []int32
		seen, slugs := map[string]bool{}, map[string]int{}
		for _, v := range all {
			own, ok := want[v.ID]
			if !ok || seen[v.ID] {
				t.Fatalf("state %q: %s is in no list of a project, or twice", state, v.ID)
			}
			seen[v.ID] = true
			if got, own := unplaced(t, v), unplaced(t, own); got != own {
				t.Fatalf("state %q: %s:\n%s\nin its project's list:\n%s", state, v.ID, got, own)
			}
			if v.Queue.Group == queue.Next {
				next = append(next, *v.Queue.Position)
				slugs[*v.ProjectSlug]++
			}
		}
		for i, p := range next {
			if p <= 0 || i > 0 && p <= next[i-1] {
				t.Fatalf("state %q: the next ones are %v", state, next)
			}
		}
		if state != "FINALIZED" && state != "RELEASED" && len(slugs) != 2 {
			t.Fatalf("state %q: next are %v: the case proves little", state, slugs)
		}
		if state == "" && int(next[len(next)-1]) != len(next) {
			t.Fatalf("the next ones are not numbered through: %v", next)
		}
	}
	// The places of the same projects are the list's, and those of one its own.
	for _, projects := range [][]string{nil, {"p2"}, {"p1", "p2"}} {
		list, err := s.ListAcross(ctx, projects, "", "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		list = list[:min(len(list), requests.PlacesLimit)]
		var names []string
		var want []apigen.ReleaseRequestPlaceDto
		for _, v := range list {
			names = append(names, v.QualifiedID)
			want = append(want, apigen.ReleaseRequestPlaceDto{QualifiedID: v.QualifiedID, Queue: v.Queue, Placement: v.Placement})
		}
		got, err := s.Places(ctx, projects, names)
		if err != nil || len(got) != len(want) {
			t.Fatalf("%d places in %v, want %d, %v", len(got), projects, len(want), err)
		}
		for i := range got {
			if got, want := asJSON(t, got[i]), asJSON(t, want[i]); got != want {
				t.Fatalf("a place in %v is not its list's:\n%s\n%s", projects, got, want)
			}
		}
	}
	// Without a limit the ended ones end at the same number as a project's.
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = 'WITHDRAWN' where state <> 'FINALIZED'`); err != nil {
		t.Fatal(err)
	}
	if all, err := s.ListAcross(ctx, nil, "", "", "all", 0); err != nil || len(all) != requests.ProjectEndedLimit {
		t.Fatalf("%d ended ones, %v", len(all), err)
	}
}

// The merged list reads each of its queries once, as a project's does: one plan,
// not one for each project.
func TestTheListOfSeveralProjectsSendsEachQueryOnce(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	counted := &countedQueries{count: map[string]int{}}
	cfg := s.DB.Config()
	cfg.ConnConfig.Tracer = counted
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s.DB = pool
	for _, projects := range [][]string{nil, {"p1", "p2"}} {
		counted.count = map[string]int{}
		if list, err := s.ListAcross(ctx, projects, "", "", "", 0); err != nil || len(list) < 12 {
			t.Fatal(len(list), err)
		}
		for name, n := range counted.count {
			if n > 1 || len(counted.count) < 5 {
				t.Errorf("%v: %s %d times", projects, name, n)
			}
		}
	}
}

// An agent's list of all projects keeps the places of each project (qits-5418);
// over projects that are named it stands in their one queue.
func TestAnAgentsListOverNamedProjects(t *testing.T) {
	env, _, _ := setup(t)
	s := seeded(t, env, 300, 12)
	leased(t, env)
	const agent = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8"
	takesPart(t, env, "seed-", "tok-workspace-agent-01a2aa21-3f3d-7a48-x")
	list := func(projects ...string) map[string]requests.View {
		t.Helper()
		views, err := s.ListAcross(ctx, projects, agent, "", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]requests.View{}
		for _, v := range views {
			out[v.ID] = v
		}
		return out
	}
	alone, named := list(), list("p1", "p2")
	twice, numbers := 0, map[string]bool{}
	for id, v := range alone {
		own := list(v.ProjectID)[id]
		if asJSON(t, v) != asJSON(t, own) {
			t.Fatalf("%s is not as in the list of its project", id)
		}
		if v.Queue.Position != nil && numbers[fmt.Sprint(*v.Queue.Position)] {
			twice++
		}
		if v.Queue.Position != nil {
			numbers[fmt.Sprint(*v.Queue.Position)] = true
		}
	}
	numbers = map[string]bool{}
	for id, v := range named {
		if v.Queue.Position == nil {
			continue
		}
		if n := fmt.Sprint(*v.Queue.Position); numbers[n] {
			t.Fatalf("%s: %s twice", id, n)
		} else {
			numbers[n] = true
		}
	}
	if twice == 0 || len(named) != len(alone) || len(numbers) < 3 {
		t.Fatalf("the case proves little: %d twice, %d and %d requests, %d numbers", twice, len(alone), len(named), len(numbers))
	}
}

// What a filter names is one project each, or refused: never every project.
func TestTheProjectsOfAFilter(t *testing.T) {
	env, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	env.Githost.AddRepository(testkit.Repo{ID: "n1", ProjectID: "p2", ProjectSlug: "names", Name: "names-service", ShortSlug: "svc"})
	env.Githost.Push("n1", "ticket/names-1")
	if _, err := s.Open(ctx, "n1", "ticket/names-1", "", system); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		refs, want []string
		status     int
	}{
		{nil, nil, 0},
		{[]string{"qits"}, []string{"p1"}, 0},
		{[]string{"names", "qits"}, []string{"p1", "p2"}, 0},
		{[]string{"qits", " qits ", "p1", "names"}, []string{"p1", "p2"}, 0},
		{[]string{"nobody"}, nil, http.StatusNotFound},
		{[]string{"qits", "nobody"}, nil, http.StatusNotFound},
		{[]string{""}, nil, http.StatusBadRequest},
		{[]string{"qits", " "}, nil, http.StatusBadRequest},
	} {
		got, err := s.ResolveProjects(ctx, c.refs)
		var p *requests.Problem
		errors.As(err, &p)
		if c.status == 0 && (err != nil || !slices.Equal(got, c.want)) || c.status != 0 && (p == nil || p.Status != c.status) {
			t.Errorf("%q: %v %v", c.refs, got, err)
		}
	}
}
