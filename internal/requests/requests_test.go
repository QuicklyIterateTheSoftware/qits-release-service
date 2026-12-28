package requests_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const repo = "r1"

var (
	ctx    = context.Background()
	system = requests.Caller{Principal: "tester", Roles: []string{"qits:system"}}
)

// setup runs the service with one repository, ci, in project p1.
func setup(t *testing.T) (*testkit.Env, *requests.Service, *testkit.Githost) {
	t.Helper()
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: repo, ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci", Archetype: "SERVICE"})
	return env, env.Deps.Requests, env.Githost
}

// branch pushes a branch, so a fold finds it.
func branch(gh *testkit.Githost, name string) string {
	gh.Push(repo, name)
	return name
}

func open(t *testing.T, s *requests.Service, b string) requests.Asked {
	t.Helper()
	a, err := s.Open(ctx, repo, b, "", system)
	if err != nil {
		t.Fatalf("open %s: %v", b, err)
	}
	return a
}

func refusal(t *testing.T, err error, status int, words string) {
	t.Helper()
	var p *requests.Problem
	if !errors.As(err, &p) || p.Status != status || !strings.Contains(p.Message, words) {
		t.Fatalf("got %v, want %d naming %q", err, status, words)
	}
}

func sources(v requests.View) []string {
	var out []string
	for _, s := range v.Sources {
		out = append(out, s.Name)
	}
	return out
}

// Opening a request names it <short slug>-rr-1, folds main and the branch
// onto rel/ci-rr-1/fold through the githost's merge API, and announces it.
func TestOpenFoldsANewRequest(t *testing.T) {
	env, s, gh := setup(t)
	a := open(t, s, branch(gh, "ticket/qits-1"))
	r := a.Request
	if r.QualifiedID != "ci-rr-1" || r.BackingBranch != "rel/ci-rr-1/fold" || a.Placement.Outcome != requests.Created || a.Placement.Queued {
		t.Fatalf("%+v %+v", r, a.Placement)
	}
	if r.State != requests.Folded || r.MergedSha == nil || *r.MergedSha != gh.Head(repo, "rel/ci-rr-1/fold") {
		t.Fatalf("not folded: %+v", r)
	}
	if !slices.Equal(sources(r), []string{"main", "ticket/qits-1"}) || !r.Sources[1].Feature || r.Sources[1].HeadSha == nil {
		t.Fatalf("sources: %+v", r.Sources)
	}
	m := gh.Merges()
	if len(m) != 1 || m[0].Target != "refs/heads/rel/ci-rr-1/fold" || !m[0].Rebuild || !m[0].VersionPins || !m[0].GitlinkPins ||
		!slices.Equal(m[0].Sources, []string{"refs/heads/main", "refs/heads/ticket/qits-1"}) || m[0].Author.Name != "qits-release" {
		t.Fatalf("merge: %+v", m)
	}
	if slices.Contains(gh.Bearers(), "") || gh.Bearers()[0] != "Bearer service-bearer" {
		t.Fatalf("a call without the service's bearer: %v", gh.Bearers())
	}
	states := env.Bus.Of(events.NameStateChanged)
	if len(states) != 2 {
		t.Fatalf("state events: %v", env.Bus.Names())
	}
	first, second := states[0].Payload.(events.StateChanged), states[1].Payload.(events.StateChanged)
	if first.State != requests.Pending || first.PreviousState != "" || first.ReleaseRequestQualifiedID != "ci-rr-1" ||
		first.ProjectSlug != "qits" || text(first.RepoName) != "qits-ci-service" || text(second.RepoName) != "qits-ci-service" || second.ProjectSlug != "qits" ||
		second.State != requests.Folded || second.PreviousState != requests.Pending || *second.MergedSha != *r.MergedSha ||
		!slices.Equal(second.Branches, []string{"main", "ticket/qits-1"}) {
		t.Fatalf("%+v %+v", first, second)
	}
	changed := env.Bus.Of(events.NameChanged)
	if len(changed) != 1 {
		t.Fatalf("changed events: %v", env.Bus.Names())
	}
	c := changed[0].Payload.(events.Changed)
	if c.MergedSha != *r.MergedSha || c.BackingBranch != "rel/ci-rr-1/fold" || c.PreRun != "PENDING" || c.Priority != "MEDIUM" || c.ProjectID != "" || c.RepoID != repo || c.RepoName == nil || *c.RepoName != "qits-ci-service" || c.ProjectSlug != "qits" {
		t.Fatalf("%+v", c)
	}
}

