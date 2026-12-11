package shadow_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/config"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/shadow"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const repo = "r1"

var (
	ctx = context.Background()
	// t0 is when the Java requests open: this hour, so the Java verdicts the
	// comparison tests set hours after it come after this service's, which
	// the database stamps now. A fixed date made them pass only before it.
	t0 = time.Now().UTC().Truncate(time.Hour)
)

// setup runs the service with one repository, ci, and the shadow listener
// on its requests.
func setup(t *testing.T) (*testkit.Env, *shadow.Service) {
	t.Helper()
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: repo, ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci", Archetype: "SERVICE"})
	return env, &shadow.Service{DB: env.Deps.DB, Requests: env.Deps.Requests, Log: env.Deps.Log}
}

// hear hands the listener one frame, as the bus does.
func hear(t *testing.T, s *shadow.Service, name string, payload any) error {
	t.Helper()
	return hearFrom(t, s, name, "qits-projects-service", payload)
}

func hearFrom(t *testing.T, s *shadow.Service, name, publisher string, payload any) error {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return s.Listener().Handle(ctx, nil, eventstream.Frame{ID: "e1", Name: name, Payload: string(raw), Publisher: publisher, OccurredAt: t0})
}

// must hears a frame the listener must take.
func must(t *testing.T, s *shadow.Service, name string, payload any) {
	t.Helper()
	if err := hear(t, s, name, payload); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// state is a Java ReleaseRequestStateChanged.
func state(id, st string, at time.Time, branches ...string) map[string]any {
	return map[string]any{
		"releaseRequestId": id, "releaseRequestQualifiedId": "qits-ci-service-rr-" + id, "projectId": "qits",
		"repoId": repo, "repoName": "qits-ci-service", "backingBranch": "release/x", "state": st,
		"changedAt": events.Instant(at), "branches": branches,
	}
}

// fold is a Java ReleaseRequestChanged.
func fold(id, sha string, at time.Time) map[string]any {
	return map[string]any{
		"releaseRequestId": id, "releaseRequestQualifiedId": "qits-ci-service-rr-" + id, "projectId": "qits",
		"repoId": repo, "mergedSha": sha, "changedAt": events.Instant(at), "priority": "MEDIUM", "preRun": "DONE",
	}
}

// qa is qits-ci's verdict on a Java request's fold.
func qa(id, sha string, at time.Time) map[string]any {
	return map[string]any{
		"runId": "run-1", "repoId": repo, "projectId": "p1", "branch": "release/x", "commitSha": sha,
		"phase": "RELEASE_REQUEST", "releaseRequestId": id, "finishedAt": events.Instant(at),
	}
}

func pairs(t *testing.T, s *shadow.Service, repoID string) []shadow.Pair {
	t.Helper()
	p, err := s.Pairs(ctx, repoID, shadow.MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func pair(t *testing.T, s *shadow.Service, javaID string) shadow.Pair {
	t.Helper()
	for _, p := range pairs(t, s, "") {
		if *p.Java.ID == javaID {
			return p
		}
	}
	t.Fatalf("no pair for %s", javaID)
	return shadow.Pair{}
}

func sources(v requests.View) []string {
	var out []string
	for _, s := range v.Sources {
		out = append(out, s.Name)
	}
	return out
}

func text(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// No listener of this service names a shadow. event or every event, and
// none hears a name this service publishes under the shadow prefix; the
// shadow listener hears only the Java and qits-ci names.
func TestNoListenerHearsAShadowEvent(t *testing.T) {
	rs := &requests.Service{}
	own := []eventstream.Listener{rs.Listener(), (&shadow.Service{}).Listener(), rs.DeploymentsListener(), rs.UnattendedListener(), rs.ReadsGCListener()}
	for _, l := range own {
		for _, name := range l.Names {
			if strings.HasPrefix(name, config.ShadowPrefix) || name == "*" {
				t.Errorf("%s hears %q", l.ConsumerID, name)
			}
			for _, published := range events.Names {
				if name == config.ShadowPrefix+published {
					t.Errorf("%s hears this service's own %q", l.ConsumerID, name)
				}
			}
		}
		if l.ReplayFromEpoch {
			t.Errorf("%s replays the log", l.ConsumerID)
		}
	}
	l := own[1]
	if l.ConsumerID != "release-shadow" || !slices.Equal(l.Names, []string{"ReleaseRequestStateChanged", "ReleaseRequestChanged", "BuildSuccessful", "BuildFailed"}) {
		t.Fatalf("%+v", l)
	}
}

// A Java request is mirrored: its branches open and join a request of this
// service, both verdicts are kept, and the Java request's end withdraws it.
func TestAJavaRequestIsMirrored(t *testing.T) {
	env, s := setup(t)
	env.Githost.Push(repo, "ticket/qits-1")
	env.Githost.Push(repo, "ticket/qits-2")

	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1"))
	p := pair(t, s, "j1")
	if p.Release.QualifiedID == nil || *p.Release.QualifiedID != "ci-rr-1" || p.Detail != nil || *p.Java.State != "PENDING" ||
		p.OpenedAt != events.Instant(t0) || p.ProjectID != "qits" || text(p.RepoName) != "qits-ci-service" {
		t.Fatalf("%+v", p)
	}
	v, _ := env.Deps.Requests.Get(ctx, repo, "ci-rr-1")
	if !slices.Equal(sources(v), []string{"main", "ticket/qits-1"}) || !slices.Contains(v.Participants, shadow.Principal) {
		t.Fatalf("%+v", v)
	}
	// A later event names a new branch: it joins. The same event again adds
	// nothing.
	for range 2 {
		must(t, s, shadow.NameStateChanged, state("j1", "READY", t0.Add(time.Minute), "main", "ticket/qits-1", "ticket/qits-2"))
	}
	v, _ = env.Deps.Requests.Get(ctx, repo, "ci-rr-1")
	if !slices.Equal(sources(v), []string{"main", "ticket/qits-1", "ticket/qits-2"}) {
		t.Fatalf("%v", sources(v))
	}

	// Java folds and qits-ci decides; the run of another phase and an
	// ordinary run do not count.
	must(t, s, shadow.NameChanged, fold("j1", "j-sha-1", t0.Add(2*time.Minute)))
	must(t, s, shadow.NameChanged, fold("j1", "j-sha-1", t0.Add(3*time.Minute)))
	other := qa("j1", "j-sha-1", t0.Add(9*time.Minute))
	other["phase"] = "RELEASE"
	must(t, s, shadow.NameBuildFailed, other)
	delete(other, "phase")
	must(t, s, shadow.NameBuildFailed, other)
	must(t, s, shadow.NameBuildSuccessful, qa("j1", "j-sha-1", t0.Add(4*time.Minute)))
	p = pair(t, s, "j1")
	if text(p.Java.FoldSha) != "j-sha-1" || text(p.Java.Verdict) != "GREEN" || *p.Java.SecondsToVerdict != 120 ||
		text(p.Java.VerdictAt) != events.Instant(t0.Add(4*time.Minute)) || p.Same != nil {
		t.Fatalf("%+v", p.Java)
	}

	// This service's verdict is read from its own fold.
	v, _ = env.Deps.Requests.Get(ctx, repo, "ci-rr-1")
	q := store.New(env.Deps.DB)
	landed, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: v.ID, Sha: v.MergedSha})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: "RUNNING", CreatedAt: landed.FinishedAt}); err != nil {
		t.Fatal(err)
	}
	p = pair(t, s, "j1")
	if p.Release.Verdict != nil || text(p.Release.BuildState) != "RUNNING" || text(p.Release.FoldSha) != *v.MergedSha || p.Same != nil {
		t.Fatalf("%+v", p.Release)
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: "GREEN", CreatedAt: landed.FinishedAt.Add(30 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	p = pair(t, s, "j1")
	if text(p.Release.Verdict) != "GREEN" || *p.Release.SecondsToVerdict != 30 || p.Same == nil || !*p.Same {
		t.Fatalf("%+v %v", p.Release, p.Same)
	}

	// The Java request is released: the mirror already has its verdict, so
	// it closes at once, with both in its detail.
	released := state("j1", "RELEASED", t0.Add(5*time.Minute), "main", "ticket/qits-1", "ticket/qits-2")
	released["version"] = "2026.1208.1"
	must(t, s, shadow.NameStateChanged, released)
	v, _ = env.Deps.Requests.Get(ctx, repo, "ci-rr-1")
	if v.State != requests.Withdrawn || text(v.Detail) != "shadow: Java released 2026.1208.1; mirror verdict GREEN" {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	must(t, s, shadow.NameStateChanged, state("j1", "FINALIZED", t0.Add(6*time.Minute)))
	if p = pair(t, s, "j1"); text(p.Java.State) != "FINALIZED" || text(p.Release.State) != requests.Withdrawn {
		t.Fatalf("%+v", p)
	}
	// A branch named after the end joins nothing.
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0.Add(7*time.Minute), "main", "ticket/qits-3"))
	if v, _ = env.Deps.Requests.Get(ctx, repo, "ci-rr-1"); len(v.Sources) != 3 {
		t.Fatalf("%v", sources(v))
	}
}

// Java's verdict is on its newest fold: a new fold clears it, and a run of
// an older fold does not count. A verdict whose fold was not heard is timed
// from the request's opening.
func TestJavaVerdictFollowsTheNewestFold(t *testing.T) {
	env, s := setup(t)
	env.Githost.Push(repo, "ticket/qits-1")
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1"))
	// A run before any fold was heard: its commit is the fold.
	must(t, s, shadow.NameBuildFailed, qa("j1", "a", t0.Add(time.Minute)))
	p := pair(t, s, "j1")
	if text(p.Java.FoldSha) != "a" || text(p.Java.Verdict) != "RED" || *p.Java.SecondsToVerdict != 60 {
		t.Fatalf("%+v", p.Java)
	}
	must(t, s, shadow.NameChanged, fold("j1", "b", t0.Add(2*time.Minute)))
	if p = pair(t, s, "j1"); p.Java.Verdict != nil || text(p.Java.FoldSha) != "b" {
		t.Fatalf("%+v", p.Java)
	}
	must(t, s, shadow.NameBuildSuccessful, qa("j1", "a", t0.Add(3*time.Minute)))
	if p = pair(t, s, "j1"); p.Java.Verdict != nil {
		t.Fatalf("an older fold's run counted: %+v", p.Java)
	}
	// Without finishedAt, the frame's time.
	run := qa("j1", "b", time.Time{})
	delete(run, "finishedAt")
	must(t, s, shadow.NameBuildSuccessful, run)
	if p = pair(t, s, "j1"); text(p.Java.VerdictAt) != events.Instant(t0) || *p.Java.SecondsToVerdict != -120 {
		t.Fatalf("%+v", p.Java)
	}
}

// A fold heard before the request's state makes the pair; the state then
// mirrors it.
func TestAFoldFirst(t *testing.T) {
	env, s := setup(t)
	env.Githost.Push(repo, "ticket/qits-1")
	must(t, s, shadow.NameChanged, fold("j1", "a", t0))
	if p := pair(t, s, "j1"); p.Release.ID != nil || text(p.Java.FoldSha) != "a" {
		t.Fatalf("%+v", p)
	}
	must(t, s, shadow.NameStateChanged, state("j1", "CONFLICTED", t0.Add(time.Minute), "main", "ticket/qits-1"))
	if p := pair(t, s, "j1"); text(p.Release.QualifiedID) != "ci-rr-1" || p.OpenedAt != events.Instant(t0) {
		t.Fatalf("%+v", p)
	}
}

// main alone opens a request with main as its only source.
func TestMainAlone(t *testing.T) {
	env, s := setup(t)
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", " ", "main"))
	p := pair(t, s, "j1")
	v, err := env.Deps.Requests.Get(ctx, repo, text(p.Release.ID))
	if err != nil || !slices.Equal(sources(v), []string{"main"}) {
		t.Fatalf("%v %+v", err, v)
	}
	// No branch at all changes nothing.
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0))
}

