package requests_test

import (
	"encoding/json"
	"strings"
	"testing"

	auto "qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// PUBLISH ONLY IF CHANGED (qits-3995): a main-only request whose source
// automations settled without a commit adds nothing to main. It is
// withdrawn with a reason that says so, before any build and never left
// for a person's approval.
func TestAnEmptySettledFoldIsWithdrawn(t *testing.T) {
	defer requests.NoEmptyFoldGrace()()
	_, s, _, rel := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	v := open(t, s, "main").Request
	decided(t, store.New(s.DB), v, map[string]string{"dependency-bump": auto.Fresh, "golden-recordings-maven": auto.Waiting})
	got := evaluate(t, s, v)
	if got.State != requests.Withdrawn || text(got.Detail) != requests.EmptyFoldReason {
		t.Fatalf("%s %q", got.State, text(got.Detail))
	}
	if rel.count() != 0 {
		t.Fatal("an empty fold was handed to the releaser")
	}
}

// The bump still runs, or committed: the fold is not settled, and the
// request waits rather than being withdrawn.
func TestAnEmptyFoldWaitsForItsBump(t *testing.T) {
	for _, state := range []string{auto.Requested, auto.Running, auto.Committed} {
		t.Run(state, func(t *testing.T) {
			defer requests.NoEmptyFoldGrace()()
			_, s, _, _ := gated(t)
			s.Automations = requests.StoredAutomations{Service: s}
			v := open(t, s, "main").Request
			decided(t, store.New(s.DB), v, map[string]string{"dependency-bump": state})
			if got := evaluate(t, s, v); got.State != requests.Folded {
				t.Fatalf("%s %q", got.State, text(got.Detail))
			}
		})
	}
}

// A fold that adds a branch's commit is released as before, even when
// every automation settled with nothing to write.
func TestASettledFoldWithChangesIsNotWithdrawn(t *testing.T) {
	defer requests.NoEmptyFoldGrace()()
	_, s, gh, _ := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	decided(t, store.New(s.DB), v, map[string]string{"dependency-bump": auto.Fresh})
	verdict(t, s, v, requests.VerdictGreen, "")
	if got := evaluate(t, s, v); got.State == requests.Withdrawn {
		t.Fatalf("%s %q", got.State, text(got.Detail))
	}
}

// A request younger than the grace is not found empty: the ask that opened
// it stores its bump a moment after the fold.
func TestAFreshRequestIsNotFoundEmpty(t *testing.T) {
	_, s, _, _ := gated(t)
	s.Automations = requests.StoredAutomations{Service: s}
	v := open(t, s, "main").Request
	decided(t, store.New(s.DB), v, map[string]string{"dependency-bump": auto.NotApplicable})
	if got := evaluate(t, s, v); got.State == requests.Withdrawn {
		t.Fatalf("%s %q", got.State, text(got.Detail))
	}
}

// THE FIRST ASK AFTER THE FOLD WAS DECIDED (qits-3995): AskBump opens the
// request before it stores the bump, and a pass in between decides the bump
// not applicable. That bump is owed a run at the fold, or the request
// carries no commit.
func TestAFirstAskAfterTheDecisionRunsTheBump(t *testing.T) {
	_, s, gh := setup(t)
	kicks := 0
	s.KickAutomations = func() { kicks++ }
	b := branch(gh, "maintenance/bump")
	q := store.New(s.DB)
	v := open(t, s, b).Request
	decided(t, q, v, map[string]string{"dependency-bump": auto.NotApplicable})
	if _, err := s.AskBump(ctx, repo, b, "", json.RawMessage(`[{"ecosystem":"docker","manifestPath":"Dockerfile",`+
		`"name":"qits/qits-release","to":"2026.1216.1","location":"arg:QITS_RELEASE_IMAGE"}]`), system); err != nil {
		t.Fatal(err)
	}
	a, err := q.GetAutomation(ctx, store.GetAutomationParams{RequestID: v.ID, Sha: *v.MergedSha, Kind: "dependency-bump"})
	if err != nil {
		t.Fatal(err)
	}
	if a.State != auto.Requested || !strings.Contains(string(a.Changes), "2026.1216.1") || kicks != 1 {
		t.Fatalf("%+v %d", a, kicks)
	}
}
