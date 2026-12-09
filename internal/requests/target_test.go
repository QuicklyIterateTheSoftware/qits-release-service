package requests_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// A fold sends the fold branch's head it read (qits-3586): no sha for a
// fold branch that is not there yet, then the fold it made.
func TestAFoldSendsTheFoldBranchHead(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	if m := gh.Merges(); len(m) != 1 || m[0].ExpectedTargetSha != githost.NoSha {
		t.Fatalf("the first fold expected %+v", m)
	}
	gh.Push(repo, "ticket/qits-1")
	if err := s.BranchMoved(ctx, repo, "ticket/qits-1"); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	m := gh.Merges()
	if len(m) != 2 || m[1].ExpectedTargetSha != *r.MergedSha {
		t.Fatalf("the second fold expected %q, not the fold %s", m[len(m)-1].ExpectedTargetSha, *r.MergedSha)
	}
}

// A fold branch that moved between the read and the merge is read again
// and folded onto: no other fold can have moved it, and the fold
// supersedes any other writer.
func TestAMovedFoldBranchIsReadAgain(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Push(repo, "ticket/qits-1")
	_ = s.BranchMoved(ctx, repo, "ticket/qits-1")
	before := len(gh.Merges())
	gh.Race(1)
	s.FoldOwed(ctx)
	m := gh.Merges()[before:]
	after, _ := s.Get(ctx, repo, r.ID)
	if len(m) != 2 || m[0].ExpectedTargetSha != *r.MergedSha || m[1].ExpectedTargetSha == *r.MergedSha ||
		!onlyParent(gh.Parents(repo, m[1].ExpectedTargetSha), *r.MergedSha) {
		t.Fatalf("merges %+v", m)
	}
	if after.State != requests.Folded || *after.MergedSha != gh.Head(repo, "rel/ci-rr-1/fold") || *after.MergedSha == *r.MergedSha {
		t.Fatalf("%+v", after)
	}
}

// A fold branch that keeps moving is folded a bounded number of times;
// the fold then stays owed and is made by a later round.
func TestAFoldBranchThatKeepsMovingStaysOwed(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Push(repo, "ticket/qits-1")
	_ = s.BranchMoved(ctx, repo, "ticket/qits-1")
	before := len(gh.Merges())
	gh.Race(3)
	retry, err := s.Fold(ctx, r.ID)
	if err != nil || !retry || len(gh.Merges()) != before+3 {
		t.Fatalf("%v %v, %d merges", retry, err, len(gh.Merges())-before)
	}
	if got, _ := s.Get(ctx, repo, r.ID); *got.MergedSha != *r.MergedSha {
		t.Fatalf("a fold that did not land moved the request: %+v", got)
	}
	moved := gh.Head(repo, "rel/ci-rr-1/fold")
	if retry, err := s.Fold(ctx, r.ID); err != nil || retry {
		t.Fatalf("%v %v", retry, err)
	}
	m := gh.Merges()
	got, _ := s.Get(ctx, repo, r.ID)
	if len(m) != before+4 || m[len(m)-1].ExpectedTargetSha != moved || *got.MergedSha != gh.Head(repo, "rel/ci-rr-1/fold") {
		t.Fatalf("merges %+v, %+v", m[before:], got)
	}
}

// The merge to main sends main's head as read; a main that moved before
// the merge landed is read again and merged into. One that keeps moving
// leaves the release waiting, merged nowhere.
func TestTheMergeToMainExpectsMainsHead(t *testing.T) {
	for _, races := range []int{1, 3} {
		_, s, gh := releasing(t, false)
		gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
		v := toReady(t, s, gh)
		version := text(get(t, s, v.ID).Version)
		main := gh.Head(repo, "main")
		before := len(gh.Merges())
		gh.Race(races)
		deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
		m := gh.Merges()[before:]
		got := get(t, s, v.ID)
		if len(m) != min(races+1, 3) || m[0].Target != "refs/heads/main" || m[0].ExpectedTargetSha != main {
			t.Fatalf("%d races: merges %+v", races, m)
		}
		for i := 1; i < len(m); i++ {
			if !onlyParent(gh.Parents(repo, m[i].ExpectedTargetSha), m[i-1].ExpectedTargetSha) {
				t.Fatalf("%d races: merge %d expected %s, not main as read again", races, i, m[i].ExpectedTargetSha)
			}
		}
		if races == 1 && (got.State != requests.Finalized || got.MergedToMainAt == nil) {
			t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
		}
		if races == 3 && (got.State != requests.Released || got.MergedToMainAt != nil || !strings.Contains(text(got.Release.Detail), "ref moved")) {
			t.Fatalf("%s %+v", got.State, got.Release)
		}
	}
}

// onlyParent says whether parents are the one commit want.
func onlyParent(parents []string, want string) bool { return len(parents) == 1 && parents[0] == want }
