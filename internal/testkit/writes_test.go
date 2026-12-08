package testkit

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// The fake's writes: a commit onto a branch at its expected head, a tag
// that is taken once, a branch deleted once, the tree and the tag list,
// and each write's fixed answer.
func TestTheFakeGithostsWrites(t *testing.T) {
	gh := NewGithost(t)
	gh.AddRepository(Repo{ID: "r1", ProjectID: "p1", Name: "svc", ShortSlug: "svc"})
	gh.SetFile("r1", "pom.xml", "<project/>")
	c := githost.New(gh.URL, Tokens("b"))
	main := gh.Head("r1", "main")
	if paths, err := c.Tree(ctx, "r1", main); err != nil || !slices.Equal(paths, []string{"pom.xml"}) {
		t.Fatalf("%v %v", paths, err)
	}
	got, err := c.Commit(ctx, "r1", githost.CommitFiles{Ref: "refs/heads/main", Message: "m", Files: map[string]string{"pom.xml": "<p/>"}, Parent: main, ExpectedOld: main})
	if err != nil || got.Parent != main || gh.Head("r1", "main") != got.SHA || gh.Committed(got.SHA)["pom.xml"] != "<p/>" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := c.Commit(ctx, "r1", githost.CommitFiles{Ref: "refs/heads/main", Parent: main, ExpectedOld: main}); !errors.Is(err, githost.ErrRefMoved) {
		t.Fatalf("a moved ref: %v", err)
	}
	if _, err := c.Commit(ctx, "r1", githost.CommitFiles{Ref: "refs/heads/nope"}); !errors.Is(err, githost.ErrNotFound) {
		t.Fatalf("no ref: %v", err)
	}
	if at, err := c.CreateTag(ctx, "r1", githost.NewTag{Name: "1.1.1", SHA: got.SHA}); err != nil || at != got.SHA || gh.Tag("r1", "1.1.1") != got.SHA {
		t.Fatalf("%s %v", at, err)
	}
	if _, err := c.CreateTag(ctx, "r1", githost.NewTag{Name: "1.1.1", SHA: got.SHA}); !errors.Is(err, githost.ErrTagExists) {
		t.Fatalf("a taken tag: %v", err)
	}
	if _, err := c.CreateTag(ctx, "r1", githost.NewTag{Name: "2", SHA: "nope"}); !errors.Is(err, githost.ErrNotFound) {
		t.Fatalf("no commit: %v", err)
	}
	gh.MoveTag("r1", "1.1.1", got.SHA)
	if tags, err := c.Tags(ctx, "r1"); err != nil || !slices.Equal(tags, []string{"1.1.1"}) {
		t.Fatalf("%v %v", tags, err)
	}
	if ch, err := c.Changes(ctx, "r1", got.SHA, "refs/tags/1.1.1"); err != nil || len(ch.Files) != 0 {
		t.Fatalf("changes against a tag: %+v %v", ch, err)
	}
	if err := c.DeleteBranch(ctx, "r1", "main", "p1", "svc"); err != nil || !slices.Equal(gh.Deleted(), []string{"r1/main"}) {
		t.Fatalf("%v %v", err, gh.Deleted())
	}
	if err := c.DeleteBranch(ctx, "r1", "main", "", ""); err != nil || len(gh.Deleted()) != 1 {
		t.Fatalf("a branch that is not there: %v", err)
	}
	for _, w := range []string{WriteDelete, WriteCommit, WriteTag, ReadTree, ReadTags} {
		gh.Answer(w, http.StatusServiceUnavailable, map[string]string{"error": "down"})
	}
	if err := c.DeleteBranch(ctx, "r1", "x", "", ""); err == nil {
		t.Fatal("a fixed delete answer")
	}
	if _, err := c.Commit(ctx, "r1", githost.CommitFiles{}); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a fixed commit answer: %v", err)
	}
	if _, err := c.CreateTag(ctx, "r1", githost.NewTag{}); err == nil {
		t.Fatal("a fixed tag answer")
	}
	if _, err := c.Tree(ctx, "r1", "x"); err == nil {
		t.Fatal("a fixed tree answer")
	}
	if _, err := c.Tags(ctx, "r1"); err == nil {
		t.Fatal("a fixed tags answer")
	}
	for _, path := range []string{"/commits", "/tags"} {
		res, err := http.Post(gh.URL+"/githost/api/repositories/r1"+path, "application/json", strings.NewReader("{"))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if path == "/commits" && res.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
	}
	gh.Answer(WriteCommit, 0, nil)
	gh.Answer(WriteTag, 0, nil)
	for _, path := range []string{"/commits", "/tags"} {
		res, err := http.Post(gh.URL+"/githost/api/repositories/r1"+path, "application/json", strings.NewReader("{"))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %d", path, res.StatusCode)
		}
	}
}
