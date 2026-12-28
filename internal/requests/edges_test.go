package requests_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// faulty is the test's githost with failures put in: a set error answers
// that call, and merge, when set, answers merges.
type faulty struct {
	requests.Githost
	mu                              sync.Mutex
	repository, project, file, head error
	merge                           func(githost.Merge) (githost.MergeResult, error)
}

func (f *faulty) Repository(ctx context.Context, id string) (githost.Repository, error) {
	if f.repository != nil {
		return githost.Repository{}, f.repository
	}
	return f.Githost.Repository(ctx, id)
}

func (f *faulty) ProjectRepositories(ctx context.Context, p string) ([]githost.Repository, error) {
	if f.project != nil {
		return nil, f.project
	}
	return f.Githost.ProjectRepositories(ctx, p)
}

func (f *faulty) File(ctx context.Context, id, rev, path string) (string, error) {
	if f.file != nil {
		return "", f.file
	}
	return f.Githost.File(ctx, id, rev, path)
}

func (f *faulty) Branch(ctx context.Context, id, name string) (githost.Branch, error) {
	if f.head != nil {
		return githost.Branch{}, f.head
	}
	return f.Githost.Branch(ctx, id, name)
}

func (f *faulty) Merge(ctx context.Context, id string, m githost.Merge) (githost.MergeResult, error) {
	f.mu.Lock()
	merge := f.merge
	f.mu.Unlock()
	if merge != nil {
		return merge(m)
	}
	return f.Githost.Merge(ctx, id, m)
}

// withFaults is the service of env on a githost that fails as f says. It
// has no logger of its own, so it logs to the default one.
func withFaults(env *testkit.Env) (*requests.Service, *faulty) {
	f := &faulty{Githost: env.Deps.Requests.Githost}
	return &requests.Service{DB: env.Deps.DB, Githost: f, Events: env.Deps.Requests.Events, Projects: env.Deps.Requests.Projects}, f
}

var errDown = errors.New("connection refused")

// The caller is read off the checked bearer: preferred_username over the
// subject, and an agent's project and git_refs. A bearer it cannot read
// past the subject still names the subject.
func TestCallerFrom(t *testing.T) {
	if c := requests.CallerFrom(ctx); c.Principal != "" || c.Roles != nil {
		t.Fatalf("no bearer: %+v", c)
	}
	idp := testkit.NewIdp(t)
	raw := idp.MintWith(t, map[string]any{"preferred_username": "ada", "project": "p1", "git_refs": []string{"refs/heads/ticket/*"}}, "qits:agent")
	claims := func(raw string) context.Context {
		return auth.WithClaims(ctx, &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: "sub-1"}, Groups: []string{"qits:agent"}, Raw: raw})
	}
	c := requests.CallerFrom(claims(raw))
	if c.Principal != "ada" || c.Project != "p1" || !slices.Equal(c.GitRefs, []string{"refs/heads/ticket/*"}) || !slices.Equal(c.Roles, []string{"qits:agent"}) {
		t.Fatalf("%+v", c)
	}
	plain := idp.Mint(t, "qits:admin")
	if c := requests.CallerFrom(claims(plain)); c.Principal != "sub-1" || c.Project != "" {
		t.Fatalf("no username: %+v", c)
	}
	// Absent, null and blank are no project claim; a value that is no string is one.
	for want, projects := range map[bool][]any{true: {nil, "", " \t"}, false: {"p1", "*", []string{"p1"}, []string{}, 7}} {
		for _, p := range projects {
			raw := idp.MintWith(t, map[string]any{"project": p, "context_kind": "desk-delivery"}, "qits:agent")
			if c := requests.CallerFrom(claims(raw)); c.NoProject != want {
				t.Errorf("project %v: %+v", p, c)
			}
		}
	}
	if !requests.CallerFrom(claims(plain)).NoProject || requests.CallerFrom(ctx).NoProject || requests.CallerFrom(claims("a.b")).NoProject {
		t.Error("only a token that was read can have no project claim")
	}
	// Two claims that name different agents are told; the id is read as ever.
	const id, other = "01a2aa21-3f3d-7a48-bf37-e1b4e16ad0f8", "01a2aa21-3f3e-7a48-bf37-e1b4e16ad0f8"
	for _, c := range []struct {
		agentID, agent any
		want           bool
	}{{id, id, false}, {id, strings.ToUpper(id), false}, {id, nil, false}, {nil, id, false}, {id, " ", false}, {nil, nil, false},
		{id, other, true}, {id, "developer", true}, {7, id, true}} {
		for _, project := range []any{nil, "p1"} {
			raw := idp.MintWith(t, map[string]any{"agent_id": c.agentID, "agent": c.agent, "project": project}, "qits:agent")
			got := requests.CallerFrom(claims(raw))
			if got.TwoAgents != c.want || c.agentID == id && got.AgentID != id {
				t.Errorf("agent_id %v, agent %v: %+v", c.agentID, c.agent, got)
			}
		}
	}
	body := base64.RawURLEncoding.EncodeToString([]byte(`[1]`))
	for _, bad := range []string{"", "a.b", "a.%%%.c", "a." + body + ".c"} {
		if c := requests.CallerFrom(claims(bad)); c.Principal != "sub-1" || c.Project != "" || c.GitRefs != nil {
			t.Fatalf("%q: %+v", bad, c)
		}
	}
}

