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

// The tree of a commit: its file paths.
func TestTree(t *testing.T) {
	f := &fake{status: 200, body: `{"rev":"main","commitSha":"c","paths":["a","b/c"]}`}
	c := f.client(t)
	paths, err := c.Tree(ctx, "r1", "main")
	if err != nil || strings.Join(paths, ",") != "a,b/c" || f.seen.URL.Path != "/githost/api/repositories/r1/tree" || f.seen.URL.Query().Get("rev") != "main" {
		t.Fatalf("%v %v %s", paths, err, f.seen.URL)
	}
	f.status, f.body = 404, `{"error":"no-such-rev"}`
	if _, err := c.Tree(ctx, "r1", "x"); err == nil {
		t.Fatal("404")
	}
}

func TestTags(t *testing.T) {
	f := &fake{status: 200, body: `{"id":"r1","tags":[{"name":"2026.101.1","commitSha":"x"},{"name":"v2"}]}`}
	c := f.client(t)
	if list, err := c.TagList(ctx, "r1"); err != nil || list[0].CommitSha != "x" {
		t.Fatalf("%+v %v", list, err)
	}
	tags, err := c.Tags(ctx, "r1")
	if err != nil || strings.Join(tags, ",") != "2026.101.1,v2" || f.seen.URL.Path != "/githost/api/repositories/r1/tags" {
		t.Fatalf("tags = %v, %v (%s)", tags, err, f.seen.URL.Path)
	}
	f.status, f.body = 404, ""
	if _, err := c.Tags(ctx, "r1"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 500, "boom"
	if _, err := c.Tags(ctx, "r1"); err == nil || errors.Is(err, githost.ErrNotFound) {
		t.Errorf("500: %v", err)
	}
	f.status, f.body = 200, "["
	if _, err := c.Tags(ctx, "r1"); err == nil || !strings.Contains(err.Error(), "tag list that is no JSON") {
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
	if _, err := c.File(ctx, "r1", "main", "logo.png"); !errors.Is(err, githost.ErrBinary) || !strings.Contains(err.Error(), "logo.png at main is binary") {
		t.Errorf("binary: %v", err)
	}
	f.body = `{"binary":true,"size":2097153}`
	if _, err := c.File(ctx, "r1", "main", "big.json"); !errors.Is(err, githost.ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	f.status, f.body = 400, `{"error":"bad-request"}`
	if _, err := c.File(ctx, "r1", "main", "a//b"); !errors.Is(err, githost.ErrRefused) {
		t.Errorf("400: %v", err)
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
			if _, ok := sent["expectedTargetSha"]; ok {
				t.Errorf("an empty expectedTargetSha is sent: %s", f.sent)
			}
		})
	}
}

// A merge sends the target head the caller read, and a target that moved
// past it (409 ref-moved) is ErrRefMoved; a merge conflict is not.
func TestMergeExpectsTheTargetHead(t *testing.T) {
	for _, head := range []string{strings.Repeat("a", 40), githost.NoSha} {
		m := githost.Merge{Target: "refs/heads/rel/q-rr-1/fold", Sources: []string{"main"}, ExpectedTargetSha: head}
		f := &fake{status: 409, body: `{"error":"ref-moved","detail":"refs/heads/rel/q-rr-1/fold is at b, not a"}`}
		_, err := f.client(t).Merge(ctx, "r1", m)
		if !errors.Is(err, githost.ErrRefMoved) {
			t.Fatalf("err = %v, want ErrRefMoved", err)
		}
		var sent map[string]any
		if json.Unmarshal([]byte(f.sent), &sent) != nil || sent["expectedTargetSha"] != head {
			t.Errorf("sent %s", f.sent)
		}
	}
	f := &fake{status: 409, body: `{"error":"merge-conflict","conflicts":[]}`}
	if _, err := f.client(t).Merge(ctx, "r1", githost.Merge{ExpectedTargetSha: githost.NoSha}); errors.Is(err, githost.ErrRefMoved) {
		t.Fatalf("a merge conflict is ErrRefMoved: %v", err)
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
	// The client's timeout reads "Timeout exceeded" or, when it fires
	// before the connection is made, as a passed deadline.
	if _, err := c.Branch(ctx, "r1", "main"); err == nil || !strings.Contains(err.Error(), "Timeout") && !errors.Is(err, context.DeadlineExceeded) {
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

// The reads of a commit against a base: each asks its path and query, and
// reads the githost's answer, its caps included.
func TestTheReadsOfACommit(t *testing.T) {
	f := &fake{status: 200}
	c := f.client(t)
	for _, r := range []struct {
		name, body, path string
		query            map[string]string
		call             func() (any, error)
		want             string
	}{
		{"log", `{"commits":[{"hash":"c","files":["a"],"parents":["p"]}],"truncated":true}`,
			"/githost/api/repositories/r1/commits", map[string]string{"branch": "tip", "parent": "base"},
			func() (any, error) { return c.Log(ctx, "r1", "tip", "base") },
			`{"commits":[{"hash":"c","shortHash":"","author":"","email":"","date":"","message":"","files":["a"],"parents":["p"]}],"truncated":true}`},
		{"changes", `{"files":[{"path":"m","oldMode":"160000","newMode":"160000"}],"truncated":true,"total":2001}`,
			"/githost/api/repositories/r1/commits/fold/changes", map[string]string{"parent": githost.EmptyTree},
			func() (any, error) { return c.Changes(ctx, "r1", "fold", githost.EmptyTree) },
			`{"files":[{"path":"m","oldPath":null,"changeType":"","oldMode":"160000","newMode":"160000","oldSha":null,"newSha":null}],"truncated":true,"total":2001}`},
		{"changes from an offset", `{"files":[{"path":"n","newMode":"100644"}],"truncated":false,"total":2001}`,
			"/githost/api/repositories/r1/commits/tip/changes", map[string]string{"parent": "fold", "offset": "2000"},
			func() (any, error) { return c.ChangesFrom(ctx, "r1", "tip", "fold", 2000) },
			`{"files":[{"path":"n","oldPath":null,"changeType":"","oldMode":null,"newMode":"100644","oldSha":null,"newSha":null}],"truncated":false,"total":2001}`},
		{"diff", `{"path":"a b","changeType":"MODIFIED","diff":"","truncated":true}`,
			"/githost/api/repositories/r1/commits/fold/diff", map[string]string{"parent": "base", "path": "a b"},
			func() (any, error) { return c.Diff(ctx, "r1", "fold", "base", "a b") },
			`{"path":"a b","changeType":"MODIFIED","diff":"","truncated":true}`},
		{"diff of a rename", `{"path":"b","changeType":"RENAMED","diff":"@@ -1 +1 @@","truncated":false}`,
			"/githost/api/repositories/r1/commits/fold/diff", map[string]string{"parent": "base", "path": "b", "oldPath": "a"},
			func() (any, error) { return c.DiffFrom(ctx, "r1", "fold", "base", "b", "a") },
			`{"path":"b","changeType":"RENAMED","diff":"@@ -1 +1 @@","truncated":false}`},
		{"submodule", `{"path":"c/s","repositoryName":"qits-s","commits":[],"files":[],"detail":"Could not read s"}`,
			"/githost/api/repositories/r1/commits/fold/submodule", map[string]string{"parent": "base", "path": "c/s"},
			func() (any, error) { return c.Submodule(ctx, "r1", "fold", "base", "c/s") },
			`{"path":"c/s","repositoryName":"qits-s","name":null,"oldSha":null,"newSha":null,"commits":[],"files":[],"truncated":false,"detail":"Could not read s"}`},
		{"submodule diff", `{"path":"f","changeType":"ADDED","diff":"+x"}`,
			"/githost/api/repositories/r1/commits/fold/submodule/diff", map[string]string{"parent": "base", "path": "c/s", "file": "f"},
			func() (any, error) { return c.SubmoduleDiff(ctx, "r1", "fold", "base", "c/s", "f") },
			`{"path":"f","changeType":"ADDED","diff":"+x","truncated":false}`},
	} {
		t.Run(r.name, func(t *testing.T) {
			f.status, f.body = 200, r.body
			got, err := r.call()
			raw, _ := json.Marshal(got)
			if err != nil || string(raw) != r.want {
				t.Fatalf("%v\n got %s\nwant %s", err, raw, r.want)
			}
			if f.seen.URL.Path != r.path || f.seen.Method != http.MethodGet {
				t.Errorf("%s %s", f.seen.Method, f.seen.URL.Path)
			}
			for k, v := range r.query {
				if f.seen.URL.Query().Get(k) != v {
					t.Errorf("%s = %q, want %q", k, f.seen.URL.Query().Get(k), v)
				}
			}
			for _, e := range []struct {
				status int
				body   string
				is     error
				words  string
			}{
				{404, `{"error":"no-such-rev"}`, githost.ErrNoSuchRev, ""},
				{404, `{"error":"no-such-repository"}`, githost.ErrNotFound, ""},
				{404, ``, githost.ErrNotFound, ""},
				{400, `{"error":"path must be a repository-relative file path"}`, githost.ErrRefused, "repository-relative"},
				{500, ``, nil, "githost answered 500"},
				{200, `[`, nil, "that is no JSON"},
			} {
				f.status, f.body = e.status, e.body
				_, err := r.call()
				if err == nil || e.is != nil && !errors.Is(err, e.is) || !strings.Contains(err.Error(), e.words) ||
					e.is == nil && (errors.Is(err, githost.ErrNotFound) || errors.Is(err, githost.ErrNoSuchRev)) {
					t.Errorf("%d %s: %v", e.status, e.body, err)
				}
			}
		})
	}
	// Out of reach is an error that decides nothing.
	closed := githost.New("http://127.0.0.1:9", testkit.Tokens("b"))
	if _, err := closed.Log(ctx, "r1", "a", "b"); err == nil || errors.Is(err, githost.ErrNoSuchRev) {
		t.Errorf("closed: %v", err)
	}
}

// Log with an empty base omits parent so a repository's first release reads
// all commits reachable from tip (qits-6109).
func TestLogOmitsEmptyParent(t *testing.T) {
	f := &fake{status: 200, body: `{"commits":[{"hash":"c1","shortHash":"c1","message":"feat(qits-1): init"}],"truncated":false}`}
	c := f.client(t)
	got, err := c.Log(ctx, "r1", "tip", "")
	if err != nil || len(got.Commits) != 1 || got.Commits[0].Hash != "c1" {
		t.Fatalf("%+v %v", got, err)
	}
	q := f.seen.URL.Query()
	if q.Get("branch") != "tip" || q.Has("parent") {
		t.Fatalf("query = %v, want branch=tip with no parent", q)
	}
}

func TestGitlink(t *testing.T) {
	link, file := "160000", "100644"
	for _, c := range []struct {
		old, new *string
		want     bool
	}{{&link, &link, true}, {nil, &link, true}, {&link, nil, true}, {&file, &file, false}, {nil, &file, false}} {
		if got := (githost.FileChange{OldMode: c.old, NewMode: c.new}).Gitlink(); got != c.want {
			t.Errorf("%v %v: %v", c.old, c.new, got)
		}
	}
}

// The raw read answers a file's bytes as git holds them, binary ones
// included, which the file read refuses; a missing path is ErrNotFound and
// a body past the githost's cap is an error, not a short blob.
func TestTheRawRead(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	f := &fake{status: 200, body: png}
	c := f.client(t)
	got, err := c.Raw(ctx, "r/1", "fold", "src/__screenshots__/a b.png")
	if err != nil || string(got) != png {
		t.Fatalf("%q %v", got, err)
	}
	if f.seen.URL.EscapedPath() != "/githost/api/repositories/r%2F1/raw" || f.seen.Method != http.MethodGet ||
		f.seen.URL.Query().Get("rev") != "fold" || f.seen.URL.Query().Get("path") != "src/__screenshots__/a b.png" {
		t.Errorf("%s %s", f.seen.Method, f.seen.URL)
	}
	if _, err := c.File(ctx, "r1", "fold", "a.png"); err == nil {
		t.Error("the file read is no JSON here and answered")
	}
	f.status, f.body = 404, `{"error":"no-such-path"}`
	if _, err := c.Raw(ctx, "r1", "fold", "gone.png"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("404: %v", err)
	}
	f.status, f.body = 413, `{"error":"too-large","size":20000000}`
	if _, err := c.Raw(ctx, "r1", "fold", "big.png"); err == nil || !strings.Contains(err.Error(), "413") {
		t.Errorf("413: %v", err)
	}
	f.status, f.body = 200, strings.Repeat("x", githost.MaxRawBytes+1)
	if _, err := c.Raw(ctx, "r1", "fold", "big.bin"); err == nil || !strings.Contains(err.Error(), "over") {
		t.Errorf("past the cap: %v", err)
	}
	f.body = strings.Repeat("x", githost.MaxRawBytes)
	if got, err := c.Raw(ctx, "r1", "fold", "cap.bin"); err != nil || len(got) != githost.MaxRawBytes {
		t.Errorf("at the cap: %d %v", len(got), err)
	}
}

// The introductions read (qits-3721): the pact file and the revision go as
// query parameters, and each operation's commit comes back with its work
// items.
func TestIntroductions(t *testing.T) {
	f := &fake{status: 200, body: `{"repositoryId":"r/1","rev":"refs/tags/2026.101.1","commitSha":"abc","path":"pacts/a_b.json",
		"introductions":[{"operationId":"getThing","hash":"h1","shortHash":"h1","subject":"feat(qits-3): show one thing",
		"authorName":"a","authorEmail":"a@x","date":"2026-01-01T00:00:00Z","qualifiedIds":["qits-3"]}],
		"absent":[],"untraced":["listThings"],"truncated":true}`}
	c := f.client(t)
	got, err := c.Introductions(ctx, "r/1", "refs/tags/2026.101.1", "pacts/a_b.json")
	if err != nil || got.CommitSha != "abc" || len(got.Introductions) != 1 || got.Introductions[0].Subject != "feat(qits-3): show one thing" ||
		len(got.Introductions[0].QualifiedIDs) != 1 || len(got.Untraced) != 1 || !got.Truncated {
		t.Fatalf("%+v %v", got, err)
	}
	if f.seen.URL.EscapedPath() != "/githost/api/repositories/r%2F1/introductions" || f.seen.Method != http.MethodGet ||
		f.seen.URL.Query().Get("rev") != "refs/tags/2026.101.1" || f.seen.URL.Query().Get("path") != "pacts/a_b.json" ||
		f.seen.URL.Query().Has("operationId") {
		t.Errorf("%s %s", f.seen.Method, f.seen.URL)
	}
	f.status, f.body = 404, `{"error":"no-such-rev"}`
	if _, err := c.Introductions(ctx, "r1", "gone", "pacts/a_b.json"); !errors.Is(err, githost.ErrNoSuchRev) {
		t.Errorf("no such rev: %v", err)
	}
	f.body = `{"error":"no-such-path"}`
	if _, err := c.Introductions(ctx, "r1", "main", "pacts/gone.json"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("no such path: %v", err)
	}
	f.status, f.body = 422, `{"error":"not-a-pact"}`
	if _, err := c.Introductions(ctx, "r1", "main", "README.md"); err == nil || !strings.Contains(err.Error(), "422") {
		t.Errorf("not a pact: %v", err)
	}
}