// A refusal of this service is kept on the pair and not offered again; a
// githost out of reach is, until it answers.
func TestRefusals(t *testing.T) {
	env, s := setup(t)
	gh := env.Githost
	gh.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "no-slug"})
	gh.Push("r2", "ticket/qits-1")
	slugless := state("j1", "PENDING", t0, "main", "ticket/qits-1")
	slugless["repoId"] = "r2"
	must(t, s, shadow.NameStateChanged, slugless)
	if p := pair(t, s, "j1"); p.Release.ID != nil || !strings.Contains(text(p.Detail), "409") || !strings.Contains(text(p.Detail), "short slug") {
		t.Fatalf("%+v", p)
	}
	unknown := state("j2", "PENDING", t0, "ticket/qits-1")
	unknown["repoId"] = "gone"
	must(t, s, shadow.NameStateChanged, unknown)
	if p := pair(t, s, "j2"); !strings.Contains(text(p.Detail), "404") {
		t.Fatalf("%+v", p)
	}

	// A branch on another request of this service: frozen at one, the
	// Java request's first branch opens a queued request, and the branch
	// already on the active one is refused there.
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 1\n")
	gh.Push(repo, "ticket/qits-1")
	gh.Push(repo, "ticket/qits-2")
	if _, err := env.Deps.Requests.Open(ctx, repo, "ticket/qits-1", "", requests.SystemCaller("tester")); err != nil {
		t.Fatal(err)
	}
	must(t, s, shadow.NameStateChanged, state("j3", "PENDING", t0, "main", "ticket/qits-2", "ticket/qits-1"))
	p := pair(t, s, "j3")
	if text(p.Release.QualifiedID) != "ci-rr-2" || !strings.Contains(text(p.Detail), "join ticket/qits-1: 409") {
		t.Fatalf("%+v", p)
	}
	// A later event without a new refusal keeps the detail.
	must(t, s, shadow.NameStateChanged, state("j3", "READY", t0, "main", "ticket/qits-2"))
	if p = pair(t, s, "j3"); !strings.Contains(text(p.Detail), "join ticket/qits-1") {
		t.Fatalf("%+v", p)
	}

	// The githost out of reach: the event is offered again.
	gh.Push(repo, "ticket/qits-4")
	gh.SetFile(repo, ".config/qits/release-requests.yml", "feature_freeze: 0\n")
	unreachable := &shadow.Service{DB: env.Deps.DB, Requests: &requests.Service{
		DB: env.Deps.DB, Githost: githost.New("http://127.0.0.1:9", testkit.Tokens("x")), Log: env.Deps.Log,
	}}
	err := hear(t, unreachable, shadow.NameStateChanged, state("j4", "PENDING", t0, "main", "ticket/qits-4"))
	if !errors.Is(err, requests.ErrGithost) {
		t.Fatalf("githost down: %v", err)
	}
	must(t, s, shadow.NameStateChanged, state("j4", "PENDING", t0, "main", "ticket/qits-4"))
	if p = pair(t, s, "j4"); p.Release.ID == nil || p.Detail != nil {
		t.Fatalf("%+v", p)
	}
}