// A second branch joins the active request and folds it again; asking for
// a branch already on it adds nothing.
func TestOpenJoinsTheActiveRequest(t *testing.T) {
	env, s, gh := setup(t)
	first := open(t, s, branch(gh, "ticket/qits-1")).Request
	again := open(t, s, "ticket/qits-1")
	if again.Placement.Outcome != requests.Present || again.Request.ID != first.ID || len(gh.Merges()) != 1 {
		t.Fatalf("%+v, %d merges", again.Placement, len(gh.Merges()))
	}
	env.Bus.Reset()
	a := open(t, s, branch(gh, "ticket/qits-2"))
	if a.Placement.Outcome != requests.Joined || a.Request.ID != first.ID || !strings.Contains(a.Placement.Detail, "2 of 3 counted branches") {
		t.Fatalf("%+v", a.Placement)
	}
	if a.Request.State != requests.Folded || *a.Request.MergedSha == *first.MergedSha || a.Request.FeatureFreeze.Features != 2 {
		t.Fatalf("%+v", a.Request)
	}
	if got := env.Bus.Names(); !slices.Equal(got, []string{events.NameBranchDeliveryChanged, events.NameStateChanged, events.NameStateChanged, events.NameChanged}) {
		t.Fatalf("events: %v", got)
	}
}

// What a request refuses to open for.
func TestOpenRefuses(t *testing.T) {
	env, s, gh := setup(t)
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "no-slug"})
	_, err := s.Open(ctx, "r2", "ticket/qits-1", "", system)
	var p *requests.Problem
	if !errors.As(err, &p) || p.Status != http.StatusConflict || p.Code != requests.NoShortSlug {
		t.Fatalf("no short slug: %v", err)
	}
	_, err = s.Open(ctx, "nope", "ticket/qits-1", "", system)
	refusal(t, err, http.StatusNotFound, "nope")
	for _, b := range []string{"", "rel/ci-rr-1/fold", "release/x", "a..b", "x y"} {
		_, err = s.Open(ctx, repo, b, "", system)
		refusal(t, err, http.StatusBadRequest, "")
	}
	_, err = s.Open(ctx, repo, "ticket/qits-1", "URGENT", system)
	refusal(t, err, http.StatusBadRequest, "priority")
	desk := requests.Caller{Principal: "desk", Roles: []string{"qits:desk-admin", "qits:desk"}}
	_, err = s.Open(ctx, repo, "ticket/qits-1", "", desk)
	refusal(t, err, http.StatusForbidden, "desk")
	other := requests.Caller{Roles: []string{"qits:agent"}, Project: "p2", GitRefs: []string{"refs/heads/ticket/names-1"}}
	_, err = s.Open(ctx, repo, "ticket/qits-1", "", other)
	refusal(t, err, http.StatusForbidden, "own project")
	own := requests.Caller{Roles: []string{"qits:agent"}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-1"}}
	_, err = s.Open(ctx, repo, "ticket/qits-2", "", own)
	refusal(t, err, http.StatusForbidden, "git_refs")
	if _, err = s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", own); err != nil {
		t.Fatalf("an agent's own branch: %v", err)
	}
	if len(env.Bus.Of(events.NameStateChanged)) == 0 {
		t.Fatal("no event")
	}
}

