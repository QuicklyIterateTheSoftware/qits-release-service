package requests_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const (
	nothingFolded = "Nothing has been folded yet"
	gone          = "The fold is no longer in the repository's history"
)

// reads runs the five reads of a request's fold, path and file given.
type reads struct {
	commits   requests.Commits
	changes   requests.Changes
	diff      requests.FileDiff
	submodule requests.SubmoduleChanges
	subDiff   requests.FileDiff
}

func readAll(t *testing.T, s *requests.Service, ref string) reads {
	t.Helper()
	var r reads
	var errs [5]error
	r.commits, errs[0] = s.CommitsOf(ctx, repo, ref)
	r.changes, errs[1] = s.ChangesOf(ctx, repo, ref)
	r.diff, errs[2] = s.DiffOf(ctx, repo, ref, "a.txt")
	r.submodule, errs[3] = s.SubmoduleOf(ctx, repo, ref, "components/sub")
	r.subDiff, errs[4] = s.SubmoduleDiffOf(ctx, repo, ref, "components/sub", "b.txt")
	if err := errors.Join(errs[:]...); err != nil {
		t.Fatal(err)
	}
	return r
}

// A request with nothing folded, and one whose fold the githost no longer
// holds, answer the empty answers with Java's sentences.
func TestReadsWithoutAFold(t *testing.T) {
	_, s, gh := setup(t)
	gh.Down(true)
	open(t, s, branch(gh, "ticket/qits-1"))
	r := readAll(t, s, "ci-rr-1")
	if r.commits.MergedSha != nil || *r.commits.Detail != nothingFolded || len(r.commits.Commits) != 0 ||
		r.changes.MergedSha != nil || *r.changes.Detail != nothingFolded || r.changes.Base != nil || len(r.changes.Files) != 0 ||
		r.diff != (requests.FileDiff{Path: "a.txt", ChangeType: "MODIFIED"}) ||
		r.submodule.Path != "components/sub" || *r.submodule.Detail != nothingFolded || r.submodule.Commits == nil || r.submodule.Files == nil ||
		r.subDiff != (requests.FileDiff{Path: "b.txt", ChangeType: "MODIFIED"}) {
		t.Fatalf("%+v", r)
	}

	gh.Down(false)
	s.FoldOwed(ctx)
	v, _ := s.Get(ctx, repo, "ci-rr-1")
	gh.Forget(repo, *v.MergedSha)
	r = readAll(t, s, "ci-rr-1")
	if *r.commits.MergedSha != *v.MergedSha || *r.commits.Detail != gone || *r.changes.Detail != gone || r.changes.Base != nil ||
		r.diff.Diff != "" || *r.submodule.Detail != gone || r.subDiff.ChangeType != "MODIFIED" {
		t.Fatalf("%+v", r)
	}
}

// The changes are the files of base..fold, the base main as the fold took
// it; diffs and submodules pass the githost's answers through.
func TestTheChanges(t *testing.T) {
	_, s, gh := setup(t)
	main := gh.Head(repo, "main")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Push(repo, "main") // main moves on; the fold's base stays
	r := readAll(t, s, "ci-rr-1")
	c := r.changes
	if *c.MergedSha != *v.MergedSha || *c.Base != main || c.BaseTag != nil || c.Total != 1 || c.Truncated || c.Detail != nil ||
		len(c.Files) != 1 || c.Files[0].Path != "ticket-qits-1.txt" || c.Files[0].ChangeType != "ADDED" || c.Files[0].Submodule != nil {
		t.Fatalf("%+v", c)
	}
	if r.diff.Path != "a.txt" || r.diff.ChangeType != "ADDED" || !strings.HasPrefix(r.diff.Diff, "diff --git a/a.txt") {
		t.Fatalf("%+v", r.diff)
	}
	// The githost's chain stops: its sentence is the answer.
	if r.submodule.Detail == nil || *r.submodule.Detail != "This release does not change this path" || r.submodule.RepositoryID != nil {
		t.Fatalf("%+v", r.submodule)
	}

	// main alone changes nothing over main.
	if _, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system); err != nil {
		t.Fatal(err)
	}
	open(t, s, "main")
	if c, err := s.ChangesOf(ctx, repo, "ci-rr-2"); err != nil || len(c.Files) != 0 || *c.Detail != "The fold changed nothing over what it was folded onto" {
		t.Fatalf("%v %+v", err, c)
	}
}

// Past the githost's caps the answers say so: a truncated log or change
// list, and a patch too large to send.
func TestTruncatedAnswers(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	gh.Answer(testkit.ReadLog, http.StatusOK, map[string]any{"commits": []githost.Commit{{Hash: "c1", ShortHash: "c1"}}, "truncated": true})
	gh.Answer(testkit.ReadChanges, http.StatusOK, map[string]any{
		"files": []githost.FileChange{{Path: "a", ChangeType: "ADDED"}}, "truncated": true, "total": 2500,
	})
	gh.Answer(testkit.ReadDiff, http.StatusOK, githost.FileDiff{Path: "a.txt", ChangeType: "MODIFIED", Truncated: true})
	r := readAll(t, s, "ci-rr-1")
	if *r.commits.Detail != "The fold brings more than 1 commits; the newest 1 are listed" || len(r.commits.Commits) != 1 ||
		r.commits.Commits[0].Files == nil || r.commits.Commits[0].Fold {
		t.Fatalf("%+v", r.commits)
	}
	if !r.changes.Truncated || r.changes.Total != 2500 || *r.changes.Detail != "This release touches 2500 files; the first 1 are listed" {
		t.Fatalf("%+v", r.changes)
	}
	if !r.diff.Truncated || r.diff.Diff != "" {
		t.Fatalf("%+v", r.diff)
	}
}