// main alone is a request too: it fast-forwards the fold to main, and its
// stated priority is main's. Asking again answers the same request.
func TestAMainOnlyRequest(t *testing.T) {
	_, s, gh := setup(t)
	a, err := s.Open(ctx, repo, "refs/heads/main", "high", system)
	if err != nil {
		t.Fatal(err)
	}
	r := a.Request
	if a.Placement.Outcome != requests.Created || !slices.Equal(sources(r), []string{"main"}) || r.Priority != "HIGH" ||
		r.State != requests.Folded || *r.MergedSha != gh.Head(repo, "main") || *r.Sources[0].HeadSha != gh.Head(repo, "main") {
		t.Fatalf("%+v %+v", a.Placement, r)
	}
	if m := gh.Merges(); len(m) != 1 || m[0].Message != "Release request ci-rr-1: main" || m[0].RepoName != "qits-ci-service" || m[0].ProjectID != "p1" {
		t.Fatalf("%+v", m)
	}
	c, err := s.CommitsOf(ctx, repo, "ci-rr-1")
	if err != nil || len(c.Commits) != 0 || len(c.FoldParents) != 0 || !strings.Contains(*c.Detail, "brought nothing in") {
		t.Fatalf("main alone brings nothing over main: %v %+v", err, c)
	}
	again := open(t, s, "main")
	if again.Placement.Outcome != requests.Present || again.Request.ID != r.ID {
		t.Fatalf("%+v", again.Placement)
	}
	// Without a priority main keeps the default.
	if _, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system); err != nil {
		t.Fatal(err)
	}
	if n := open(t, s, "main"); n.Request.QualifiedID != "ci-rr-2" || n.Request.Priority != requests.DefaultPriority {
		t.Fatalf("%+v", n.Request)
	}
}

// Asking again for a branch with a priority restates it, and folds
// nothing; through join as well.
func TestAskingAgainRestatesThePriority(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	merges := len(gh.Merges())
	a, err := s.Open(ctx, repo, "ticket/qits-1", "BLOCKING", system)
	if err != nil || a.Placement.Outcome != requests.Present || a.Request.Priority != "BLOCKING" {
		t.Fatalf("%v %+v", err, a)
	}
	j, err := s.Join(ctx, repo, "ci-rr-1", "ticket/qits-1", "lowest", system)
	if err != nil || j.Placement.Outcome != requests.Present || j.Request.Sources[1].Priority != "LOWEST" || j.Placement.Queued {
		t.Fatalf("%v %+v", err, j)
	}
	if j, _ := s.Join(ctx, repo, "ci-rr-1", "ticket/qits-1", "", system); j.Request.Sources[1].Priority != "LOWEST" {
		t.Fatalf("no priority keeps the one stated: %+v", j.Request.Sources[1])
	}
	if len(gh.Merges()) != merges {
		t.Fatal("a restated priority folded")
	}
	// Joining main to a request adds nothing; with a priority it restates
	// main's.
	j, err = s.Join(ctx, repo, "ci-rr-1", "main", "HIGH", system)
	if err != nil || j.Placement.Outcome != requests.Present || j.Request.Sources[0].Priority != "HIGH" {
		t.Fatalf("%v %+v", err, j)
	}
}