// A mirror that cannot be read any more is a refusal; an end of a Java
// request never mirrored, and every frame that names too little, is
// skipped; so is a frame of this service's own, and one that does not
// decode.
func TestSkips(t *testing.T) {
	env, s := setup(t)
	env.Githost.Push(repo, "ticket/qits-1")
	must(t, s, shadow.NameStateChanged, state("j0", "WITHDRAWN", t0, "main"))
	if got := pairs(t, s, ""); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	if err := hearFrom(t, s, shadow.NameStateChanged, shadow.Self, state("j1", "PENDING", t0, "ticket/qits-1")); err != nil {
		t.Fatal(err)
	}
	for _, name := range shadow.Names {
		if err := s.Listener().Handle(ctx, nil, eventstream.Frame{Name: name, Payload: "[1"}); err != nil {
			t.Fatal(err)
		}
		must(t, s, name, map[string]any{"repoId": repo})
	}
	must(t, s, "SomethingElse", map[string]any{})
	must(t, s, shadow.NameBuildSuccessful, qa("unknown", "a", t0))
	if got := pairs(t, s, ""); len(got) != 0 {
		t.Fatalf("%+v", got)
	}

	// A mirror id that names no request of the repository.
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1"))
	if _, err := env.Deps.DB.Exec(ctx, "update shadow_pair set release_request_id = 'nope' where java_request_id = 'j1'"); err != nil {
		t.Fatal(err)
	}
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1"))
	if p := pair(t, s, "j1"); !strings.Contains(text(p.Detail), "404") {
		t.Fatalf("%+v", p)
	}
	if err := s.Listener().Handle(ctx, nil, eventstream.Frame{Name: shadow.NameStateChanged, Payload: mustJSON(t, state("j1", "OBSOLETE", time.Time{}))}); err != nil {
		t.Fatal(err)
	}
	if p := pair(t, s, "j1"); !strings.Contains(text(p.Detail), "404") || text(p.Java.State) != "OBSOLETE" {
		t.Fatalf("%+v", p)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// flaky stands in for the requests where they fail in ways the real
// service seldom does.
type flaky struct {
	*requests.Service
	join, withdraw, get error
}

func (f flaky) Join(ctx context.Context, repoID, ref, branch, priority string, c requests.Caller) (requests.Asked, error) {
	if f.join != nil {
		return requests.Asked{}, f.join
	}
	return f.Service.Join(ctx, repoID, ref, branch, priority, c)
}

func (f flaky) Withdraw(ctx context.Context, repoID, ref, reason string, c requests.Caller) (requests.View, error) {
	if f.withdraw != nil {
		return requests.View{}, f.withdraw
	}
	return f.Service.Withdraw(ctx, repoID, ref, reason, c)
}

func (f flaky) Get(ctx context.Context, repoID, ref string) (requests.View, error) {
	if f.get != nil {
		return requests.View{}, f.get
	}
	return f.Service.Get(ctx, repoID, ref)
}

// A join or a read that fails is offered again, keeping what was
// mirrored; a withdrawal refused is kept as the detail.
func TestFailuresAreOfferedAgain(t *testing.T) {
	env, s := setup(t)
	env.Githost.Push(repo, "ticket/qits-1")
	env.Githost.Push(repo, "ticket/qits-2")
	down := errors.New("database down")
	s.Requests = flaky{Service: env.Deps.Requests, join: down}
	if err := hear(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1", "ticket/qits-2")); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	if p := pair(t, s, "j1"); text(p.Release.QualifiedID) != "ci-rr-1" {
		t.Fatalf("the opened request was not kept: %+v", p)
	}
	s.Requests = flaky{Service: env.Deps.Requests, get: down}
	if err := hear(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "main", "ticket/qits-1", "ticket/qits-2")); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	if err := hear(t, s, shadow.NameStateChanged, state("j1", "FAILED", t0)); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	s.Requests = flaky{Service: env.Deps.Requests, withdraw: &requests.Problem{Status: http.StatusConflict, Message: "no"}}
	must(t, s, shadow.NameStateChanged, state("j1", "FAILED", t0))
	if p := pair(t, s, "j1"); text(p.Detail) != "withdraw: 409 no" {
		t.Fatalf("%+v", p)
	}
	s.Requests = flaky{Service: env.Deps.Requests, withdraw: down}
	if err := hear(t, s, shadow.NameStateChanged, state("j1", "FAILED", t0)); !errors.Is(err, down) {
		t.Fatalf("%v", err)
	}
	// A request that ended without a mirror ends nothing.
	must(t, s, shadow.NameChanged, fold("j9", "a", t0))
	must(t, s, shadow.NameStateChanged, state("j9", "FAILED", t0))
}

// A detail is cut to what the column holds.
func TestALongDetailIsCut(t *testing.T) {
	env, s := setup(t)
	long := &requests.Problem{Status: http.StatusConflict, Message: strings.Repeat("ü", 1300)}
	s.Requests = flaky{Service: env.Deps.Requests, join: long}
	env.Githost.Push(repo, "ticket/qits-1")
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "ticket/qits-1", "ticket/qits-2", "ticket/qits-3"))
	if d := text(pair(t, s, "j1").Detail); len(d) > 4000 || len(d) < 3990 || !utf8.ValidString(d) {
		t.Fatalf("%d", len(d))
	}
	// Logged through the default logger without one.
	s.Log = nil
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "ticket/qits-1", "ticket/qits-3"))
	if err := s.Listener().Handle(ctx, nil, eventstream.Frame{Name: shadow.NameChanged, Payload: "[1"}); err != nil {
		t.Fatal(err)
	}
}