// Past the threshold the active request is frozen: the next branch opens
// the request queued behind it, and later ones join that one. A queued
// request folds nothing.
func TestTheFeatureFreezeQueues(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 2\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "fix-the-docs")) // names no work item: never counts
	a := open(t, s, branch(gh, "ticket/qits-2"))
	if a.Request.FeatureFreeze != (requests.FreezeView{Features: 2, Threshold: 2, Frozen: true, Source: requests.FromRepository}) {
		t.Fatalf("%+v", a.Request.FeatureFreeze)
	}
	merges := len(gh.Merges())
	q := open(t, s, branch(gh, "ticket/qits-3"))
	if q.Placement.Outcome != requests.Created || !q.Placement.Queued || q.Request.QualifiedID != "ci-rr-2" || q.Request.State != requests.Queued ||
		q.Request.QueuedBehindQualifiedID == nil || *q.Request.QueuedBehindQualifiedID != "ci-rr-1" ||
		!strings.Contains(q.Placement.Detail, "ci-rr-1 is frozen at 2 of 2 counted branches") {
		t.Fatalf("%+v %+v", q.Placement, q.Request)
	}
	j := open(t, s, branch(gh, "ticket/qits-4"))
	if j.Placement.Outcome != requests.Joined || !j.Placement.Queued || j.Request.ID != q.Request.ID {
		t.Fatalf("%+v", j.Placement)
	}
	if len(gh.Merges()) != merges {
		t.Fatal("a queued request folded")
	}
	active, _ := s.Get(ctx, repo, "ci-rr-1")
	if active.QueuedNextQualifiedID == nil || *active.QueuedNextQualifiedID != "ci-rr-2" {
		t.Fatalf("%+v", active)
	}
	// Naming the frozen request is the way past the freeze.
	x, err := s.Join(ctx, repo, "ci-rr-1", branch(gh, "ticket/qits-5"), "HIGH", system)
	if err != nil || x.Placement.Outcome != requests.Joined || !x.Request.Sources[len(x.Request.Sources)-1].ExplicitJoin ||
		x.Request.Priority != "HIGH" || !strings.Contains(x.Placement.Detail, "explicitly") {
		t.Fatalf("%v %+v", err, x)
	}
}

// The threshold is the repository's, else the project's wrapper's, else 3;
// 0 turns the freeze off.
func TestTheFreezeThreshold(t *testing.T) {
	_, s, gh := setup(t)
	a := open(t, s, branch(gh, "ticket/qits-1"))
	if a.Request.FeatureFreeze.Threshold != 3 || a.Request.FeatureFreeze.Source != requests.FromPlatform {
		t.Fatalf("%+v", a.Request.FeatureFreeze)
	}
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", Name: "qits-qits", Archetype: "PROJECT"})
	gh.SetFile("w", ".config/qits/project.yml", "release_requests:\n  feature_freeze: 1\n")
	q := open(t, s, branch(gh, "ticket/qits-2"))
	if !q.Placement.Queued || q.Request.FeatureFreeze.Source != requests.FromProject || q.Request.FeatureFreeze.Threshold != 1 {
		t.Fatalf("%+v %+v", q.Placement, q.Request.FeatureFreeze)
	}
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 0\n")
	j := open(t, s, branch(gh, "ticket/qits-3"))
	if j.Request.QualifiedID != "ci-rr-1" || !strings.Contains(j.Placement.Detail, "freeze is off") {
		t.Fatalf("%+v", j.Placement)
	}
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 99\n")
	if r := open(t, s, branch(gh, "ticket/qits-4")); r.Request.FeatureFreeze.Source != requests.FromProject {
		t.Fatalf("a bad value is skipped: %+v", r.Request.FeatureFreeze)
	}
}

// A branch on another open request does not join; it moves.
func TestJoinRefuses(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2")) // ci-rr-2, queued
	_, err := s.Join(ctx, repo, "ci-rr-1", "ticket/qits-2", "", system)
	refusal(t, err, http.StatusConflict, "ci-rr-2")
	_, err = s.Join(ctx, repo, "ci-rr-9", "ticket/qits-3", "", system)
	refusal(t, err, http.StatusNotFound, "ci-rr-9")
	if _, err := s.Withdraw(ctx, repo, "ci-rr-2", "", system); err != nil {
		t.Fatal(err)
	}
	_, err = s.Join(ctx, repo, "ci-rr-2", "ticket/qits-3", "", system)
	refusal(t, err, http.StatusConflict, "ci-rr-1")
}