// What join refuses before it reads anything, and for whom.
func TestJoinRefusesTheCaller(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	for _, c := range []struct {
		branch, priority string
		caller           requests.Caller
		status           int
		words            string
	}{
		{"ticket/qits-2", "", requests.Caller{Roles: []string{"qits:desk", "qits:agent"}, Project: "p1"}, http.StatusForbidden, "desk"},
		{"", "", system, http.StatusBadRequest, "branch"},
		{"ticket/qits-2", "SOON", system, http.StatusBadRequest, "priority"},
		{"ticket/qits-2", "", requests.Caller{Roles: []string{"qits:agent"}, Project: "p2"}, http.StatusForbidden, "own project"},
	} {
		_, err := s.Join(ctx, repo, "ci-rr-1", c.branch, c.priority, c.caller)
		refusal(t, err, c.status, c.words)
	}
}

// A fold that finds the sources where they were changes nothing and
// announces nothing.
func TestAnUnchangedFold(t *testing.T) {
	env, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	env.Bus.Reset()
	if err := s.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	merges := len(gh.Merges())
	s.FoldOwed(ctx)
	after, _ := s.Get(ctx, repo, r.ID)
	if len(gh.Merges()) != merges+1 || after.State != requests.Folded || *after.MergedSha != *r.MergedSha || len(env.Bus.Names()) != 0 {
		t.Fatalf("%d merges, %+v, %v", len(gh.Merges())-merges, after, env.Bus.Names())
	}
	// Folding it again owes nothing, so it asks nothing.
	if retry, err := s.Fold(ctx, r.ID); err != nil || retry || len(gh.Merges()) != merges+1 {
		t.Fatalf("%v %v", retry, err)
	}
	if retry, err := s.Fold(ctx, "no-such-request"); err != nil || retry {
		t.Fatalf("an unknown request: %v %v", retry, err)
	}
}

// A fold the githost reports partly (a source left out because another
// contains it) records the heads it knows.
func TestASkippedSource(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	open(t, s, branch(gh, "ticket/qits-1"))
	f.merge = func(m githost.Merge) (githost.MergeResult, error) {
		return githost.MergeResult{Outcome: githost.FastForward, SHA: "abc1234", Skipped: []string{"refs/heads/main"}}, nil
	}
	_ = s.BranchMoved(ctx, repo, "main")
	s.FoldOwed(ctx)
	r, _ := s.Get(ctx, repo, "ci-rr-1")
	if *r.MergedSha != "abc1234" || *r.Sources[1].HeadSha != "abc1234" || *r.Sources[0].HeadSha == "abc1234" {
		t.Fatalf("%+v", r.Sources)
	}
}

// A request whose very first fold is a fast-forward (so main is in res.Skipped)
// still records main's head_sha so release bound() does not fail with "main moved".
func TestFirstFoldFastForwardRecordsMainHead(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	b := branch(gh, "ticket/qits-ff")
	mainHead := gh.Head(repo, "main")
	f.merge = func(m githost.Merge) (githost.MergeResult, error) {
		return githost.MergeResult{Outcome: githost.FastForward, SHA: "ff12345", Skipped: []string{"refs/heads/main"}}, nil
	}
	open(t, s, b)
	r, _ := s.Get(ctx, repo, "ci-rr-1")
	if r.Sources[0].HeadSha == nil || *r.Sources[0].HeadSha != mainHead {
		t.Fatalf("main HeadSha = %v, want %q", r.Sources[0].HeadSha, mainHead)
	}
	if r.Sources[1].HeadSha == nil || *r.Sources[1].HeadSha != "ff12345" {
		t.Fatalf("branch HeadSha = %v, want ff12345", r.Sources[1].HeadSha)
	}
}

// The githost's answer is stale when a source changed while it folded: it
// is not applied, and the fold stays owed.
func TestAStaleFoldIsNotApplied(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	open(t, s, branch(gh, "ticket/qits-1"))
	branch(gh, "ticket/qits-2")
	before, _ := s.Get(ctx, repo, "ci-rr-1")
	f.merge = func(m githost.Merge) (githost.MergeResult, error) {
		f.mu.Lock()
		f.merge = nil
		f.mu.Unlock()
		// Another writer joins a branch while the githost folds.
		if _, err := env.Deps.Requests.Join(ctx, repo, "ci-rr-1", "ticket/qits-2", "", system); err != nil {
			t.Error(err)
		}
		return githost.MergeResult{Outcome: githost.Merged, SHA: "stale", Parents: []string{"a", "b"}}, nil
	}
	_ = s.BranchMoved(ctx, repo, "main")
	if _, err := s.Fold(ctx, before.ID); err != nil {
		t.Fatal(err)
	}
	r, _ := s.Get(ctx, repo, "ci-rr-1")
	if r.MergedSha == nil || *r.MergedSha == "stale" || len(r.Sources) != 3 {
		t.Fatalf("%+v", r)
	}
}

