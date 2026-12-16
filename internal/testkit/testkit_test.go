package testkit

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-release-service/internal/app"
	"qits.wohlben.eu/qits-release-service/internal/githost"
)

var ctx = context.Background()

func TestMain(m *testing.M) { Main(m) }

// The client and the fake githost the other packages test against speak
// the same wire.
func TestAgainstTheFakeGithost(t *testing.T) {
	gh := NewGithost(t)
	gh.AddRepository(Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "svc", ShortSlug: "svc", Archetype: "go-service"})
	gh.AddRepository(Repo{ID: "r2", ProjectID: "p2", ProjectSlug: "other", Name: "x"})
	gh.SetFile("r1", "a.yml", "x: 1\n")
	c := githost.New(gh.URL, Tokens("service-bearer"))

	r, err := c.Repository(ctx, "r1")
	if err != nil || r.Main() != "main" || *r.ShortSlug != "svc" || *r.Archetype != "go-service" {
		t.Fatalf("repository %+v %v", r, err)
	}
	if r2, _ := c.Repository(ctx, "r2"); r2.ShortSlug != nil || r2.Archetype != nil {
		t.Errorf("a row without a short slug: %+v", r2)
	}
	if _, err := c.Repository(ctx, "nope"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("no repository: %v", err)
	}
	for _, p := range []string{"p1", "qits"} {
		if rows, err := c.ProjectRepositories(ctx, p); err != nil || len(rows) != 1 || rows[0].ID != "r1" {
			t.Errorf("project %s: %+v %v", p, rows, err)
		}
	}
	if got, err := c.File(ctx, "r1", "main", "a.yml"); err != nil || got != "x: 1\n" {
		t.Errorf("file %q %v", got, err)
	}
	if _, err := c.File(ctx, "r1", "main", "b.yml"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("no file: %v", err)
	}

	tip := gh.Push("r1", "ticket/a")
	b, err := c.Branch(ctx, "r1", "ticket/a")
	if err != nil || b.SHA != tip || b.SHA != gh.Head("r1", "ticket/a") {
		t.Fatalf("branch %+v %v", b, err)
	}
	m := githost.Merge{Target: "refs/heads/rel/svc-rr-1/fold", Sources: []string{"refs/heads/main", "refs/heads/ticket/a"}, Rebuild: true}
	res, err := c.Merge(ctx, "r1", m)
	if err != nil || res.Outcome != githost.Merged || len(res.Parents) != 2 {
		t.Fatalf("merge %+v %v", res, err)
	}
	if fold, err := c.Branch(ctx, "r1", "rel/svc-rr-1/fold"); err != nil || fold.SHA != res.SHA || len(fold.Parents) != 2 {
		t.Errorf("fold branch %+v %v", fold, err)
	}
	if again, err := c.Merge(ctx, "r1", m); err != nil || again.Outcome != githost.Unchanged || again.SHA != res.SHA {
		t.Errorf("same merge again %+v %v", again, err)
	}
	if one, err := c.Merge(ctx, "r1", githost.Merge{Target: "refs/heads/rel/svc-rr-2/fold", Sources: []string{"refs/heads/main"}}); err != nil || one.Outcome != githost.FastForward {
		t.Errorf("one source %+v %v", one, err)
	}

	gh.Conflict("r1", "ticket/a", true)
	if res, err := c.Merge(ctx, "r1", m); err != nil || res.Outcome != githost.Conflicted || !strings.Contains(string(res.Conflict), "README.md") {
		t.Errorf("conflict %+v %v", res, err)
	}
	gh.Conflict("r1", "ticket/a", false)
	gh.Delete("r1", "ticket/a")
	if gh.Head("r1", "ticket/a") != "" {
		t.Error("a deleted branch has a head")
	}
	if res, err := c.Merge(ctx, "r1", m); err != nil || res.Outcome != githost.MissingSource || res.Source != "refs/heads/ticket/a" {
		t.Errorf("missing source %+v %v", res, err)
	}
	if _, err := c.Merge(ctx, "nope", m); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("no repository: %v", err)
	}
	gh.Down(true)
	if _, err := c.Merge(ctx, "r1", m); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("down: %v", err)
	}
	gh.Down(false)

	if n := len(gh.Merges()); n != 7 {
		t.Errorf("%d merges recorded, want 7", n)
	}
	for _, b := range gh.Bearers() {
		if b != "Bearer service-bearer" {
			t.Fatalf("a call carried %q", b)
		}
	}
	// A merge body that is no JSON is the githost's 400.
	res2, err := http.Post(gh.URL+"/githost/api/repositories/r1/merges", "application/json", strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusBadRequest {
		t.Errorf("bad body: %d", res2.StatusCode)
	}
}