// A source moves to the request queued behind its own, minted when there
// is none; the request it left folds again without it.
func TestMove(t *testing.T) {
	env, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	before := open(t, s, branch(gh, "ticket/qits-2")).Request
	_, err := s.Move(ctx, repo, "ci-rr-1", "ticket/qits-2", " ", system)
	refusal(t, err, http.StatusBadRequest, "reason")
	_, err = s.Move(ctx, repo, "ci-rr-1", "main", "x", system)
	refusal(t, err, http.StatusConflict, "every request")
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-9", "x", system)
	refusal(t, err, http.StatusNotFound, "ticket/qits-9")
	env.Bus.Reset()
	m, err := s.Move(ctx, repo, "ci-rr-1", "ticket/qits-2", "not ready", system)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sources(m.From), []string{"main", "ticket/qits-1"}) || m.From.State != requests.Folded || *m.From.MergedSha == *before.MergedSha {
		t.Fatalf("from: %+v", m.From)
	}
	if m.To.QualifiedID != "ci-rr-2" || m.To.State != requests.Queued || !slices.Equal(sources(m.To), []string{"main", "ticket/qits-2"}) ||
		len(m.To.SourceMoves) != 1 || m.To.SourceMoves[0].Reason != "not ready" || m.To.SourceMoves[0].FromQualifiedID != "ci-rr-1" {
		t.Fatalf("to: %+v", m.To)
	}
	moved := env.Bus.Of(events.NameSourceMoved)
	if len(moved) != 1 {
		t.Fatalf("events: %v", env.Bus.Names())
	}
	if e := moved[0].Payload.(events.SourceMoved); !e.Minted || e.ProjectSlug != "qits" || e.ToQualifiedID != "ci-rr-2" || e.MovedBy != "tester" || e.Branch != "ticket/qits-2" {
		t.Fatalf("%+v", e)
	}
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-1", "x", system)
	refusal(t, err, http.StatusConflict, "only branch")
	_, err = s.Move(ctx, repo, "ci-rr-2", "ticket/qits-2", "x", system)
	refusal(t, err, http.StatusConflict, "queued")
	agent := requests.Caller{Roles: []string{"qits:agent"}, Project: "p1", GitRefs: []string{"refs/heads/ticket/qits-1"}}
	open(t, s, branch(gh, "ticket/qits-3"))
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-3", "x", agent)
	refusal(t, err, http.StatusForbidden, "git_refs")
	desk := requests.Caller{Roles: []string{"qits:desk-admin", "qits:desk", "qits:agent"}, Project: "p2"}
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-3", "x", desk)
	refusal(t, err, http.StatusForbidden, "own project")
	desk.Project = "p1"
	m, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-3", "x", desk)
	if err != nil || m.To.QualifiedID != "ci-rr-2" || len(m.To.Sources) != 3 {
		t.Fatalf("%v %+v", err, m.To)
	}
}

// Withdrawing the active request makes the queued one active, and it folds.
func TestWithdraw(t *testing.T) {
	env, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	open(t, s, branch(gh, "ticket/qits-1"))
	open(t, s, branch(gh, "ticket/qits-2"))
	env.Bus.Reset()
	w, err := s.Withdraw(ctx, repo, "ci-rr-1", "", system)
	if err != nil || w.State != requests.Withdrawn || *w.Detail != "Withdrawn by tester" {
		t.Fatalf("%v %+v", err, w)
	}
	next, _ := s.Get(ctx, repo, "ci-rr-2")
	if next.State != requests.Folded || next.QueuedBehind != nil || next.MergedSha == nil {
		t.Fatalf("%+v", next)
	}
	var seen []string
	for _, e := range env.Bus.Of(events.NameStateChanged) {
		p := e.Payload.(events.StateChanged)
		seen = append(seen, p.ReleaseRequestQualifiedID+":"+p.PreviousState+">"+p.State)
	}
	if !slices.Equal(seen, []string{"ci-rr-1:FOLDED>WITHDRAWN", "ci-rr-2:QUEUED>PENDING", "ci-rr-2:PENDING>FOLDED"}) {
		t.Fatalf("%v", seen)
	}
	_, err = s.Withdraw(ctx, repo, "ci-rr-1", "", system)
	refusal(t, err, http.StatusConflict, "WITHDRAWN")
	n := open(t, s, branch(gh, "ticket/qits-3"))
	if n.Request.QualifiedID != "ci-rr-3" || !n.Placement.Queued {
		t.Fatalf("numbers go on: %+v", n)
	}
}