// A long githost error is kept short in the fold's record.
func TestAnUnreachableFoldIsRecordedShort(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	f.merge = func(githost.Merge) (githost.MergeResult, error) {
		return githost.MergeResult{}, errors.New(strings.Repeat("e", 3000))
	}
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	if r.State != requests.Pending {
		t.Fatalf("%+v", r)
	}
	var outcome, detail string
	if err := env.Deps.DB.QueryRow(ctx, "select outcome, detail from release_request_fold where request_id = $1", r.ID).Scan(&outcome, &detail); err != nil {
		t.Fatal(err)
	}
	if outcome != requests.FoldUnreachable || len(detail) != 1000+len("…") {
		t.Fatalf("%s %d", outcome, len(detail))
	}
}

// A request whose githost row has no name is named by its id.
func TestNoShortSlugNamesTheRepository(t *testing.T) {
	_, s, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: "r9", ProjectID: "p1"})
	_, err := s.Open(ctx, "r9", "ticket/qits-1", "", system)
	refusal(t, err, http.StatusConflict, "Repository r9 has no short slug")
}

// A githost that cannot be read is a 503 at the API, not a 404.
func TestAnUnreadableRepository(t *testing.T) {
	env, _, _ := setup(t)
	s, f := withFaults(env)
	f.repository = errDown
	_, err := s.Open(ctx, repo, "ticket/qits-1", "", system)
	var p *requests.Problem
	if !errors.Is(err, requests.ErrGithost) || errors.As(err, &p) {
		t.Fatalf("%v", err)
	}
}

