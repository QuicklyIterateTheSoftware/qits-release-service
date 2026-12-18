package requests_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// releasedWithAFailedPublish brings a request of repo to RELEASED with its
// publish phase failed, as qmais-rr-49 stood (qits-4157).
func releasedWithAFailedPublish(t *testing.T, s *requests.Service, gh *testkit.Githost) requests.View {
	t.Helper()
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	v := toReady(t, s, gh)
	s.Publish = publishing{state: requests.PhaseFailed, detail: "publish/stage artifacts failed"}
	forceDue(t, s, v.ID)
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StagePublishing {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	return got
}

// A repository deleted from its project ends its requests: the RELEASED
// one whose publish failed and the open one queued behind nothing alike,
// withdrawn naming the retirement, their releases superseded. A request
// of a repository still in the project is untouched.
func TestARetiredRepositorysRequestsEnd(t *testing.T) {
	_, s, gh := releasing(t)
	released := releasedWithAFailedPublish(t, s, gh)
	queued := open(t, s, branch(gh, "ticket/qits-2")).Request

	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-beta-service", ShortSlug: "bet"})
	gh.Push("r2", "ticket/qits-100")
	live, err := s.Open(ctx, "r2", "ticket/qits-100", "", system)
	if err != nil {
		t.Fatal(err)
	}

	// While the repository stands, the pass ends nothing.
	if err := s.RetirePass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, released.ID); got.State != requests.Released {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}

	gh.RemoveRepository(repo)
	if err := s.RetirePass(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{released.ID, queued.ID} {
		got := get(t, s, id)
		if got.State != requests.Withdrawn ||
			text(got.Detail) != "Withdrawn: its repository qits-ci-service was deleted from its project, so the request ends." {
			t.Fatalf("%s: %s %s", got.QualifiedID, got.State, text(got.Detail))
		}
	}
	if got := get(t, s, released.ID); got.Release.Stage != requests.StageSuperseded || !strings.Contains(text(got.Release.Detail), "deleted from its project") {
		t.Fatalf("%+v", got.Release)
	}
	// A later release pass leaves the superseded release alone.
	pass(t, s)
	if got := get(t, s, released.ID); got.State != requests.Withdrawn || got.Release.Stage != requests.StageSuperseded {
		t.Fatalf("%s %+v", got.State, got.Release)
	}

	other, err := s.Get(ctx, "r2", live.Request.ID)
	if err != nil {
		t.Fatal(err)
	}
	if other.State != live.Request.State || other.Detail != nil && strings.Contains(*other.Detail, "Withdrawn") {
		t.Fatalf("a live repository's request moved: %s %s", other.State, text(other.Detail))
	}
}

// An archived repository is retired too.
func TestAnArchivedRepositorysRequestsEnd(t *testing.T) {
	_, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.SetArchived(repo, true)
	if err := s.RetirePass(ctx); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, v.ID); got.State != requests.Withdrawn || !strings.Contains(text(got.Detail), "qits-ci-service was archived") {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
}

// A githost that does not answer retires nothing.
func TestRetirementWaitsForTheGithost(t *testing.T) {
	_, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Down(true)
	defer gh.Down(false)
	if err := s.RetirePass(ctx); err != nil {
		t.Fatal(err)
	}
	gh.Down(false)
	if got := get(t, s, v.ID); got.State == requests.Withdrawn {
		t.Fatalf("%s %s", got.State, text(got.Detail))
	}
}