// The pairs read newest first, of one repository and up to a limit; the
// summary sums the pairs with both verdicts.
func TestTheComparison(t *testing.T) {
	env, s := setup(t)
	q := store.New(env.Deps.DB)
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", Name: "qits-two", ShortSlug: "two"})
	for _, r := range []string{repo, "r2"} {
		env.Githost.Push(r, "ticket/qits-1")
	}
	// j1 in r1 and j2 in r2; j3 has no mirror.
	must(t, s, shadow.NameStateChanged, state("j1", "PENDING", t0, "ticket/qits-1"))
	second := state("j2", "PENDING", t0.Add(time.Hour), "ticket/qits-1")
	second["repoId"] = "r2"
	must(t, s, shadow.NameStateChanged, second)
	must(t, s, shadow.NameChanged, fold("j3", "c", t0.Add(2*time.Hour)))

	got := pairs(t, s, "")
	if len(got) != 3 || *got[0].Java.ID != "j3" || *got[2].Java.ID != "j1" || got[0].Release.ID != nil {
		t.Fatalf("%+v", got)
	}
	if got = pairs(t, s, "r2"); len(got) != 1 || *got[0].Java.ID != "j2" {
		t.Fatalf("%+v", got)
	}
	if got, _ = s.Pairs(ctx, "", 1); len(got) != 1 {
		t.Fatalf("%d", len(got))
	}
	sum, err := s.Summarize(ctx)
	if err != nil || sum.Pairs != 3 || sum.BothVerdicts != 0 || sum.Java.MedianSecondsToVerdict != nil {
		t.Fatalf("%v %+v", err, sum)
	}

	// Both verdicts on j1 (same, this service first) and j2 (different).
	verdict := func(javaID, repoID, java string, javaAfter time.Duration, ours string, oursAfter time.Duration) {
		t.Helper()
		run := qa(javaID, "f-"+javaID, t0.Add(javaAfter))
		must(t, s, shadow.NameChanged, fold(javaID, "f-"+javaID, t0))
		if java == shadow.Red {
			must(t, s, shadow.NameBuildFailed, run)
		} else {
			must(t, s, shadow.NameBuildSuccessful, run)
		}
		p := pair(t, s, javaID)
		v, _ := env.Deps.Requests.Get(ctx, repoID, *p.Release.ID)
		landed, _ := q.LandedFold(ctx, store.LandedFoldParams{RequestID: v.ID, Sha: v.MergedSha})
		if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: ours, CreatedAt: landed.FinishedAt.Add(oursAfter)}); err != nil {
			t.Fatal(err)
		}
	}
	verdict("j1", repo, shadow.Green, 10*time.Hour, shadow.Green, 10*time.Second)
	verdict("j2", "r2", shadow.Red, 20*time.Hour, shadow.Green, 30*time.Second)
	if p := pair(t, s, "j2"); p.Same == nil || *p.Same {
		t.Fatalf("%+v", p)
	}
	sum, err = s.Summarize(ctx)
	if err != nil || sum.Pairs != 3 || sum.BothVerdicts != 2 || sum.SameVerdict != 1 || sum.DifferentVerdict != 1 || sum.ReleaseFirst != 2 ||
		*sum.Java.MedianSecondsToVerdict != 15*3600 || *sum.Java.MeanSecondsToVerdict != 15*3600 ||
		*sum.Release.MedianSecondsToVerdict != 20 || *sum.Release.MeanSecondsToVerdict != 20 {
		t.Fatalf("%v %+v", err, sum)
	}
}