// A freeze level that cannot be read, does not parse or does not say is
// skipped for the next one.
func TestFreezeLevelsThatDoNotAnswer(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", Name: "qits-qits", Archetype: "PROJECT"})
	gh.SetFile("w", ".config/qits/project.yml", "release_requests:\n  feature_freeze: 5\n")
	threshold := func(b string) requests.FreezeView {
		t.Helper()
		a, err := s.Open(ctx, repo, branch(gh, b), "", system)
		if err != nil {
			t.Fatal(err)
		}
		return a.Request.FeatureFreeze
	}
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: [\n")
	if fr := threshold("ticket/qits-1"); fr.Source != requests.FromProject || fr.Threshold != 5 {
		t.Fatalf("does not parse: %+v", fr)
	}
	gh.SetFile(repo, ".config/qits/release-requests.yml", "other: 1\n")
	if fr := threshold("ticket/qits-2"); fr.Source != requests.FromProject {
		t.Fatalf("does not say: %+v", fr)
	}
	f.project = errDown
	if fr := threshold("ticket/qits-3"); fr.Source != requests.FromPlatform || fr.Threshold != requests.DefaultFreeze {
		t.Fatalf("no wrapper: %+v", fr)
	}
	f.project, f.file = nil, errDown
	if fr := threshold("ticket/qits-4"); fr.Source != requests.FromPlatform {
		t.Fatalf("no file read: %+v", fr)
	}
}

// What the writes on one request refuse past what open refuses.
func TestWritesOnAClosedOrUnknownRequest(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	if _, err := s.Withdraw(ctx, repo, "ci-rr-1", "superseded", system); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Get(ctx, repo, "ci-rr-1"); *v.Detail != "superseded" {
		t.Fatalf("%+v", v)
	}
	open(t, s, branch(gh, "ticket/qits-3")) // ci-rr-2
	_, err := s.SetPriority(ctx, repo, "ci-rr-1", "ticket/qits-1", "LOW", system)
	refusal(t, err, http.StatusConflict, "The repository's open request is ci-rr-2")
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-1", "x", system)
	refusal(t, err, http.StatusConflict, "do not move")
	_, err = s.SetPriority(ctx, repo, "ci-rr-1", " ", "LOW", system)
	refusal(t, err, http.StatusBadRequest, "branch")
	_, err = s.SetPriority(ctx, repo, "ci-rr-1", "ticket/qits-1", "SOON", system)
	refusal(t, err, http.StatusBadRequest, "priority")
	_, err = s.Move(ctx, repo, "ci-rr-1", "", "x", system)
	refusal(t, err, http.StatusBadRequest, "branch")
	_, err = s.ListProject(ctx, "p1", requests.ProjectList{State: "closed"})
	refusal(t, err, http.StatusBadRequest, "state")
	other := requests.Caller{Roles: []string{"qits:agent"}, Project: "p2"}
	_, err = s.SetPriority(ctx, repo, "ci-rr-2", "ticket/qits-3", "LOW", other)
	refusal(t, err, http.StatusForbidden, "own project")
	_, err = s.Withdraw(ctx, repo, "ci-rr-2", "", other)
	refusal(t, err, http.StatusForbidden, "own project")
	for name, call := range map[string]func() error{
		"get":      func() error { _, err := s.Get(ctx, repo, "ci-rr-9"); return err },
		"priority": func() error { _, err := s.SetPriority(ctx, repo, "ci-rr-9", "main", "LOW", system); return err },
		"move":     func() error { _, err := s.Move(ctx, repo, "ci-rr-9", "main", "x", system); return err },
		"withdraw": func() error { _, err := s.Withdraw(ctx, repo, "ci-rr-9", "", system); return err },
		"commits":  func() error { _, err := s.CommitsOf(ctx, repo, "ci-rr-9"); return err },
		"other":    func() error { _, err := s.Get(ctx, "r2", "ci-rr-2"); return err },
	} {
		var p *requests.Problem
		if err := call(); !errors.As(err, &p) || p.Status != http.StatusNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A nameless withdraw says only that.
	if v, err := s.Withdraw(ctx, repo, "ci-rr-2", "", requests.Caller{Roles: []string{"qits:system"}}); err != nil || *v.Detail != "Withdrawn" {
		t.Fatalf("%v %+v", err, v)
	}
}

// A withdrawn queued request leaves the active one with nothing queued.
func TestWithdrawAQueuedRequest(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	if w, err := s.Withdraw(ctx, repo, "ci-rr-2", "", system); err != nil || w.State != requests.Withdrawn {
		t.Fatalf("%v %+v", err, w)
	}
	if a, _ := s.Get(ctx, repo, "ci-rr-1"); a.QueuedNextQualifiedID != nil || a.State != requests.Folded {
		t.Fatalf("%+v", a)
	}
}

// Where the fold names no commit for main (another source contains it),
// the reads take main's head now; where main is gone too, the fold cannot
// be read.
func TestABaseFromMainsHead(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	open(t, s, branch(gh, "ticket/qits-1"))
	tip := gh.Push(repo, "ticket/qits-1")
	f.merge = func(m githost.Merge) (githost.MergeResult, error) {
		return githost.MergeResult{Outcome: githost.FastForward, SHA: tip, Skipped: []string{"refs/heads/main"}}, nil
	}
	_ = s.BranchMoved(ctx, repo, "ticket/qits-1")
	s.FoldOwed(ctx)
	c, err := s.ChangesOf(ctx, repo, "ci-rr-1", 0)
	if err != nil || *c.MergedSha != tip || *c.Base != gh.Head(repo, "main") || len(c.Files) != 1 {
		t.Fatalf("%v %+v", err, c)
	}
	f.head = githost.ErrNotFound
	if c, err := s.CommitsOf(ctx, repo, "ci-rr-1"); err != nil || *c.Detail != "The fold is no longer in the repository's history" {
		t.Fatalf("%v %+v", err, c)
	}
	f.head = errDown
	if _, err := s.CommitsOf(ctx, repo, "ci-rr-1"); !errors.Is(err, requests.ErrGithost) {
		t.Fatalf("%v", err)
	}
}

// The listener skips what it cannot act on: no repository or branch, or a
// name it does not handle.
func TestTheListenerSkips(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	handle := s.Listener().Handle
	for _, f := range []eventstream.Frame{
		{Name: requests.NamePublishCommit, Payload: `{"branch": "main"}`},
		{Name: requests.NameDeleteBranch, Payload: `{"repoId": "r1"}`},
		{Name: "SCMPublishTag", Payload: `{"repoId": "r1", "branch": "main"}`},
	} {
		if err := handle(ctx, nil, f); err != nil {
			t.Fatal(err)
		}
	}
	if ids, _ := store.New(s.DB).ListOwedFolds(ctx, requests.FoldStates); len(ids) != 0 {
		t.Fatalf("a skipped event owes a fold: %v", ids)
	}
}

// A push or a deletion that concerns no request changes nothing; a push
// to a queued request's branch waits for it to become active.
func TestBranchEventsWithoutARequest(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2")) // ci-rr-2, queued
	merges := len(gh.Merges())
	hear(t, s, requests.NamePublishCommit, repo, "ticket/qits-2")
	for _, b := range []string{"rel/ci-rr-9/fold", "rel/ci-rr-2/fold", "release/x", "ticket/qits-9"} {
		hear(t, s, requests.NameDeleteBranch, repo, b)
	}
	s.FoldOwed(ctx)
	if len(gh.Merges()) != merges {
		t.Fatalf("%d merges", len(gh.Merges())-merges)
	}
	// The queued request's only branch deleted: it is withdrawn, and the
	// active request has nothing queued behind it any more.
	hear(t, s, requests.NameDeleteBranch, repo, "ticket/qits-2")
	if q, _ := s.Get(ctx, repo, "ci-rr-2"); q.State != requests.Withdrawn {
		t.Fatalf("%+v", q)
	}
	if a, _ := s.Get(ctx, repo, "ci-rr-1"); a.QueuedNextQualifiedID != nil {
		t.Fatalf("%+v", a)
	}
	// A withdrawn request's fold branch, deleted, is not made again.
	_, _ = s.Withdraw(ctx, repo, "ci-rr-1", "", system)
	hear(t, s, requests.NameDeleteBranch, repo, "rel/ci-rr-1/fold")
	s.FoldOwed(ctx)
	if len(gh.Merges()) != merges {
		t.Fatalf("%d merges", len(gh.Merges())-merges)
	}
}

// The folder stops between two folds once it is told to stop.
func TestTheFolderStopsBetweenFolds(t *testing.T) {
	env, _, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "two", ShortSlug: "two"})
	s, f := withFaults(env)
	f.merge = func(githost.Merge) (githost.MergeResult, error) { return githost.MergeResult{}, errDown }
	open(t, s, branch(gh, "ticket/qits-1"))
	gh.Push("r2", "ticket/qits-1")
	if _, err := s.Open(ctx, "r2", "ticket/qits-1", "", system); err != nil {
		t.Fatal(err)
	}
	stop, cancel := context.WithCancel(ctx)
	var asked int
	f.merge = func(githost.Merge) (githost.MergeResult, error) {
		asked++
		cancel()
		return githost.MergeResult{}, errDown
	}
	s.FoldOwed(stop)
	if asked != 1 {
		t.Fatalf("%d folds after the stop", asked)
	}
}

