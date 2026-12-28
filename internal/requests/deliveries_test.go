package requests_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// A request that knows no name of its repository: the delivery names it by its
// id, and the state event leaves the name out, since qits-maintenance would
// store the id as one (qits-4928).
func TestTheEventsOfARequestWithoutARepositoryName(t *testing.T) {
	env, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	if _, err := env.Deps.DB.Exec(ctx, "update release_request set repo_name = null where id = $1", v.ID); err != nil {
		t.Fatal(err)
	}
	env.Bus.Reset()
	if _, err := s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
		t.Fatal(err)
	}
	states, moved := env.Bus.Of(events.NameStateChanged), env.Bus.Of(events.NameBranchDeliveryChanged)
	if len(states) != 1 || len(moved) != 1 {
		t.Fatalf("%v", env.Bus.Names())
	}
	raw, _ := json.Marshal(states[0].Payload)
	if strings.Contains(string(raw), "repoName") || strings.Contains(string(raw), repo) || !strings.Contains(string(raw), `"ci-rr-1"`) {
		t.Errorf("%s", raw)
	}
	if e := moved[0].Payload.(events.BranchDeliveryChanged); e.Repository != repo || e.QualifiedID != "ci-rr-1" {
		t.Errorf("%+v", e)
	}
}

// An event names its project by the slug and its repository by the name alone,
// and by the id where the request knows none and a reader needs one (qits-4928).
func TestAnEventNamesItsProjectAndRepositoryOneWay(t *testing.T) {
	for _, tc := range []struct{ slug, project, name, repo any }{{"qits", nil, "qits-ci-service", nil}, {nil, "p1", nil, repo}} {
		env, s, gh := stallSetup(t)
		v := open(t, s, branch(gh, "ticket/qits-1")).Request
		open(t, s, branch(gh, "ticket/qits-2"))
		if _, err := env.Deps.DB.Exec(ctx, "update release_request set project_slug = $2, repo_name = $3 where id = $1", v.ID, tc.slug, tc.name); err != nil {
			t.Fatal(err)
		}
		standIn(t, env, v.ID, requests.Ready, 3*time.Hour)
		env.Bus.Reset()
		if err := s.StallPass(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.StartThread(ctx, repo, v.ID, "Why?", nil, alice); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Move(ctx, repo, v.QualifiedID, "ticket/qits-2", "later", system); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Withdraw(ctx, repo, v.ID, "", system); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{events.NameStalled, events.NameThreadCommented, events.NameStateChanged, events.NameBranchDeliveryChanged,
			events.NameChanged, events.NameSourceMoved, events.NameThreadResolved} {
			seen := false
			for _, ev := range env.Bus.Of(name) {
				raw, _ := json.Marshal(ev.Payload)
				var e map[string]any
				_ = json.Unmarshal(raw, &e)
				if of := e["releaseRequestQualifiedId"]; of != nil && of != v.QualifiedID || e["qualifiedId"] != nil && e["qualifiedId"] != v.QualifiedID {
					continue // the queued request's
				}
				seen = true
				if e["projectSlug"] != tc.slug || e["projectId"] != tc.project {
					t.Errorf("%s of a request with the slug %v: %s", name, tc.slug, raw)
				}
				id := tc.repo
				if name != events.NameChanged {
					id = nil
				}
				if e["repoId"] != id || name != events.NameBranchDeliveryChanged && name != events.NameThreadCommented && e["repoName"] != tc.name {
					t.Errorf("%s of a request with the repository name %v: %s", name, tc.name, raw)
				}
				for _, technical := range []string{"releaseRequestId", "requestId", "fromRequestId", "toRequestId"} {
					if e[technical] != nil {
						t.Errorf("%s has %s: %s", name, technical, raw)
					}
				}
			}
			if !seen {
				t.Fatalf("no %s in %v", name, env.Bus.Names())
			}
		}
	}
}

func TestBranchDeliveriesLifecycleAndEverywhere(t *testing.T) {
	env := testkit.Start(t)
	s, gh := env.Deps.Requests, env.Githost
	gh.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-alpha-service", ShortSlug: "alp"})
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-beta-service", ShortSlug: "bet"})
	gh.AddRepository(testkit.Repo{ID: "r3", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-agent-config", ShortSlug: "cfg"})
	gh.Push("r1", "ticket/qits-100")
	gh.Push("r2", "ticket/qits-100")
	gh.Push("r3", "ticket/qits-100")

	// Ledger-only PUSHED on r2 and r3 (never announces BranchDeliveryChanged).
	if err := s.BranchMoved(ctx, "r2", "ticket/qits-100"); err != nil {
		t.Fatal(err)
	}
	if err := s.BranchMoved(ctx, "r3", "ticket/qits-100"); err != nil {
		t.Fatal(err)
	}
	if len(env.Bus.Of(events.NameBranchDeliveryChanged)) != 0 {
		t.Fatalf("PUSHED must not announce BranchDeliveryChanged")
	}

	agent := requests.Caller{Principal: "agent-1", Roles: []string{"qits:admin-agent"}}
	admin := requests.Caller{Principal: "admin", Roles: []string{"qits:admin"}}

	// Open on r1 -> JOINED with addedBy; r2 is still PUSHED so everywhere == PUSHED.
	asked, err := s.Open(ctx, "r1", "ticket/qits-100", "", agent)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.BranchDeliveries(ctx, "ticket/qits-100", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Everywhere == nil || *got.Everywhere != requests.DeliveryPushed {
		t.Fatalf("everywhere = %v, want PUSHED", got.Everywhere)
	}
	if len(got.Deliveries) != 3 {
		t.Fatalf("deliveries = %d, want 3", len(got.Deliveries))
	}

	// Filtering by repository narrows deliveries, never everywhere.
	narrow, err := s.BranchDeliveries(ctx, "ticket/qits-100", "qits-alpha-service", "qits")
	if err != nil {
		t.Fatal(err)
	}
	if narrow.Everywhere == nil || *narrow.Everywhere != requests.DeliveryPushed || len(narrow.Deliveries) != 1 || narrow.Deliveries[0].Step != requests.DeliveryJoined {
		t.Fatalf("narrow = %+v", narrow)
	}

	// Check BranchDeliveryChanged event payload shape.
	evs := env.Bus.Of(events.NameBranchDeliveryChanged)
	if len(evs) == 0 {
		t.Fatalf("expected BranchDeliveryChanged event on JOINED")
	}
	var payload map[string]any
	raw, _ := json.Marshal(evs[0].Payload)
	_ = json.Unmarshal(raw, &payload)
	if payload["step"] != requests.DeliveryJoined || payload["addedBy"] != "agent-1" || payload["everywhere"] != requests.DeliveryPushed ||
		payload["projectSlug"] != "qits" || payload["projectId"] != nil || payload["qualifiedId"] != asked.Request.QualifiedID ||
		payload["repository"] != "qits-alpha-service" {
		t.Fatalf("unexpected JOINED payload: %s", raw)
	}

	// Open and withdraw r2 -> WITHDRAWN is excluded from everywhere (and r3 is agent-config, also excluded),
	// so everywhere advances to r1's JOINED.
	asked2, err := s.Open(ctx, "r2", "ticket/qits-100", "", agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Withdraw(ctx, "r2", asked2.Request.ID, "not needed", admin); err != nil {
		t.Fatal(err)
	}
	got, err = s.BranchDeliveries(ctx, "ticket/qits-100", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Everywhere == nil || *got.Everywhere != requests.DeliveryJoined {
		t.Fatalf("after r2 withdrawn (r3 is agent-config), everywhere = %v, want JOINED", got.Everywhere)
	}

	// Finalize r1 -> RELEASED then LIVE.
	if err := s.MoveState(ctx, asked.Request.ID, asked.Request.State, requests.Released); err != nil {
		t.Fatal(err)
	}
	got, err = s.BranchDeliveries(ctx, "ticket/qits-100", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Everywhere == nil || *got.Everywhere != requests.DeliveryReleased {
		t.Fatalf("after RELEASED, everywhere = %v, want RELEASED", got.Everywhere)
	}
	if err := s.MoveState(ctx, asked.Request.ID, requests.Released, requests.Finalized); err != nil {
		t.Fatal(err)
	}
	got, err = s.BranchDeliveries(ctx, "ticket/qits-100", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Everywhere == nil || *got.Everywhere != requests.DeliveryLive {
		t.Fatalf("after FINALIZED, everywhere = %v, want LIVE", got.Everywhere)
	}

	// Blank branch is 400.
	if _, err := s.BranchDeliveries(ctx, "", "", ""); err == nil {
		t.Fatal("expected error for empty branch")
	}

	// Verify Move records MOVED.
	gh.Push("r1", "ticket/qits-200")
	gh.Push("r1", "ticket/qits-201")
	m1, err := s.Open(ctx, "r1", "ticket/qits-200", "", agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Join(ctx, "r1", m1.Request.ID, "ticket/qits-201", "", agent); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Move(ctx, "r1", m1.Request.ID, "ticket/qits-201", "defer", admin); err != nil {
		t.Fatal(err)
	}
	movedView, err := s.BranchDeliveries(ctx, "ticket/qits-201", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(movedView.Deliveries) != 1 || movedView.Deliveries[0].Step != requests.DeliveryMoved {
		t.Fatalf("moved = %+v", movedView)
	}
	var steps []string
	for _, ev := range env.Bus.Of(events.NameBranchDeliveryChanged) {
		raw, _ := json.Marshal(ev.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["branch"] == "ticket/qits-201" {
			steps = append(steps, m["step"].(string))
			// A move names both requests, by their qualified ids alone (qits-4928).
			if m["step"] == requests.DeliveryMoved && (m["previousQualifiedId"] != m1.Request.QualifiedID ||
				m["qualifiedId"] != text(movedView.Deliveries[0].QualifiedID) || m["qualifiedId"] == m["previousQualifiedId"]) {
				t.Errorf("the MOVED event %s", raw)
			}
		}
	}
	if !slices.Equal(steps, []string{requests.DeliveryJoined, requests.DeliveryMoved}) {
		t.Fatalf("steps for ticket/qits-201 = %v, want [JOINED MOVED]", steps)
	}
}

// A branch in two projects (qits-5074): without a project the read and the
// event cover both, with one that project alone.
func TestBranchDeliveriesOfTwoProjects(t *testing.T) {
	env := testkit.Start(t)
	s, gh := env.Deps.Requests, env.Githost
	const branch = "epic/qits-300"
	gh.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-alpha-service", ShortSlug: "alp"})
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p2", ProjectSlug: "public", Name: "public-public", ShortSlug: "pub"})
	gh.Push("r1", branch)
	gh.Push("r2", branch)
	agent := requests.Caller{Principal: "agent-1", Roles: []string{"qits:admin-agent"}}
	first, err := s.Open(ctx, "r1", branch, "", agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, "r2", branch, "", agent); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveState(ctx, first.Request.ID, first.Request.State, requests.Released); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveState(ctx, first.Request.ID, requests.Released, requests.Finalized); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		repository, project, everywhere string
		repos                           []string
	}{
		{"", "", requests.DeliveryJoined, []string{"public-public", "qits-alpha-service"}},
		{"qits-alpha-service", "", requests.DeliveryJoined, []string{"qits-alpha-service"}},
		{"", "p1", requests.DeliveryLive, []string{"qits-alpha-service"}},
		{"", "p2", requests.DeliveryJoined, []string{"public-public"}},
	} {
		got, err := s.BranchDeliveries(ctx, branch, tc.repository, tc.project)
		if err != nil {
			t.Fatal(err)
		}
		var repos []string
		for _, d := range got.Deliveries {
			repos = append(repos, d.Repository)
		}
		slices.Sort(repos)
		if got.Everywhere == nil || *got.Everywhere != tc.everywhere || !slices.Equal(repos, tc.repos) {
			t.Errorf("repository %q, project %q = %+v, want %s in %v", tc.repository, tc.project, got, tc.everywhere, tc.repos)
		}
	}

	live := 0
	for _, ev := range env.Bus.Of(events.NameBranchDeliveryChanged) {
		raw, _ := json.Marshal(ev.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if m["step"] != requests.DeliveryLive {
			continue
		}
		live++
		if m["repository"] != "qits-alpha-service" || m["everywhere"] != requests.DeliveryJoined {
			t.Errorf("the LIVE event %s, want everywhere JOINED", raw)
		}
	}
	if live != 1 {
		t.Errorf("%d LIVE events, want 1", live)
	}
}