// A conflict is a state naming the source; a push of it folds again.
func TestConflictAndItsFix(t *testing.T) {
	_, s, gh := setup(t)
	gh.Conflict(repo, branch(gh, "ticket/qits-1"), true)
	r := open(t, s, "ticket/qits-1").Request
	if r.State != requests.Conflicted || r.Conflict == nil || !strings.Contains(*r.Detail, "ticket/qits-1 conflicts") || r.MergedSha != nil {
		t.Fatalf("%+v", r)
	}
	gh.Conflict(repo, "ticket/qits-1", false)
	gh.Push(repo, "ticket/qits-1")
	if err := s.BranchMoved(ctx, repo, "ticket/qits-1"); err != nil {
		t.Fatal(err)
	}
	s.FoldOwed(ctx)
	r, _ = s.Get(ctx, repo, r.ID)
	if r.State != requests.Folded || r.Conflict != nil || r.Detail != nil {
		t.Fatalf("%+v", r)
	}
}

// A source the githost does not have is a state naming it; its first push
// folds.
func TestSourceMissing(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, "ticket/qits-1").Request
	if r.State != requests.SourceMissing || !strings.Contains(*r.Detail, "ticket/qits-1 is not in the githost") {
		t.Fatalf("%+v", r)
	}
	gh.Push(repo, "ticket/qits-1")
	_ = s.BranchMoved(ctx, repo, "ticket/qits-1")
	s.FoldOwed(ctx)
	if r, _ = s.Get(ctx, repo, "ci-rr-1"); r.State != requests.Folded {
		t.Fatalf("%+v", r)
	}
}

// A githost that gives no answer leaves the fold owed; the folder folds it
// later.
func TestAnUnreachableGithostLeavesTheFoldOwed(t *testing.T) {
	_, s, gh := setup(t)
	gh.Down(true)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	if r.State != requests.Pending {
		t.Fatalf("%+v", r)
	}
	s.FoldOwed(ctx)
	if r, _ = s.Get(ctx, repo, r.ID); r.State != requests.Pending {
		t.Fatalf("%+v", r)
	}
	gh.Down(false)
	s.FoldOwed(ctx)
	if r, _ = s.Get(ctx, repo, r.ID); r.State != requests.Folded {
		t.Fatalf("%+v", r)
	}
}

func TestSetPriority(t *testing.T) {
	_, s, gh := setup(t)
	open(t, s, branch(gh, "ticket/qits-1"))
	merges := len(gh.Merges())
	v, err := s.SetPriority(ctx, repo, "ci-rr-1", "ticket/qits-1", "blocking", system)
	if err != nil || v.Priority != "BLOCKING" || v.Sources[1].Priority != "BLOCKING" || len(gh.Merges()) != merges {
		t.Fatalf("%v %+v", err, v)
	}
	_, err = s.SetPriority(ctx, repo, "ci-rr-1", "ticket/qits-9", "LOW", system)
	refusal(t, err, http.StatusNotFound, "ticket/qits-9")
	_, err = s.SetPriority(ctx, repo, "ci-rr-1", "ticket/qits-1", "", system)
	refusal(t, err, http.StatusBadRequest, "priority")
}

// Reads: by id and qualified id, by repository and project, by state.
func TestReads(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	for _, ref := range []string{r.ID, "ci-rr-1", "CI-RR-1"} {
		if v, err := s.Get(ctx, repo, ref); err != nil || v.ID != r.ID {
			t.Fatalf("%s: %v", ref, err)
		}
		if v, err := s.GetInProject(ctx, "qits", ref); err != nil || v.ID != r.ID {
			t.Fatalf("project %s: %v", ref, err)
		}
	}
	_, err := s.GetInProject(ctx, "p2", "ci-rr-1")
	refusal(t, err, http.StatusNotFound, "p2")
	_, _ = s.Withdraw(ctx, repo, "ci-rr-1", "done", system)
	open(t, s, branch(gh, "ticket/qits-2"))
	for state, want := range map[string]int{"": 1, "all": 2, "withdrawn": 1, "QUEUED": 0} {
		l, err := s.List(ctx, repo, state)
		p, err2 := s.ListProject(ctx, "p1", requests.ProjectList{State: state})
		if err != nil || err2 != nil || len(l) != want || len(p) != want {
			t.Fatalf("%q: %v %v %d %d", state, err, err2, len(l), len(p))
		}
	}
	_, err = s.List(ctx, repo, "nonsense")
	refusal(t, err, http.StatusBadRequest, "state")
	if l, _ := s.List(ctx, "unknown", ""); len(l) != 0 {
		t.Fatal(l)
	}
}

