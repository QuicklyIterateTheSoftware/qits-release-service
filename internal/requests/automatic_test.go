package requests_test

// Who asked for a request (qits-5142): automatic is true while the platform
// alone takes part in it, by itself.

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

var (
	someone  = requests.Caller{Principal: "somebody", CredentialType: "cli", Roles: []string{"qits:admin"}}
	platform = requests.Caller{Principal: "qits-maintenance", Roles: []string{"qits:system"}}
	aBump    = json.RawMessage(`[{"ecosystem":"go","manifestPath":"go.mod","name":"qits.wohlben.eu/x","from":"v0.1","to":"v0.20261204.2"}]`)
)

// asked is what an opener answered, which must have landed as outcome.
func asked(t *testing.T, a requests.Asked, err error, outcome string) requests.View {
	t.Helper()
	if err != nil || a.Placement.Outcome != outcome {
		t.Fatalf("%+v %v, want %s", a.Placement, err, outcome)
	}
	return a.Request
}

func automatic(t *testing.T, v requests.View, want bool) {
	t.Helper()
	if v.Automatic != want {
		t.Fatalf("%s by %v: automatic %v, want %v", v.QualifiedID, v.Participants, v.Automatic, want)
	}
}

// Only an opener that says so makes an automatic request: not its role, and
// not who it is. A dependency bump says so by itself.
func TestWhoOpensAnAutomaticRequest(t *testing.T) {
	for name, c := range map[string]struct {
		open func(*requests.Service, string) (requests.Asked, error)
		want bool
	}{
		"automatic": {func(s *requests.Service, _ string) (requests.Asked, error) {
			return s.OpenAutomatic(ctx, repo, "main", "LOWEST", platform)
		}, true},
		"a bump": {func(s *requests.Service, b string) (requests.Asked, error) {
			return s.AskBump(ctx, repo, b, "", aBump, platform)
		}, true},
		"a bump of main": {func(s *requests.Service, _ string) (requests.Asked, error) {
			return s.AskBump(ctx, repo, "main", "", aBump, platform)
		}, true},
		"the platform": {func(s *requests.Service, _ string) (requests.Asked, error) {
			return s.Open(ctx, repo, "main", "", platform)
		}, false},
		"a SystemCaller": {func(s *requests.Service, b string) (requests.Asked, error) {
			return s.Open(ctx, repo, b, "", requests.SystemCaller("alice"))
		}, false},
		"a person": {func(s *requests.Service, _ string) (requests.Asked, error) {
			return s.Open(ctx, repo, "main", "", someone)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, s, gh := setup(t)
			a, err := c.open(s, branch(gh, "maintenance/bump"))
			v := asked(t, a, err, requests.Created)
			automatic(t, v, c.want)
			automatic(t, get(t, s, v.ID), c.want)
		})
	}
	_, s, _ := setup(t)
	for _, c := range []requests.Caller{alice, {Principal: "a", Roles: []string{"qits:agent"}, Project: "p1"}} {
		refusal(t, ignore(s.OpenAutomatic(ctx, repo, "main", "", c)), http.StatusForbidden, "qits:system")
	}
}