// A submodule the githost expands passes through whole.
func TestASubmoduleExpanded(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-sub"})
	gh.Answer(testkit.ReadSubmodule, http.StatusOK, githost.Submodule{
		Path: "components/sub", RepositoryName: ptr("qits-sub"), Name: ptr("sub"), OldSha: ptr("o"), NewSha: ptr("n"),
		Commits:   []githost.Commit{{Hash: "n", ShortHash: "n", Author: "a", Message: "feat: two", Parents: []string{"o"}}},
		Files:     []githost.FileChange{{Path: "README.md", ChangeType: "MODIFIED"}},
		Truncated: true, Detail: ptr("This submodule release touches 2001 files; the first 2000 are listed"),
	})
	gh.Answer(testkit.ReadSubmoduleDiff, http.StatusOK, githost.FileDiff{Path: "b.txt", ChangeType: "MODIFIED", Diff: "@@ -1 +1 @@\n"})
	r := readAll(t, s, "ci-rr-1")
	m := r.submodule
	if *m.RepositoryID != "r2" || *m.RepositoryName != "qits-sub" || *m.Name != "sub" || *m.OldSha != "o" || *m.NewSha != "n" || !m.Truncated ||
		len(m.Commits) != 1 || *m.Commits[0].Author != "a" || m.Commits[0].Files == nil || len(m.Files) != 1 || m.Files[0].Submodule != nil {
		t.Fatalf("%+v", m)
	}
	if r.subDiff.Diff != "@@ -1 +1 @@\n" {
		t.Fatalf("%+v", r.subDiff)
	}
}

// Each gitlink in the changes is labelled from the fold's .gitmodules and
// the project's repositories, as Java labels it.
func TestGitlinksAreLabelled(t *testing.T) {
	_, s, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: "r-ci", ProjectID: "p1", Name: "qits-ci"})
	gh.AddRepository(testkit.Repo{ID: "r-other", ProjectID: "p2", Name: "elsewhere"})
	open(t, s, branch(gh, "ticket/qits-1"))
	link, file := ptr("160000"), ptr("100644")
	gh.Answer(testkit.ReadChanges, http.StatusOK, map[string]any{"total": 7, "files": []githost.FileChange{
		{Path: "README.md", ChangeType: "MODIFIED", OldMode: file, NewMode: file},
		{Path: "c/ci", ChangeType: "MODIFIED", OldMode: link, NewMode: link, OldSha: ptr("o"), NewSha: ptr("n")},
		{Path: "c/new", ChangeType: "ADDED", NewMode: link, NewSha: ptr("n")},
		{Path: "c/old", ChangeType: "DELETED", OldMode: link, OldSha: ptr("o")},
		{Path: "c/undeclared", ChangeType: "MODIFIED", OldMode: link, NewMode: link},
		{Path: "c/nameless/", ChangeType: "MODIFIED", OldMode: link, NewMode: link},
		{Path: "c/elsewhere", ChangeType: "MODIFIED", OldMode: link, NewMode: link},
	}})
	gh.SetFile(repo, ".gitmodules", `[core]
	path = c/undeclared
[submodule "ci"]
	path = c/ci
	url = ../qits-ci.git
[submodule "again"]
	path = c/ci
	url = ../not-this.git
[submodule "new"]
	path = c/new
	url = ../qits-ci.git
[submodule "old"]
	path = c/old
	url = ../qits-ci.git
[submodule "nameless"]
	path = c/nameless/
	url = ../.git
[submodule "elsewhere"]
	url = ../ignored/
	path = c/elsewhere
[submodule "pathless"]
	url = ../pathless.git
`)
	c, err := s.ChangesOf(ctx, repo, "ci-rr-1")
	if err != nil || len(c.Files) != 7 || c.Files[0].Submodule != nil {
		t.Fatalf("%v %+v", err, c)
	}
	detail := func(i int) string {
		if d := c.Files[i].Submodule.Detail; d != nil {
			return *d
		}
		return ""
	}
	ci := c.Files[1].Submodule
	if *ci.Name != "qits-ci" || *ci.OldSha != "o" || *ci.NewSha != "n" || ci.Detail != nil {
		t.Fatalf("%+v", ci)
	}
	for i, want := range map[int]string{
		2: "Added by this release", 3: "Removed by this release",
		4: "The fold does not declare this path as a submodule",
		5: "The fold's manifest gives this submodule no name to resolve",
		6: "This submodule is not a repository of this project",
	} {
		if detail(i) != want {
			t.Errorf("%s: %q, want %q", c.Files[i].Path, detail(i), want)
		}
	}
	if *c.Files[6].Submodule.Name != "elsewhere" {
		t.Errorf("the name falls back to the path: %+v", c.Files[6].Submodule)
	}

	// A .gitmodules that cannot be read declares nothing; repositories
	// that cannot be read fail the read.
	gh.Answer(testkit.ReadFile, http.StatusServiceUnavailable, nil)
	if c, err := s.ChangesOf(ctx, repo, "ci-rr-1"); err != nil || *c.Files[1].Submodule.Detail != "The fold does not declare this path as a submodule" {
		t.Fatalf("%v %+v", err, c.Files[1].Submodule)
	}
	gh.Answer(testkit.ReadRepositories, http.StatusServiceUnavailable, nil)
	if _, err := s.ChangesOf(ctx, repo, "ci-rr-1"); !errors.Is(err, requests.ErrGithost) {
		t.Fatalf("%v", err)
	}
}