// The folder folds what is owed on its own, every interval, without a
// kick.
func TestTheFolderRunsOnItsInterval(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { s.Run(runCtx, 20*time.Millisecond); close(done) }()
	defer func() { cancel(); <-done }()
	for round := range 2 {
		before := len(gh.Merges())
		gh.Push(repo, "ticket/qits-1")
		if err := store.New(s.DB).OweFold(ctx, r.ID); err != nil { // owed, with no kick
			t.Fatal(err)
		}
		for deadline := time.Now().Add(10 * time.Second); len(gh.Merges()) == before; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("round %d folded nothing", round)
			}
		}
	}
}

// A source moves into the request already queued: nothing is minted, and
// the source keeps the time it was first added, so it folds before the
// queued request's later branches.
func TestAMoveToTheQueuedRequest(t *testing.T) {
	env, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 2\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	open(t, s, branch(gh, "ticket/qits-3")) // ci-rr-2, queued
	env.Bus.Reset()
	m, err := s.Move(ctx, repo, "CI-RR-1", "refs/heads/ticket/qits-2", "later", system)
	if err != nil || m.To.QualifiedID != "ci-rr-2" || !slices.Equal(sources(m.To), []string{"main", "ticket/qits-2", "ticket/qits-3"}) {
		t.Fatalf("%v %+v", err, m.To)
	}
	e := env.Bus.Of(events.NameSourceMoved)
	if len(e) != 1 || e[0].Payload.(events.SourceMoved).Minted {
		t.Fatalf("%v", env.Bus.Names())
	}
	raw, _ := json.Marshal(m.From)
	if !strings.Contains(string(raw), `"queuedNextQualifiedId":"ci-rr-2"`) {
		t.Fatalf("%s", raw)
	}
}
