package githost_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

const sha1, sha2 = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"

// A branch is deleted by its escaped name, with the project and name the
// githost logs; 204 and 404 both mean it is gone.
func TestDeleteBranch(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusOK, http.StatusNotFound} {
		f := &fake{status: status, body: `{"error":"no-such-branch"}`}
		if err := f.client(t).DeleteBranch(ctx, "r1", "rel/c-rr-1/fold", "p1", "repo a"); err != nil {
			t.Fatalf("%d: %v", status, err)
		}
		if f.seen.Method != http.MethodDelete || f.seen.URL.EscapedPath() != "/githost/api/repositories/r1/branches/rel/c-rr-1/fold" ||
			f.seen.URL.Query().Get("projectId") != "p1" || f.seen.URL.Query().Get("repoName") != "repo a" {
			t.Fatalf("%s %s", f.seen.Method, f.seen.URL)
		}
	}
	f := &fake{status: http.StatusNoContent}
	if err := f.client(t).DeleteBranch(ctx, "r1", "b", "", ""); err != nil || f.seen.URL.RawQuery != "" {
		t.Fatalf("%v %q", err, f.seen.URL.RawQuery)
	}
	for body, want := range map[string]error{`{"error":"ref-moved"}`: githost.ErrRefMoved, `{"error":"protected-branch"}`: nil} {
		f := &fake{status: http.StatusConflict, body: body}
		err := f.client(t).DeleteBranch(ctx, "r1", "main", "", "")
		if err == nil || want != nil && !errors.Is(err, want) {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if err := (&githost.Client{BaseURL: "http://127.0.0.1:1", HTTP: http.DefaultClient}).DeleteBranch(ctx, "r", "b", "", ""); err == nil {
		t.Fatal("no error from a githost out of reach")
	}
}

// Whether a commit is kept is asked of the ref that keeps it. No such ref is a
// no; any other answer decides nothing.
func TestKeepsGivenUp(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		kept   bool
		failed bool
	}{
		{http.StatusOK, `{"contains":true}`, true, false},
		{http.StatusOK, `{"contains":false}`, false, false},
		{http.StatusNotFound, `{"error":"no-such-commit"}`, false, false},
		{http.StatusBadRequest, `{"error":"bad-request"}`, false, true},
		{http.StatusServiceUnavailable, ``, false, true},
	} {
		f := &fake{status: c.status, body: c.body}
		kept, err := f.client(t).KeepsGivenUp(ctx, "r1", "ticket/x-1", sha1)
		if kept != c.kept || (err != nil) != c.failed {
			t.Errorf("%d %s: %v %v", c.status, c.body, kept, err)
		}
		if q := f.seen.URL.Query(); f.seen.URL.Path != "/githost/api/repositories/r1/contains" || q.Get("commit") != sha1 ||
			q.Get("in") != "refs/qits/given-up/ticket/x-1/"+sha1 {
			t.Errorf("%s", f.seen.URL)
		}
	}
}

// A commit carries the files, its parent and the ref's expected head, and
// answers the commit; a moved ref and a bad answer are errors.
func TestCommit(t *testing.T) {
	f := &fake{status: http.StatusOK, body: `{"ref":"refs/heads/b","sha":"` + sha2 + `","parent":"` + sha1 + `","outcome":"committed"}`}
	got, err := f.client(t).Commit(ctx, "r1", githost.CommitFiles{Ref: "refs/heads/b", Message: "release(1): x", Files: map[string]string{"pom.xml": "<p/>"},
		Parent: sha1, ExpectedOld: sha1})
	if err != nil || got.SHA != sha2 || got.Parent != sha1 || got.Outcome != "committed" {
		t.Fatalf("%+v %v", got, err)
	}
	if !strings.Contains(f.sent, `"expectedOld":"`+sha1+`"`) || !strings.Contains(f.sent, `"pom.xml":"\u003cp/\u003e"`) {
		t.Fatalf("sent %s", f.sent)
	}
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusConflict, `{"error":"ref-moved"}`, githost.ErrRefMoved},
		{http.StatusNotFound, `{"error":"no-such-ref"}`, githost.ErrNotFound},
		{http.StatusOK, `{"sha":"short"}`, nil},
		{http.StatusUnprocessableEntity, `{"error":"malformed-commit-message"}`, nil},
	} {
		f := &fake{status: c.status, body: c.body}
		_, err := f.client(t).Commit(ctx, "r1", githost.CommitFiles{})
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Fatalf("%d %s: %v", c.status, c.body, err)
		}
	}
	if _, err := (&githost.Client{BaseURL: "http://127.0.0.1:1", HTTP: http.DefaultClient}).Commit(ctx, "r", githost.CommitFiles{}); err == nil {
		t.Fatal("no error from a githost out of reach")
	}
}

// A tag answers the commit it points at; a taken name is ErrTagExists.
func TestCreateTag(t *testing.T) {
	f := &fake{status: http.StatusCreated, body: `{"tag":"refs/tags/2026.101.0","sha":"` + sha1 + `","object":"` + sha2 + `"}`}
	got, err := f.client(t).CreateTag(ctx, "r1", githost.NewTag{Name: "2026.101.0", SHA: sha2, Message: "release(2026.101.0): x"})
	if err != nil || got != sha2 || f.seen.URL.Path != "/githost/api/repositories/r1/tags" || !strings.Contains(f.sent, `"name":"2026.101.0"`) {
		t.Fatalf("%q %v %s", got, err, f.sent)
	}
	for _, c := range []struct {
		status int
		body   string
		want   error
	}{
		{http.StatusConflict, `{"error":"tag-exists","sha":"` + sha1 + `"}`, githost.ErrTagExists},
		{http.StatusCreated, `{"object":"no"}`, nil},
		{http.StatusInternalServerError, `oops`, nil},
	} {
		f := &fake{status: c.status, body: c.body}
		_, err := f.client(t).CreateTag(ctx, "r1", githost.NewTag{})
		if err == nil || c.want != nil && !errors.Is(err, c.want) {
			t.Fatalf("%d %s: %v", c.status, c.body, err)
		}
	}
	if _, err := (&githost.Client{BaseURL: "http://127.0.0.1:1", HTTP: http.DefaultClient}).CreateTag(ctx, "r", githost.NewTag{}); err == nil {
		t.Fatal("no error from a githost out of reach")
	}
}
