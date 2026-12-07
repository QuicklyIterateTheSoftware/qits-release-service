package githost_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// fake answers every call with status and body, and records the request.
type fake struct {
	status int
	body   string
	seen   *http.Request
	sent   string
}

func (f *fake) client(t *testing.T) *githost.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = r
		b, _ := io.ReadAll(r.Body)
		f.sent = string(b)
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	return githost.New(srv.URL+"/", testkit.Tokens("bearer-1"))
}

var ctx = context.Background()

func TestMainBranch(t *testing.T) {
	blank, dev := "  ", "develop"
	for _, c := range []struct {
		main *string
		want string
	}{{nil, "main"}, {&blank, "main"}, {&dev, "develop"}} {
		if got := (githost.Repository{MainBranch: c.main}).Main(); got != c.want {
			t.Errorf("Main() = %q, want %q", got, c.want)
		}
	}
}

// Every call carries the bearer, asks for JSON, and escapes the path.
func TestCallsCarryTheBearerAndEscape(t *testing.T) {
	f := &fake{status: 200, body: `{"ref":"refs/heads/ticket/q 1","sha":"abc","parents":["p"],"message":"m"}`}
	c := f.client(t)
	b, err := c.Branch(ctx, "r/1", "ticket/q 1")
	if err != nil {
		t.Fatal(err)
	}
	if b.SHA != "abc" || len(b.Parents) != 1 {
		t.Fatalf("branch = %+v", b)
	}
	if got := f.seen.Header.Get("Authorization"); got != "Bearer bearer-1" {
		t.Errorf("Authorization = %q", got)
	}
	if got := f.seen.Header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q", got)
	}
	if got := f.seen.URL.EscapedPath(); got != "/githost/api/repositories/r%2F1/branches/ticket/q%201" {
		t.Errorf("path = %q", got)
	}
}