// The githost's failures map to this service's: a repository it does not
// have 404, a read it refuses 400, and anything else 503.
func TestGithostFailuresMap(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	type call = func() error
	calls := map[string]call{
		testkit.ReadLog:           func() error { _, err := s.CommitsOf(ctx, repo, "ci-rr-1"); return err },
		testkit.ReadChanges:       func() error { _, err := s.ChangesOf(ctx, repo, "ci-rr-1"); return err },
		testkit.ReadDiff:          func() error { _, err := s.DiffOf(ctx, repo, "ci-rr-1", "a"); return err },
		testkit.ReadSubmodule:     func() error { _, err := s.SubmoduleOf(ctx, repo, "ci-rr-1", "c"); return err },
		testkit.ReadSubmoduleDiff: func() error { _, err := s.SubmoduleDiffOf(ctx, repo, "ci-rr-1", "c", "f"); return err },
	}
	for read, call := range calls {
		gh.Answer(read, http.StatusNotFound, map[string]string{"error": "no-such-repository"})
		refusal(t, call(), http.StatusNotFound, "no repository r1")
		gh.Answer(read, http.StatusBadRequest, map[string]string{"error": "path must be a repository-relative file path"})
		refusal(t, call(), http.StatusBadRequest, "repository-relative")
		gh.Answer(read, http.StatusInternalServerError, nil)
		if err := call(); !errors.Is(err, requests.ErrGithost) {
			t.Errorf("%s: %v", read, err)
		}
		gh.Answer(read, http.StatusOK, "not the answer")
		if err := call(); !errors.Is(err, requests.ErrGithost) {
			t.Errorf("%s: %v", read, err)
		}
		gh.Answer(read, 0, nil)
	}
}

// What the reads refuse before they read anything: a path or file that
// addresses nothing, and a request that is not there.
func TestTheReadsRefuse(t *testing.T) {
	_, s, _ := setup(t)
	_, err := s.DiffOf(ctx, repo, "ci-rr-1", " ")
	refusal(t, err, http.StatusBadRequest, "path is required")
	_, err = s.SubmoduleOf(ctx, repo, "ci-rr-1", "-x")
	refusal(t, err, http.StatusBadRequest, "Invalid submodule path: -x")
	_, err = s.SubmoduleDiffOf(ctx, repo, "ci-rr-1", "", "f")
	refusal(t, err, http.StatusBadRequest, "Invalid submodule path")
	_, err = s.SubmoduleDiffOf(ctx, repo, "ci-rr-1", "c", "")
	refusal(t, err, http.StatusBadRequest, "file is required")
	for name, call := range map[string]func() error{
		"changes":   func() error { _, err := s.ChangesOf(ctx, repo, "ci-rr-9"); return err },
		"diff":      func() error { _, err := s.DiffOf(ctx, repo, "ci-rr-9", "a"); return err },
		"submodule": func() error { _, err := s.SubmoduleOf(ctx, repo, "ci-rr-9", "c"); return err },
		"sub diff":  func() error { _, err := s.SubmoduleDiffOf(ctx, repo, "ci-rr-9", "c", "f"); return err },
	} {
		var p *requests.Problem
		if err := call(); !errors.As(err, &p) || p.Status != http.StatusNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A fold the commits read cannot place under a source: a parent no head
// names is UNMATCHED.
func TestAnUnmatchedParent(t *testing.T) {
	_, s, gh := setup(t)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	gh.Answer(testkit.ReadLog, http.StatusOK, map[string]any{"commits": []githost.Commit{
		{Hash: *v.MergedSha, ShortHash: "f", Parents: []string{"elsewhere", *v.Sources[1].HeadSha}},
	}})
	c, err := s.CommitsOf(ctx, repo, "ci-rr-1")
	if err != nil || !c.Commits[0].Fold || c.FoldParents[0].Role != "UNMATCHED" || c.FoldParents[0].Source != nil || c.FoldParents[1].Role != "SOURCE" {
		t.Fatalf("%v %+v", err, c)
	}
}

func ptr[T any](v T) *T { return &v }
