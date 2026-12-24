package requests_test

import (
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// mergeInto merges a branch into another on the githost, as a person would.
func mergeInto(t *testing.T, s *requests.Service, gh *testkit.Githost, inner, outer string) {
	t.Helper()
	if _, err := s.Githost.Merge(ctx, repo, githost.Merge{Target: "refs/heads/" + outer, Message: "Merge " + inner + " into " + outer,
		Sources: []string{"refs/heads/" + outer, "refs/heads/" + inner}}); err != nil {
		t.Fatal(err)
	}
}

// A source another source contains is no parent of the fold, and the fold
// names no commit for it; the request still answers the head the fold found
// on it, on its first fold and after it moved (qits-5178).
func TestAContainedSourceAnswersItsHead(t *testing.T) {
	_, s, gh := merging(t)
	const outer, inner = "epic/qits-2", "ticket/qits-3"
	gh.Push(repo, outer)
	gh.Push(repo, inner)
	mergeInto(t, s, gh, inner, outer)
	v := open(t, s, outer).Request
	if _, err := s.Join(ctx, repo, v.ID, inner, "", system); err != nil {
		t.Fatal(err)
	}
	own := func() {
		t.Helper()
		got := get(t, s, v.ID)
		if got.State != requests.Folded || len(got.Sources) != 3 {
			t.Fatalf("%s %+v", got.State, got.Sources)
		}
		for _, src := range got.Sources {
			if want := gh.Head(repo, src.Name); text(src.HeadSha) != want {
				t.Fatalf("%s answers %q, its head is %s", src.Name, text(src.HeadSha), want)
			}
		}
		// The fold's own answer stays: it names no commit for the inner one.
		c, err := s.CommitsOf(ctx, repo, v.ID)
		if err != nil || c.Sources[2].Name != inner || c.Sources[2].TipSha != nil {
			t.Fatalf("%v %+v", err, c.Sources)
		}
	}
	own()

	before := gh.Head(repo, inner)
	gh.Push(repo, inner)
	mergeInto(t, s, gh, inner, outer)
	if gh.Head(repo, inner) == before {
		t.Fatal("the inner branch did not move")
	}
	if err := s.OweFold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	own()
}