func TestRepository(t *testing.T) {
	f := &fake{status: 200, body: `{"repository":{"id":"r1","projectId":"p","shortSlug":"qrels","archived":true}}`}
	c := f.client(t)
	r, err := c.Repository(ctx, "r1")
	if err != nil || r.ID != "r1" || *r.ShortSlug != "qrels" || !r.Archived {
		t.Fatalf("Repository = %+v, %v", r, err)
	}
	if f.seen.URL.Path != "/githost/api/repository-records/r1" {
		t.Errorf("path = %q", f.seen.URL.Path)
	}
	f.status, f.body = 404, `{"error":"not-found"}`
	if _, err := c.Repository(ctx, "r1"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 500, "boom"
	if _, err := c.Repository(ctx, "r1"); err == nil || !strings.Contains(err.Error(), "githost answered 500: boom") {
		t.Errorf("500: %v", err)
	}
	f.status, f.body = 200, "not json"
	if _, err := c.Repository(ctx, "r1"); err == nil || !strings.Contains(err.Error(), "repository row that is no JSON") {
		t.Errorf("bad JSON: %v", err)
	}
}

func TestProjectRepositories(t *testing.T) {
	f := &fake{status: 200, body: `{"repositories":[{"id":"a"},{"id":"b"}]}`}
	c := f.client(t)
	rows, err := c.ProjectRepositories(ctx, "qits")
	if err != nil || len(rows) != 2 || rows[1].ID != "b" {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	if f.seen.URL.Path != "/githost/api/projects/qits/repositories" {
		t.Errorf("path = %q", f.seen.URL.Path)
	}
	// A 404 is no empty list: the caller cannot tell the project has none.
	f.status, f.body = 404, `{"error":"not-found"}`
	if _, err := c.ProjectRepositories(ctx, "qits"); err == nil || errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 200, "["
	if _, err := c.ProjectRepositories(ctx, "qits"); err == nil || !strings.Contains(err.Error(), "repository list that is no JSON") {
		t.Errorf("bad JSON: %v", err)
	}
}

func TestFile(t *testing.T) {
	f := &fake{status: 200, body: `{"binary":false,"content":"feature_freeze: 2\n"}`}
	c := f.client(t)
	got, err := c.File(ctx, "r1", "main", ".config/qits/release-requests.yml")
	if err != nil || got != "feature_freeze: 2\n" {
		t.Fatalf("File = %q, %v", got, err)
	}
	if q := f.seen.URL.Query(); q.Get("rev") != "main" || q.Get("path") != ".config/qits/release-requests.yml" {
		t.Errorf("query = %v", q)
	}
	f.body = `{"binary":true,"content":""}`
	if _, err := c.File(ctx, "r1", "main", "logo.png"); err == nil || !strings.Contains(err.Error(), "logo.png at main is binary") {
		t.Errorf("binary: %v", err)
	}
	f.status, f.body = 404, ""
	if _, err := c.File(ctx, "r1", "main", "x"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 403, "forbidden"
	if _, err := c.File(ctx, "r1", "main", "x"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("403: %v", err)
	}
	f.status, f.body = 200, "{"
	if _, err := c.File(ctx, "r1", "main", "x"); err == nil || !strings.Contains(err.Error(), "file answer that is no JSON") {
		t.Errorf("bad JSON: %v", err)
	}
}

func TestBranch(t *testing.T) {
	f := &fake{status: 404}
	c := f.client(t)
	if _, err := c.Branch(ctx, "r1", "gone"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 502, "bad gateway"
	if _, err := c.Branch(ctx, "r1", "x"); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("502: %v", err)
	}
	f.status, f.body = 200, "nope"
	if _, err := c.Branch(ctx, "r1", "x"); err == nil || !strings.Contains(err.Error(), "branch answer that is no JSON") {
		t.Errorf("bad JSON: %v", err)
	}
}

// Merge maps each githost answer to an outcome, and treats every answer
// that decides nothing as an error, so the caller folds again later.
func TestMerge(t *testing.T) {
	m := githost.Merge{Target: "refs/heads/rel/q-rr-1/fold", Sources: []string{"main", "ticket/a"}, Message: "fold",
		Author: githost.Author{Name: "n", Email: "e"}, VersionPins: true, GitlinkPins: true, Rebuild: true}
	conflict := `{"error":"merge-conflict","target":"t","conflicts":[{"path":"README.md"}]}`
	cases := []struct {
		name    string
		status  int
		body    string
		want    githost.MergeResult
		wantErr string
	}{
		{"merged", 200, `{"outcome":"merged","sha":"s1","parents":["a","b"],"skipped":["c"]}`,
			githost.MergeResult{Outcome: githost.Merged, SHA: "s1", Parents: []string{"a", "b"}, Skipped: []string{"c"}}, ""},
		{"fast-forward", 200, `{"outcome":"fast-forward","sha":"s2"}`, githost.MergeResult{Outcome: githost.FastForward, SHA: "s2"}, ""},
		{"unchanged", 200, `{"outcome":"unchanged","sha":"s3"}`, githost.MergeResult{Outcome: githost.Unchanged, SHA: "s3"}, ""},
		{"no such source", 404, `{"error":"no-such-source","detail":"refs/heads/ticket/a"}`,
			githost.MergeResult{Outcome: githost.MissingSource, Source: "refs/heads/ticket/a"}, ""},
		{"merge conflict", 409, conflict, githost.MergeResult{Outcome: githost.Conflicted, Conflict: json.RawMessage(conflict)}, ""},
		{"a 200 without a sha", 200, `{"outcome":"merged"}`, githost.MergeResult{}, "githost answered 200"},
		{"a 200 with an unknown outcome", 200, `{"outcome":"rebased","sha":"s"}`, githost.MergeResult{}, "githost answered 200"},
		{"a 200 that is no JSON", 200, `<html>`, githost.MergeResult{}, "githost answered 200: <html>"},
		{"no such repository", 404, `{"error":"no-such-repository"}`, githost.MergeResult{}, "githost answered 404"},
		{"ref moved", 409, `{"error":"ref-moved"}`, githost.MergeResult{}, "githost answered 409"},
		{"unavailable", 503, `{"error":"unavailable"}`, githost.MergeResult{}, "githost answered 503"},
		{"a long answer is cut", 500, strings.Repeat("x", 400), githost.MergeResult{}, strings.Repeat("x", 300) + "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := &fake{status: c.status, body: c.body}
			got, err := f.client(t).Merge(ctx, "r1", m)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(c.want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("result = %s, want %s", gotJSON, wantJSON)
			}
			if f.seen.Method != http.MethodPost || f.seen.URL.Path != "/githost/api/repositories/r1/merges" ||
				f.seen.Header.Get("Content-Type") != "application/json" {
				t.Errorf("request %s %s %q", f.seen.Method, f.seen.URL.Path, f.seen.Header.Get("Content-Type"))
			}
			var sent map[string]any
			if err := json.Unmarshal([]byte(f.sent), &sent); err != nil || sent["rebuild"] != true || sent["versionPins"] != true {
				t.Errorf("sent %s", f.sent)
			}
			if _, ok := sent["projectId"]; ok {
				t.Errorf("an empty projectId is sent: %s", f.sent)
			}
		})
	}
}

// A githost out of reach, one too slow, or a cancelled call is an error,
// never an outcome.
func TestUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	base := srv.URL
	srv.Close()
	c := githost.New(base, testkit.Tokens("b"))
	if _, err := c.Merge(ctx, "r1", githost.Merge{}); err == nil || !strings.Contains(err.Error(), "githost: POST /githost/api/repositories/r1/merges") {
		t.Errorf("closed: %v", err)
	}
	if _, err := c.Repository(ctx, "r1"); err == nil || errors.Is(err, githost.ErrNotFound) {
		t.Errorf("closed: %v", err)
	}

	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); slow.Close() })
	c = githost.New(slow.URL, testkit.Tokens("b"))
	c.HTTP.Timeout = 50 * time.Millisecond
	if _, err := c.Branch(ctx, "r1", "main"); err == nil || !strings.Contains(err.Error(), "Timeout") {
		t.Errorf("timeout: %v", err)
	}
	c.HTTP.Timeout = time.Minute
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.File(cancelled, "r1", "main", "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	// A base URL that is no URL fails before any call.
	bad := &githost.Client{BaseURL: "http://[::1", HTTP: http.DefaultClient}
	if _, err := bad.Repository(ctx, "r1"); err == nil {
		t.Error("a bad base URL made a call")
	}
}

// A body cut off midway is an error, not a short answer.
func TestTruncatedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, `{"repository":`)
	}))
	t.Cleanup(srv.Close)
	if _, err := githost.New(srv.URL, testkit.Tokens("b")).Repository(ctx, "r1"); err == nil || !strings.Contains(err.Error(), "githost: GET") {
		t.Errorf("truncated: %v", err)
	}
}
