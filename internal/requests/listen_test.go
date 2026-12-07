package requests_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// hear hands the listener one githost event, as the bus does.
func hear(t *testing.T, s *requests.Service, name, repoID, branch string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"repoId": repoID, "projectId": "p1", "branch": branch, "sha": "abc"})
	if err := s.Listener().Handle(ctx, nil, eventstream.Frame{ID: "e1", Name: name, Payload: string(raw)}); err != nil {
		t.Fatal(err)
	}
}

func TestTheListenerHearsTheGithost(t *testing.T) {
	l := (&requests.Service{}).Listener()
	if l.ConsumerID != "release-branch-moves" || !slices.Equal(l.Names, []string{"SCMPublishCommit", "SCMDeleteBranch"}) {
		t.Fatalf("%+v", l)
	}
}

// A push to a source, main included, folds every request carrying it
// again. A push to a release flow's own branch does nothing.
func TestAPushFoldsAgain(t *testing.T) {
	_, s, gh := setup(t)
	first := open(t, s, branch(gh, "ticket/qits-1")).Request
	merges := len(gh.Merges())
	for _, b := range []string{"rel/ci-rr-1/fold", "release/qits-ci-service-rr-4", "ticket/qits-other"} {
		hear(t, s, requests.NamePublishCommit, repo, b)
	}
	s.FoldOwed(ctx)
	if len(gh.Merges()) != merges {
		t.Fatalf("%d merges after pushes to no source", len(gh.Merges())-merges)
	}
	gh.Push(repo, "main")
	hear(t, s, requests.NamePublishCommit, repo, "main")
	s.FoldOwed(ctx)
	r, _ := s.Get(ctx, repo, "ci-rr-1")
	if len(gh.Merges()) != merges+1 || *r.MergedSha == *first.MergedSha || *r.Sources[0].HeadSha != gh.Head(repo, "main") {
		t.Fatalf("main moved: %+v", r)
	}
	gh.Push(repo, "ticket/qits-1")
	hear(t, s, requests.NamePublishCommit, repo, "ticket/qits-1")
	s.FoldOwed(ctx)
	if r2, _ := s.Get(ctx, repo, "ci-rr-1"); *r2.MergedSha == *r.MergedSha {
		t.Fatal("the source moved and the fold did not")
	}
	// A payload that does not decode is skipped, not retried for ever.
	if err := s.Listener().Handle(ctx, nil, eventstream.Frame{Name: requests.NamePublishCommit, Payload: "[1"}); err != nil {
		t.Fatal(err)
	}
}

// A deleted source leaves its request; with only main left the request is
// withdrawn, and the one queued behind it takes over.
func TestADeletedSourceLeaves(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 2\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	open(t, s, branch(gh, "ticket/qits-3")) // ci-rr-2, queued
	gh.Delete(repo, "ticket/qits-2")
	hear(t, s, requests.NameDeleteBranch, repo, "ticket/qits-2")
	s.FoldOwed(ctx)
	r, _ := s.Get(ctx, repo, "ci-rr-1")
	if r.State != requests.Folded || !slices.Equal(sources(r), []string{"main", "ticket/qits-1"}) {
		t.Fatalf("%+v", r)
	}
	gh.Delete(repo, "ticket/qits-1")
	hear(t, s, requests.NameDeleteBranch, repo, "ticket/qits-1")
	s.FoldOwed(ctx)
	r, _ = s.Get(ctx, repo, "ci-rr-1")
	if r.State != requests.Withdrawn || *r.Detail != "Withdrawn: its source branch ticket/qits-1 was deleted" {
		t.Fatalf("%+v", r)
	}
	if next, _ := s.Get(ctx, repo, "ci-rr-2"); next.State != requests.Folded {
		t.Fatalf("%+v", next)
	}
	// main deleted leaves the request alone.
	hear(t, s, requests.NameDeleteBranch, repo, "main")
	if next, _ := s.Get(ctx, repo, "ci-rr-2"); !slices.Contains(sources(next), "main") {
		t.Fatalf("%+v", next)
	}
}

// A deleted fold branch is made anew.
func TestADeletedFoldBranchIsFoldedAgain(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	merges := len(gh.Merges())
	gh.Delete(repo, "rel/ci-rr-1/fold")
	hear(t, s, requests.NameDeleteBranch, repo, "rel/ci-rr-1/fold")
	s.FoldOwed(ctx)
	if len(gh.Merges()) != merges+1 || gh.Head(repo, "rel/ci-rr-1/fold") == "" {
		t.Fatalf("%d merges", len(gh.Merges())-merges)
	}
}

// The folder folds what a push owes as soon as the listener kicks it.
func TestTheFolderRuns(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	before := len(gh.Merges())
	gh.Push(repo, "ticket/qits-1")
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { s.Run(runCtx, time.Hour); close(done) }()
	defer func() { cancel(); <-done }()
	hear(t, s, requests.NamePublishCommit, repo, "ticket/qits-1")
	for deadline := time.Now().Add(10 * time.Second); len(gh.Merges()) == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the kick folded nothing")
		}
	}
}