// The commits read lists what the fold brings over main, the fold commit
// first and marked, its parents named after their sources.
func TestCommits(t *testing.T) {
	_, s, gh := setup(t)
	r := open(t, s, branch(gh, "ticket/qits-1")).Request
	c, err := s.CommitsOf(ctx, repo, "ci-rr-1")
	if err != nil || len(c.Commits) != 2 || c.Commits[0].Hash != *r.MergedSha || !c.Commits[0].Fold || c.Detail != nil {
		t.Fatalf("%v %+v", err, c)
	}
	branchTip := gh.Head(repo, "ticket/qits-1")
	if c.Commits[1].Hash != branchTip || c.Commits[1].Fold || c.Commits[1].Files[0] != "ticket-qits-1.txt" || *c.Commits[1].Author != "qits test" {
		t.Fatalf("%+v", c.Commits[1])
	}
	if len(c.FoldParents) != 2 || c.FoldParents[0].Role != "SOURCE" || *c.FoldParents[0].Source != "main" ||
		*c.FoldParents[1].Ref != "refs/heads/ticket/qits-1" || len(c.Sources) != 2 || *c.Sources[1].TipSha != branchTip {
		t.Fatalf("%+v", c)
	}
	gh.Down(true)
	gh.AddRepository(testkit.Repo{ID: "r3", ProjectID: "p1", Name: "x", ShortSlug: "x"})
	if _, err := s.Open(ctx, "r3", "ticket/qits-1", "", system); err != nil {
		t.Fatal(err)
	}
	if c, err := s.CommitsOf(ctx, "r3", "x-rr-1"); err != nil || c.MergedSha != nil || len(c.Commits) != 0 || *c.Detail != "Nothing has been folded yet" {
		t.Fatalf("%v %+v", err, c)
	}
}