// Asking wins: one that asks for an automatic request makes it asked for,
// and an automatic open that lands on a request somebody asked for changes
// nothing, whichever came first and even by the same principal.
func TestAskingForARequestWins(t *testing.T) {
	t.Run("a person names main", func(t *testing.T) {
		_, s, _ := setup(t)
		a, err := s.OpenAutomatic(ctx, repo, "main", "", platform)
		automatic(t, asked(t, a, err, requests.Created), true)
		a, err = s.OpenAutomatic(ctx, repo, "main", "", platform)
		automatic(t, asked(t, a, err, requests.Present), true)
		a, err = s.Open(ctx, repo, "main", "", someone)
		automatic(t, asked(t, a, err, requests.Present), false)
	})
	t.Run("a branch joins", func(t *testing.T) {
		_, s, gh := setup(t)
		a, err := s.OpenAutomatic(ctx, repo, "main", "", platform)
		automatic(t, asked(t, a, err, requests.Created), true)
		automatic(t, open(t, s, branch(gh, "ticket/qits-1")).Request, false)
	})
	t.Run("a named join", func(t *testing.T) {
		_, s, gh := setup(t)
		a, err := s.OpenAutomatic(ctx, repo, "main", "", platform)
		v := asked(t, a, err, requests.Created)
		// By the platform itself, but without saying that it is automatic.
		a, err = s.Join(ctx, repo, v.ID, branch(gh, "ticket/qits-1"), "", platform)
		automatic(t, asked(t, a, err, requests.Joined), false)
	})
	t.Run("the platform lands on a person's request", func(t *testing.T) {
		_, s, gh := setup(t)
		a, err := s.Open(ctx, repo, "main", "", someone)
		automatic(t, asked(t, a, err, requests.Created), false)
		a, err = s.OpenAutomatic(ctx, repo, "main", "", platform)
		automatic(t, asked(t, a, err, requests.Present), false)
		a, err = s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
		automatic(t, asked(t, a, err, requests.Joined), false)
	})
	t.Run("the same principal asked before", func(t *testing.T) {
		_, s, gh := setup(t)
		a, err := s.Open(ctx, repo, "main", "", platform)
		automatic(t, asked(t, a, err, requests.Created), false)
		a, err = s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
		automatic(t, asked(t, a, err, requests.Joined), false)
	})
}

// Past the freeze an automatic branch opens the queued request, which is
// automatic until somebody else's branch joins it there.
func TestAnAutomaticRequestQueued(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	a, err := s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
	automatic(t, asked(t, a, err, requests.Created), true)
	a, err = s.OpenAutomatic(ctx, repo, branch(gh, "maintenance/other"), "", platform)
	automatic(t, asked(t, a, err, requests.Joined), true)
	automatic(t, open(t, s, branch(gh, "ticket/qits-2")).Request, false)
}

// A source that moves takes its adder's mark along, on a request it opens
// and on one that stands already.
func TestAMoveKeepsTheMark(t *testing.T) {
	_, s, gh := setup(t)
	bump, mine := branch(gh, "maintenance/bump"), branch(gh, "ticket/qits-1")
	a, err := s.Open(ctx, repo, mine, "", someone)
	first := asked(t, a, err, requests.Created)
	if a, err = s.AskBump(ctx, repo, bump, "", aBump, platform); err != nil {
		t.Fatal(err)
	}
	if a, err = s.Open(ctx, repo, branch(gh, "ticket/qits-2"), "", someone); err != nil {
		t.Fatal(err)
	}
	m, err := s.Move(ctx, repo, first.ID, bump, "later", someone)
	if err != nil {
		t.Fatal(err)
	}
	automatic(t, m.From, false)
	automatic(t, m.To, true)
	m, err = s.Move(ctx, repo, first.ID, mine, "later", platform)
	if err != nil {
		t.Fatal(err)
	}
	automatic(t, m.To, false)
}

// A successor takes the participants of the failed release it replaces as
// they were: an automatic one stays so, and one that asked still did.
func TestACarryOverKeepsTheMark(t *testing.T) {
	for _, want := range []bool{true, false} {
		_, s, gh := releasing(t)
		gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
		opener, by := s.Open, someone
		if want {
			opener, by = s.OpenAutomatic, platform
		}
		a, err := opener(ctx, repo, branch(gh, "maintenance/bump"), "", by)
		first := asked(t, a, err, requests.Created)
		verdict(t, s, first, requests.VerdictGreen, "")
		evaluate(t, s, first)
		deployed(t, s, requests.NameDeploymentFailed, map[string]any{"applicationName": "qits-ci", "version": *get(t, s, first.ID).Version, "status": "FAILED"})
		other := requests.Caller{Principal: "other", Roles: []string{"qits:system"}}
		a, err = s.OpenAutomatic(ctx, repo, "main", "", other)
		second := asked(t, a, err, requests.Created)
		if got := get(t, s, first.ID); got.SupersededByQualifiedID != second.QualifiedID || !slices.Contains(second.Participants, by.Principal) ||
			!slices.Contains(sources(second), "maintenance/bump") {
			t.Fatalf("not carried over: %s, %v %v", got.State, second.Participants, sources(second))
		}
		automatic(t, second, want)
	}
}