// The fake's reads of a commit walk its commit graph: base..commit, the
// files those commits changed, and the answers a test fixes.
func TestTheFakeGithostsReads(t *testing.T) {
	gh := NewGithost(t)
	gh.AddRepository(Repo{ID: "r1", ProjectID: "p1", Name: "svc", ShortSlug: "svc"})
	c := githost.New(gh.URL, Tokens("b"))
	main := gh.Head("r1", "main")
	first := gh.Push("r1", "ticket/a")
	second := gh.Push("r1", "ticket/a")
	gh.Push("r1", "main")
	res, err := c.Merge(ctx, "r1", githost.Merge{Target: "refs/heads/fold", Sources: []string{"refs/heads/main", "refs/heads/ticket/a"}})
	if err != nil {
		t.Fatal(err)
	}

	log, err := c.Log(ctx, "r1", res.SHA, main)
	var hashes []string
	for _, cm := range log.Commits {
		hashes = append(hashes, cm.Hash)
	}
	if err != nil || len(hashes) != 4 || hashes[0] != res.SHA || !slices.Contains(hashes, first) || !slices.Contains(hashes, second) || slices.Contains(hashes, main) {
		t.Fatalf("log %v %v", hashes, err)
	}
	if log, err := c.Log(ctx, "r1", "fold", "ticket/a"); err != nil || len(log.Commits) != 2 {
		t.Errorf("a log by branch names: %+v %v", log, err)
	}
	ch, err := c.Changes(ctx, "r1", res.SHA, main)
	if err != nil || ch.Total != 2 || ch.Files[0].Path != "main.txt" || ch.Files[1].Path != "ticket-a.txt" {
		t.Errorf("changes %+v %v", ch, err)
	}
	if ch, err := c.Changes(ctx, "r1", res.SHA, githost.EmptyTree); err != nil || ch.Total != 3 {
		t.Errorf("against the empty tree %+v %v", ch, err)
	}
	// A commit that changes the files it names.
	named := gh.PushFiles("r1", "ticket/b", ".config/qits/a.yml", "b.go")
	if ch, err := c.Changes(ctx, "r1", named, main); err != nil || ch.Total != 3 || ch.Files[0].Path != ".config/qits/a.yml" {
		t.Errorf("named files %+v %v", ch, err)
	}
	if d, err := c.Diff(ctx, "r1", res.SHA, main, "x.go"); err != nil || d.Path != "x.go" || !strings.Contains(d.Diff, "a/x.go") {
		t.Errorf("diff %+v %v", d, err)
	}
	if s, err := c.Submodule(ctx, "r1", res.SHA, main, "c/s"); err != nil || s.Path != "c/s" || *s.Detail == "" {
		t.Errorf("submodule %+v %v", s, err)
	}
	if d, err := c.SubmoduleDiff(ctx, "r1", res.SHA, main, "c/s", "f"); err != nil || d.Path != "f" {
		t.Errorf("submodule diff %+v %v", d, err)
	}

	// A commit or base it does not hold, and a repository it does not have.
	gh.Forget("r1", second)
	for name, call := range map[string]func() error{
		"log":            func() error { _, err := c.Log(ctx, "r1", second, main); return err },
		"changes":        func() error { _, err := c.Changes(ctx, "r1", res.SHA, "nope"); return err },
		"diff":           func() error { _, err := c.Diff(ctx, "r1", "nope", main, "a"); return err },
		"submodule":      func() error { _, err := c.Submodule(ctx, "r1", "nope", main, "a"); return err },
		"submodule diff": func() error { _, err := c.SubmoduleDiff(ctx, "r1", "nope", main, "a", "f"); return err },
	} {
		if err := call(); !errors.Is(err, githost.ErrNoSuchRev) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := c.Log(ctx, "nope", res.SHA, main); !errors.Is(err, githost.ErrNotFound) || errors.Is(err, githost.ErrNoSuchRev) {
		t.Errorf("no repository: %v", err)
	}
	gh.Delete("r1", "ticket/a")
	if _, err := c.Branch(ctx, "r1", "ticket/a"); !errors.Is(err, githost.ErrNotFound) {
		t.Errorf("a deleted branch: %v", err)
	}

	// A fixed answer holds for every call of its read until it is dropped.
	for _, read := range []string{ReadLog, ReadChanges, ReadDiff, ReadSubmodule, ReadSubmoduleDiff, ReadFile, ReadRepositories, ReadBranch} {
		gh.Answer(read, http.StatusServiceUnavailable, nil)
	}
	for name, call := range map[string]func() error{
		"log":            func() error { _, err := c.Log(ctx, "r1", res.SHA, main); return err },
		"changes":        func() error { _, err := c.Changes(ctx, "r1", res.SHA, main); return err },
		"diff":           func() error { _, err := c.Diff(ctx, "r1", res.SHA, main, "a"); return err },
		"submodule":      func() error { _, err := c.Submodule(ctx, "r1", res.SHA, main, "a"); return err },
		"submodule diff": func() error { _, err := c.SubmoduleDiff(ctx, "r1", res.SHA, main, "a", "f"); return err },
		"file":           func() error { _, err := c.File(ctx, "r1", "main", "a"); return err },
		"repositories":   func() error { _, err := c.ProjectRepositories(ctx, "p1"); return err },
		"branch":         func() error { _, err := c.Branch(ctx, "r1", "main"); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "503") {
			t.Errorf("%s: %v", name, err)
		}
	}
	gh.Answer(ReadLog, 0, nil)
	if _, err := c.Log(ctx, "r1", res.SHA, main); err != nil {
		t.Errorf("a dropped answer: %v", err)
	}
}

// The bus keeps what is published, by name, until Reset.
func TestBus(t *testing.T) {
	b := &Bus{}
	for _, n := range []string{"A", "B", "A"} {
		if id, err := b.Publish(ctx, eventstream.Event{ID: "id-" + n, Name: n}); err != nil || id != "id-"+n {
			t.Fatalf("publish: %q %v", id, err)
		}
	}
	if got := strings.Join(b.Names(), ","); got != "A,B,A" {
		t.Errorf("names %s", got)
	}
	if len(b.Of("A")) != 2 || len(b.Of("B")) != 1 || b.Of("C") != nil {
		t.Errorf("of: %v", b.Events)
	}
	b.Reset()
	if len(b.Names()) != 0 {
		t.Error("reset kept events")
	}
}

// A minted bearer passes the validator with its roles and claims; a token
// from another key does not.
func TestIdp(t *testing.T) {
	idp := NewIdp(t)
	other := NewIdp(t)
	ok := idp.Validator().Middleware("qits:agent")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(bearer string) int {
		r, _ := http.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := &statusWriter{h: http.Header{}}
		ok.ServeHTTP(w, r)
		return w.code
	}
	if code := call(idp.MintWith(t, map[string]any{"project": "p1"}, "qits:agent")); code != http.StatusNoContent {
		t.Errorf("agent bearer: %d", code)
	}
	if code := call(idp.Mint(t, "qits:desk")); code != http.StatusForbidden {
		t.Errorf("wrong role: %d", code)
	}
	if code := call(other.Mint(t, "qits:agent")); code != http.StatusUnauthorized {
		t.Errorf("another idp's bearer: %d", code)
	}
}

// A closed idp keeps its port and answers no call: a port it gave back
// could be bound by another test's server, whose 401 would read as idp's
// (qits-3976, TestDirectIngressAnswers503WhileIdpIsAway).
func TestAClosedIdpKeepsItsPortAndAnswersNothing(t *testing.T) {
	idp := NewIdp(t)
	u, err := url.Parse(idp.URL)
	if err != nil {
		t.Fatal(err)
	}
	idp.Close()
	if l, err := net.Listen("tcp", u.Host); err == nil {
		l.Close()
		t.Fatalf("the closed idp gave its port %s back", u.Host)
	}
	for _, path := range []string{"/.well-known/openid-configuration", "/token", "/api/tokens/introspect"} {
		res, err := http.Post(idp.URL+path, "application/x-www-form-urlencoded", strings.NewReader("grant_type=client_credentials"))
		if err == nil {
			res.Body.Close()
			t.Fatalf("%s: the closed idp answered %d", path, res.StatusCode)
		}
	}
}

type statusWriter struct {
	h    http.Header
	code int
}

func (w *statusWriter) Header() http.Header         { return w.h }
func (w *statusWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *statusWriter) WriteHeader(code int)        { w.code = code }

// Each Database is a fresh schema with the migrations applied, apart from
// every other.
func TestDatabase(t *testing.T) {
	a, b := Database(t), Database(t)
	if _, err := a.Exec(ctx, "insert into repository_counter (repo_id) values ('r1')"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(ctx, "select count(*) from repository_counter").Scan(&n); err != nil || n != 0 {
		t.Errorf("the second schema sees %d rows (%v)", n, err)
	}
}

// Start runs the whole service: ready, with its routes on another mux too.
func TestStart(t *testing.T) {
	env := Start(t)
	res, err := http.Get(env.URL + "/release/q/health/ready")
	if err != nil {
		t.Fatal(err)
	}
	var h health.Response
	_ = json.NewDecoder(res.Body).Decode(&h)
	res.Body.Close()
	if res.StatusCode != 200 || h.Status != health.Up {
		t.Errorf("ready: %d %+v", res.StatusCode, h)
	}
	mux := &countMux{}
	env.Register(mux)
	if mux.n < 20 {
		t.Errorf("%d routes registered", mux.n)
	}
	var _ app.Mux = mux
	if env.Deps.Requests == nil || env.Deps.Config.GithostURL != env.Githost.URL {
		t.Errorf("deps %+v", env.Deps.Config)
	}
}

type countMux struct{ n int }

func (m *countMux) Handle(string, http.Handler)                                 { m.n++ }
func (m *countMux) HandleFunc(string, func(http.ResponseWriter, *http.Request)) { m.n++ }