// Parallel asks on one repository share one active request and never a
// number.
func TestParallelOpens(t *testing.T) {
	_, s, gh := setup(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 0\n")
	var wg sync.WaitGroup
	errs := make(chan error, 10)
	for i := range 10 {
		b := branch(gh, fmt.Sprintf("ticket/qits-%d", i+1))
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Open(ctx, repo, b, "", system)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s.FoldOwed(ctx)
	l, _ := s.List(ctx, repo, "all")
	if len(l) != 1 || len(l[0].Sources) != 11 || l[0].State != requests.Folded {
		t.Fatalf("%d requests: %+v", len(l), l)
	}
}

// An archived repository refuses open, dependency-bump, join and move with
// 409 REPOSITORY_ARCHIVED naming the repository; non-archived repositories
// are unaffected, and withdrawing an existing request still works.
func TestArchivedRepositoryRefuses(t *testing.T) {
	_, s, gh := setup(t)
	s.GoModulePrefix = "qits.wohlben.eu"

	refusedArchived := func(t *testing.T, err error, repoName string) {
		t.Helper()
		var p *requests.Problem
		if !errors.As(err, &p) || p.Status != http.StatusConflict || p.Code != requests.RepositoryArchived || !strings.Contains(p.Message, repoName) {
			t.Fatalf("got %v, want 409 %s naming %q", err, requests.RepositoryArchived, repoName)
		}
	}

	changes := json.RawMessage(`[{"ecosystem":"go","manifestPath":"go.mod","name":"qits.wohlben.eu/x","from":"v0.20261204.1","to":"v0.20261204.2"}]`)

	gh.AddRepository(testkit.Repo{ID: "r-arch", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-old-service", ShortSlug: "old", Archived: true})
	gh.Push("r-arch", "ticket/qits-1")
	_, err := s.Open(ctx, "r-arch", "ticket/qits-1", "", system)
	refusedArchived(t, err, "qits-old-service")
	_, err = s.AskBump(ctx, "r-arch", "main", "", changes, system)
	refusedArchived(t, err, "qits-old-service")
	if l, _ := s.List(ctx, "r-arch", "all"); len(l) != 0 {
		t.Fatalf("archived repo opened requests: %+v", l)
	}

	// An archived repository without a name or short slug still reports
	// REPOSITORY_ARCHIVED (naming its id), not NO_SHORT_SLUG.
	gh.AddRepository(testkit.Repo{ID: "r-arch-id", ProjectID: "p1", Archived: true})
	_, err = s.Open(ctx, "r-arch-id", "ticket/qits-1", "", system)
	refusedArchived(t, err, "r-arch-id")

	// Non-archived repository opens and joins normally.
	open(t, s, branch(gh, "ticket/qits-1"))
	if _, err := s.Join(ctx, repo, "ci-rr-1", branch(gh, "ticket/qits-2"), "", system); err != nil {
		t.Fatalf("join non-archived: %v", err)
	}

	// Once archived, open, bump, join and move on the open request are refused.
	gh.SetArchived(repo, true)
	_, err = s.Open(ctx, repo, branch(gh, "ticket/qits-3"), "", system)
	refusedArchived(t, err, "qits-ci-service")
	_, err = s.AskBump(ctx, repo, "main", "", changes, system)
	refusedArchived(t, err, "qits-ci-service")
	_, err = s.Join(ctx, repo, "ci-rr-1", "ticket/qits-3", "", system)
	refusedArchived(t, err, "qits-ci-service")
	_, err = s.Move(ctx, repo, "ci-rr-1", "ticket/qits-2", "later", system)
	refusedArchived(t, err, "qits-ci-service")

	got, err := s.Get(ctx, repo, "ci-rr-1")
	if err != nil || !slices.Equal(sources(got), []string{"main", "ticket/qits-1", "ticket/qits-2"}) {
		t.Fatalf("sources changed after archived refusal: %v %+v", err, got)
	}
	if l, _ := s.List(ctx, repo, "all"); len(l) != 1 {
		t.Fatalf("move minted request on archived repo: %+v", l)
	}

	// Withdrawing an existing open request on an archived repo is still allowed.
	if w, err := s.Withdraw(ctx, repo, "ci-rr-1", "repo archived", system); err != nil || w.State != requests.Withdrawn {
		t.Fatalf("withdraw on archived repo: %v %+v", err, w)
	}

	// Unarchiving restores normal open and join behavior.
	gh.SetArchived(repo, false)
	a, err := s.Open(ctx, repo, "ticket/qits-3", "", system)
	if err != nil || a.Placement.Outcome != requests.Created {
		t.Fatalf("open after unarchive: %v %+v", err, a)
	}
	if j, err := s.Join(ctx, repo, a.Request.ID, branch(gh, "ticket/qits-4"), "", system); err != nil || j.Placement.Outcome != requests.Joined {
		t.Fatalf("join after unarchive: %v %+v", err, j)
	}
}

// A bump asked for names modules of the platform's prefix, not of a domain
// (qits-4823).
func TestAskBumpTakesTheModulePrefix(t *testing.T) {
	_, s, gh := setup(t)
	s.GoModulePrefix = "qits.sources.example"
	branch(gh, "main")
	ask := func(module string) error {
		_, err := s.AskBump(ctx, repo, "main", "", json.RawMessage(`[{"ecosystem":"go","manifestPath":"go.mod","name":"`+module+`","from":"v0.20261204.1","to":"v0.20261204.2"}]`), system)
		return err
	}
	if err := ask("qits.wohlben.eu/x"); err == nil || !strings.Contains(err.Error(), "own Go modules (qits.sources.example/...)") {
		t.Fatalf("a module of another prefix: %v", err)
	}
	if err := ask("qits.sources.example/x"); err != nil {
		t.Fatal(err)
	}
}