// The median of an odd count is its middle.
func TestMedianOfThree(t *testing.T) {
	env, s := setup(t)
	q := store.New(env.Deps.DB)
	for i, id := range []string{"a", "b", "c"} {
		r := "repo-" + id
		env.Githost.AddRepository(testkit.Repo{ID: r, ProjectID: "p1", Name: r, ShortSlug: id})
		env.Githost.Push(r, "ticket/qits-1")
		st := state(id, "PENDING", t0, "ticket/qits-1")
		st["repoId"] = r
		must(t, s, shadow.NameStateChanged, st)
		f := fold(id, "f", t0)
		f["repoId"] = r
		must(t, s, shadow.NameChanged, f)
		must(t, s, shadow.NameBuildSuccessful, qa(id, "f", t0.Add(time.Duration(i+1)*time.Minute)))
		p := pair(t, s, id)
		v, _ := env.Deps.Requests.Get(ctx, r, *p.Release.ID)
		if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: "RED", CreatedAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := s.Summarize(ctx)
	if err != nil || sum.BothVerdicts != 3 || sum.DifferentVerdict != 3 || sum.ReleaseFirst != 0 || *sum.Java.MedianSecondsToVerdict != 120 {
		t.Fatalf("%v %+v", err, sum)
	}
}

// held opens a mirror of Java request id and ends the Java request in end.
func held(t *testing.T, env *testkit.Env, s *shadow.Service, id, end string, at time.Time) requests.View {
	t.Helper()
	env.Githost.Push(repo, "ticket/qits-"+id)
	must(t, s, shadow.NameStateChanged, state(id, "PENDING", at, "ticket/qits-"+id))
	p := pair(t, s, id)
	ended := state(id, end, at.Add(time.Minute))
	ended["version"] = "2026.1208.9"
	must(t, s, shadow.NameStateChanged, ended)
	v, err := env.Deps.Requests.Get(ctx, repo, *p.Release.ID)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// verdictOn stores this service's build verdict on v's fold.
func verdictOn(t *testing.T, env *testkit.Env, v requests.View, state string, after time.Duration) {
	t.Helper()
	q := store.New(env.Deps.DB)
	landed, err := q.LandedFold(ctx, store.LandedFoldParams{RequestID: v.ID, Sha: v.MergedSha})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpsertVerdict(ctx, store.UpsertVerdictParams{RequestID: v.ID, Sha: *v.MergedSha, State: state, CreatedAt: landed.FinishedAt.Add(after)}); err != nil {
		t.Fatal(err)
	}
}

func settle(t *testing.T, s *shadow.Service) {
	t.Helper()
	if err := s.Settle(ctx); err != nil {
		t.Fatal(err)
	}
}

// A Java request that was released holds its mirror open until the mirror's
// own build verdict on the same fold; then it is withdrawn with both in its
// detail, and goes no further: no release, no approval. A restart in
// between keeps the hold. The comparison still pairs both verdicts.
func TestAReleasedJavaRequestHoldsItsMirrorToItsVerdict(t *testing.T) {
	for _, verdict := range []string{shadow.Green, shadow.Red} {
		t.Run(verdict, func(t *testing.T) {
			env, s := setup(t)
			v := held(t, env, s, "j1", "RELEASED", t0)
			if !slices.Contains(requests.OpenStates, v.State) {
				t.Fatalf("released Java withdrew the mirror at once: %s %s", v.State, text(v.Detail))
			}
			must(t, s, shadow.NameStateChanged, state("j1", "FINALIZED", t0.Add(2*time.Minute)))
			verdictOn(t, env, v, "RUNNING", 0)
			settle(t, s)
			if v, _ = env.Deps.Requests.Get(ctx, repo, v.ID); !slices.Contains(requests.OpenStates, v.State) {
				t.Fatalf("withdrawn while building: %s", v.State)
			}
			verdictOn(t, env, v, verdict, 40*time.Second)
			s = &shadow.Service{DB: env.Deps.DB, Requests: env.Deps.Requests, Log: env.Deps.Log}
			settle(t, s)
			v, _ = env.Deps.Requests.Get(ctx, repo, v.ID)
			if v.State != requests.Withdrawn || text(v.Detail) != "shadow: Java released 2026.1208.9; mirror verdict "+verdict {
				t.Fatalf("%s %s", v.State, text(v.Detail))
			}
			var releases int
			if err := env.Deps.DB.QueryRow(ctx, "select count(*) from release_release where request_id = $1", v.ID).Scan(&releases); err != nil || releases != 0 {
				t.Fatalf("the mirror went past its verdict: %d %v", releases, err)
			}
			p := pair(t, s, "j1")
			if text(p.Release.Verdict) != verdict || p.Release.SecondsToVerdict == nil || *p.Release.SecondsToVerdict != 40 || text(p.Java.State) != "FINALIZED" {
				t.Fatalf("%+v %+v", p.Java, p.Release)
			}
			// Settled once: another pass changes nothing.
			settle(t, s)
		})
	}
}

// A mirror that reaches no verdict is withdrawn after the hold, counted
// from the stored end, across a restart.
func TestAHeldMirrorIsWithdrawnAfterTheHold(t *testing.T) {
	env, s := setup(t)
	clock := time.Now().UTC()
	s.Now = func() time.Time { return clock }
	v := held(t, env, s, "j1", "RELEASED", t0)
	clock = clock.Add(2*time.Hour - time.Minute)
	s = &shadow.Service{DB: env.Deps.DB, Requests: env.Deps.Requests, Log: env.Deps.Log, Now: func() time.Time { return clock }}
	settle(t, s)
	if v, _ = env.Deps.Requests.Get(ctx, repo, v.ID); !slices.Contains(requests.OpenStates, v.State) {
		t.Fatalf("withdrawn within the hold: %s", v.State)
	}
	clock = clock.Add(2 * time.Minute)
	settle(t, s)
	v, _ = env.Deps.Requests.Get(ctx, repo, v.ID)
	if v.State != requests.Withdrawn || text(v.Detail) != "shadow: Java released 2026.1208.9; the mirror reached no verdict within 2h0m0s" {
		t.Fatalf("%s %s", v.State, text(v.Detail))
	}
	// A shorter hold from the setting.
	env2, s2 := setup(t)
	s2.Hold = time.Minute
	s2.Now = func() time.Time { return clock }
	w := held(t, env2, s2, "j2", "RELEASED", t0)
	clock = clock.Add(2 * time.Minute)
	settle(t, s2)
	if w, _ = env2.Deps.Requests.Get(ctx, repo, w.ID); w.State != requests.Withdrawn || !strings.Contains(text(w.Detail), "within 1m0s") {
		t.Fatalf("%s %s", w.State, text(w.Detail))
	}
}

// A Java request that ends any other way has nothing to compare: its
// mirror is withdrawn at once.
func TestAnotherEndWithdrawsTheMirrorAtOnce(t *testing.T) {
	for _, end := range []string{"WITHDRAWN", "OBSOLETE", "FAILED"} {
		t.Run(end, func(t *testing.T) {
			env, s := setup(t)
			v := held(t, env, s, "j1", end, t0)
			if v.State != requests.Withdrawn || text(v.Detail) != "Withdrawn: the Java request qits-ci-service-rr-j1 ended "+end {
				t.Fatalf("%s %s", v.State, text(v.Detail))
			}
		})
	}
}

// A held mirror that entered SOURCE_MISSING (Java deleted its branch on
// finalization) or BLOCKED is withdrawn at once by Settle, and a newer Java
// request on the same repository withdraws any held mirror before opening so
// it never joins onto an old ended Java request's mirror.
func TestHeldMirrorSourceMissingAndSupersededByNewerJavaRequest(t *testing.T) {
	env, s := setup(t)
	v := held(t, env, s, "j1", "FINALIZED", t0)
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set state = $1 where id = $2`, requests.SourceMissing, v.ID); err != nil {
		t.Fatal(err)
	}
	settle(t, s)
	if got, _ := env.Deps.Requests.Get(ctx, repo, v.ID); got.State != requests.Withdrawn || !strings.Contains(text(got.Detail), "SOURCE_MISSING") {
		t.Fatalf("SOURCE_MISSING held mirror not withdrawn: %s %s", got.State, text(got.Detail))
	}

	env2, s2 := setup(t)
	v2 := held(t, env2, s2, "j2", "FINALIZED", t0)
	// A newer Java request opens on the same repository while j2's mirror is still held.
	env2.Githost.Push(repo, "ticket/qits-j3")
	must(t, s2, shadow.NameStateChanged, state("j3", "PENDING", t0.Add(2*time.Minute), "ticket/qits-j3"))
	if old, _ := env2.Deps.Requests.Get(ctx, repo, v2.ID); old.State != requests.Withdrawn || !strings.Contains(text(old.Detail), "superseded by a newer Java request") {
		t.Fatalf("old held mirror was not withdrawn before newer Java request: %s %s", old.State, text(old.Detail))
	}
	p3 := pair(t, s2, "j3")
	if p3.Release.ID == nil || *p3.Release.ID == v2.ID {
		t.Fatalf("newer Java request reused old mirror: %+v", p3.Release)
	}
}

// Java's finalization merges the tag into main and deletes the source branch
// while the shadow mirror is held to finish building its fold. Neither
// BranchDeleted nor a push to main may withdraw or refold the held mirror.
func TestHeldMirrorSurvivesJavaFinalizationBranchEvents(t *testing.T) {
	env, s := setup(t)
	env.Deps.Requests.ShadowRun = true
	v := held(t, env, s, "j1", "FINALIZED", t0)
	foldSha := *v.MergedSha
	// Java deletes the source branch and pushes to main on finalization.
	if err := env.Deps.Requests.BranchDeleted(ctx, repo, "ticket/qits-j1"); err != nil {
		t.Fatal(err)
	}
	env.Githost.Push(repo, "main")
	if err := env.Deps.Requests.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Deps.Requests.Fold(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	got, err := env.Deps.Requests.Get(ctx, repo, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != requests.Folded || got.MergedSha == nil || *got.MergedSha != foldSha {
		t.Fatalf("held mirror disturbed by Java finalization branch events: state=%s sha=%v (want %s)", got.State, got.MergedSha, foldSha)
	}

	// Same race when Java merges main and deletes the source branch BEFORE
	// shadow hears RELEASED/FINALIZED: Fold hits MissingSource on the githost
	// and must keep the landed fold rather than turning SOURCE_MISSING.
	env2, s2 := setup(t)
	env2.Deps.Requests.ShadowRun = true
	env2.Githost.Push(repo, "ticket/qits-j2")
	must(t, s2, shadow.NameStateChanged, state("j2", "PENDING", t0, "ticket/qits-j2"))
	p2 := pair(t, s2, "j2")
	v2, err := env2.Deps.Requests.Get(ctx, repo, *p2.Release.ID)
	if err != nil || v2.MergedSha == nil {
		t.Fatalf("open shadow mirror: %+v %v", v2, err)
	}
	fold2 := *v2.MergedSha
	env2.Githost.Delete(repo, "ticket/qits-j2")
	env2.Githost.Push(repo, "main")
	if err := env2.Deps.Requests.BranchMoved(ctx, repo, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := env2.Deps.Requests.Fold(ctx, v2.ID); err != nil {
		t.Fatal(err)
	}
	got2, err := env2.Deps.Requests.Get(ctx, repo, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got2.State != requests.Folded || got2.MergedSha == nil || *got2.MergedSha != fold2 {
		t.Fatalf("shadow mirror turned %s (sha=%v) before RELEASED event, want FOLDED %s", got2.State, got2.MergedSha, fold2)
	}
	// If sourcesChanged already moved the shadow mirror to PENDING before Fold
	// sees MissingSource (e.g. a late Join racing Java's branch deletion), Fold
	// must restore FOLDED so worktrees keep running to a verdict.
	if _, err := env2.Deps.DB.Exec(ctx, "update release_request set state = 'PENDING', fold_owed_at = now() where id = $1", v2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env2.Deps.Requests.Fold(ctx, v2.ID); err != nil {
		t.Fatal(err)
	}
	got3, err := env2.Deps.Requests.Get(ctx, repo, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got3.State != requests.Folded || got3.MergedSha == nil || *got3.MergedSha != fold2 {
		t.Fatalf("shadow mirror stayed %s (sha=%v) after PENDING+MissingSource, want FOLDED %s", got3.State, got3.MergedSha, fold2)
	}
	// Same when the mirror is already held (java_ended_at set) and state was PENDING.
	must(t, s2, shadow.NameStateChanged, state("j2", "RELEASED", t0.Add(time.Minute), "ticket/qits-j2"))
	if _, err := env2.Deps.DB.Exec(ctx, "update release_request set state = 'PENDING', fold_owed_at = now() where id = $1", v2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env2.Deps.Requests.Fold(ctx, v2.ID); err != nil {
		t.Fatal(err)
	}
	got4, err := env2.Deps.Requests.Get(ctx, repo, v2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got4.State != requests.Folded || got4.MergedSha == nil || *got4.MergedSha != fold2 {
		t.Fatalf("held shadow mirror stayed %s (sha=%v) after PENDING, want FOLDED %s", got4.State, got4.MergedSha, fold2)
	}
}

// A refused withdraw of a held mirror is kept as the pair's detail.
func TestARefusedSettleIsRecorded(t *testing.T) {
	env, s := setup(t)
	v := held(t, env, s, "j1", "RELEASED", t0)
	verdictOn(t, env, v, shadow.Green, time.Second)
	refusing := &shadow.Service{DB: env.Deps.DB, Requests: refuser{Requests: env.Deps.Requests}, Log: env.Deps.Log}
	settle(t, refusing)
	if p := pair(t, s, "j1"); !strings.Contains(text(p.Detail), "withdraw: ") {
		t.Fatalf("%+v", p)
	}
	failing := &shadow.Service{DB: env.Deps.DB, Requests: refuser{Requests: env.Deps.Requests, err: errors.New("down")}, Log: env.Deps.Log}
	settle(t, failing)
}

type refuser struct {
	shadow.Requests
	err error
}

func (r refuser) Withdraw(context.Context, string, string, string, requests.Caller) (requests.View, error) {
	if r.err != nil {
		return requests.View{}, r.err
	}
	return requests.View{}, &requests.Problem{Status: http.StatusConflict, Message: "no"}
}
