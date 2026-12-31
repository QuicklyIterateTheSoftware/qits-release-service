package requests_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

type fakeTokenSource struct {
	mu           sync.Mutex
	commissioned []tokenCall
	deleted      []string
	err          error
}

type tokenCall struct {
	kind      string
	contextID string
	claims    map[string]string
	gitRefs   []string
	expiresIn time.Duration
}

func (f *fakeTokenSource) Commission(_ context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commissioned = append(f.commissioned, tokenCall{
		kind: kind, contextID: contextID, claims: claims, gitRefs: gitRefs, expiresIn: expiresIn,
	})
	if f.err != nil {
		return idptokens.Issued{}, f.err
	}
	return idptokens.Issued{TokenID: "tok-id-1", Token: "qits_tok_cirun_changelog", Subject: "ci-run"}, nil
}

func (f *fakeTokenSource) Delete(_ context.Context, tokenID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, tokenID)
	return true
}

type fakeTicketReader struct {
	items map[string]string
	err   error
}

func (f fakeTicketReader) WorkItem(_ context.Context, qualifiedID string) (projects.WorkItem, error) {
	if f.err != nil {
		return projects.WorkItem{}, f.err
	}
	title, ok := f.items[qualifiedID]
	if !ok {
		return projects.WorkItem{}, projects.ErrNotFound
	}
	return projects.WorkItem{QualifiedID: qualifiedID, Title: title}, nil
}

type uploadedChangelog struct {
	path     string
	auth     string
	ctype    string
	headers  http.Header
	markdown string
}

type fakeChangelogRegistry struct {
	srv     *httptest.Server
	mu      sync.Mutex
	status  int
	uploads []uploadedChangelog
	onPut   func()
}

func newFakeChangelogRegistry(t *testing.T) *fakeChangelogRegistry {
	t.Helper()
	r := &fakeChangelogRegistry{status: http.StatusCreated}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, _ := io.ReadAll(req.Body)
		md := unpackChangelog(t, raw)
		r.mu.Lock()
		st := r.status
		cb := r.onPut
		r.uploads = append(r.uploads, uploadedChangelog{
			path:     req.URL.EscapedPath(),
			auth:     req.Header.Get("Authorization"),
			ctype:    req.Header.Get("Content-Type"),
			headers:  req.Header.Clone(),
			markdown: md,
		})
		r.mu.Unlock()
		if cb != nil {
			cb()
		}
		w.WriteHeader(st)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func unpackChangelog(t *testing.T, tgz []byte) string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(tgz))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("tar next: %v", err)
	}
	if hdr.Name != "CHANGELOG.md" {
		t.Fatalf("entry name = %q, want CHANGELOG.md", hdr.Name)
	}
	b, err := io.ReadAll(tr)
	if err != nil {
		t.Fatalf("tar read: %v", err)
	}
	return string(b)
}

func wireChangelogPublisher(t *testing.T, s *requests.Service, reg *fakeChangelogRegistry, tok *fakeTokenSource, tickets requests.TicketReader) {
	t.Helper()
	cl := changelogs.New(reg.srv.URL, testkit.Tokens("service-token"))
	cl.Sleep = func(context.Context, time.Duration) error { return nil }
	s.ChangelogPublisher = &requests.RegistryChangelogPublisher{
		Store:   cl,
		Tokens:  tok,
		Tickets: tickets,
		Domain:  "example.test",
		Log:     slog.Default(),
	}
}

// A zero-artifact first release generates and publishes CHANGELOG.md using a
// short-lived ci-run token (revoked via defer Delete) and enriches ticket
// titles from qits-projects before finalizing to main.
func TestChangelogPublishedForZeroArtifactFirstRelease(t *testing.T) {
	_, s, gh := releasing(t)
	reg := newFakeChangelogRegistry(t)
	tok := &fakeTokenSource{}
	tickets := fakeTicketReader{items: map[string]string{"qits-6109": "Restore changelogs"}}
	wireChangelogPublisher(t, s, reg, tok, tickets)

	gh.PushMessage(repo, "ticket/qits-6109", "feat(qits-6109): publish release notes", "changelog.go")
	v := open(t, s, "ticket/qits-6109").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)

	got := get(t, s, v.ID)
	if got.State != requests.Finalized || got.Version == nil {
		t.Fatalf("state=%s version=%v detail=%s", got.State, got.Version, text(got.Detail))
	}
	if len(reg.uploads) != 1 {
		t.Fatalf("got %d changelog uploads, want 1", len(reg.uploads))
	}
	up := reg.uploads[0]
	wantPath := "/artifacts/docs/docs/@changelog/qits-ci-service/-/" + *got.Version
	if up.path != wantPath || up.auth != "Bearer qits_tok_cirun_changelog" || up.ctype != "application/gzip" {
		t.Fatalf("upload path=%q auth=%q ctype=%q", up.path, up.auth, up.ctype)
	}
	if up.headers.Get("X-Artifacts-Meta-git.commit.hash") != text(got.ReleasedSha) ||
		up.headers.Get("X-Artifacts-Meta-git.repository.name") != "qits-ci-service" ||
		up.headers.Get("X-Artifacts-Meta-qits.project.slug") != "qits" ||
		up.headers.Get("X-Artifacts-Meta-release.request.id") != got.ID ||
		up.headers.Get("X-Artifacts-Meta-release.request.qualified-id") != got.QualifiedID {
		t.Fatalf("unexpected headers: %+v", up.headers)
	}
	for _, want := range []string{
		"# qits-ci-service " + *got.Version,
		"## Features",
		"feat(qits-6109): publish release notes",
		"## Tickets",
		"[`qits-6109`](https://qits.example.test/projects/qits/work/detail/qits-6109) — Restore changelogs",
		"associated tickets: `qits-6109`",
	} {
		if !strings.Contains(up.markdown, want) {
			t.Errorf("missing %q in markdown:\n%s", want, up.markdown)
		}
	}
	if len(tok.commissioned) != 1 {
		t.Fatalf("commissioned %d tokens, want 1", len(tok.commissioned))
	}
	tc := tok.commissioned[0]
	if tc.kind != "ci-run" || tc.contextID != "rel-"+got.QualifiedID+"-changelog-"+*got.Version ||
		tc.claims["project"] != "p1" || tc.claims["repository"] != repo ||
		len(tc.gitRefs) != 0 || tc.expiresIn != 5*time.Minute {
		t.Fatalf("unexpected commission call: %+v", tc)
	}
	if !slices.Equal(tok.deleted, []string{"tok-id-1"}) {
		t.Fatalf("token was not revoked via defer Delete: %v", tok.deleted)
	}
}

// An android-app release (APK artifact) does NOT publish a changelog while
// artifact publishing is pending or failed, publishes CHANGELOG.md once
// artifact publishing passes, and publishes strictly BEFORE SoftwareRelease
// fires.
func TestChangelogPublishedForAndroidAppBeforeSoftwareRelease(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "archetype: android-app\nartifacts:\n  - { type: apk, name: qits-landing-kotlinapp }\n")
	reg := newFakeChangelogRegistry(t)
	tok := &fakeTokenSource{}
	wireChangelogPublisher(t, s, reg, tok, nil)

	softwareEventsAtChangelogPut := -1
	reg.onPut = func() {
		softwareEventsAtChangelogPut = len(env.Bus.Of(events.NameSoftwareRelease))
	}

	gh.PushMessage(repo, "ticket/qits-77", "feat(qits-77): show release notes in update prompt", "UpdateDialog.kt")
	v := open(t, s, "ticket/qits-77").Request
	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)

	// Artifact publish is still pending (PublishOwed): no changelog yet.
	if len(reg.uploads) != 0 {
		t.Fatalf("changelog published while artifact publish pending: %d", len(reg.uploads))
	}

	// Failed artifact publish must NOT pollute @changelog.
	s.Publish = publishing{state: requests.PhaseFailed, detail: "apk signing failed"}
	forceDue(t, s, v.ID)
	pass(t, s)
	if len(reg.uploads) != 0 {
		t.Fatalf("changelog published after failed artifact publish: %d", len(reg.uploads))
	}

	// Once artifact publish passes, changelog publishes BEFORE SoftwareRelease.
	got := get(t, s, v.ID)
	s.Publish = publishing{
		state:  requests.PhasePassed,
		detail: "published apk",
		published: []publish.Published{
			{ID: "a1", Type: "apk", Name: "qits-landing-kotlinapp", Version: got.Release.Version, Outcome: publish.OutcomePublished},
		},
	}
	forceDue(t, s, v.ID)
	pass(t, s)

	if len(reg.uploads) != 1 {
		t.Fatalf("expected 1 changelog upload, got %d", len(reg.uploads))
	}
	if softwareEventsAtChangelogPut != 0 {
		t.Fatalf("SoftwareRelease fired before changelog was published (%d events already sent)", softwareEventsAtChangelogPut)
	}
	if sw := env.Bus.Of(events.NameSoftwareRelease); len(sw) != 1 {
		t.Fatalf("expected 1 SoftwareRelease after changelog publish, got %d", len(sw))
	}
	if got = get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("state=%s, want FINALIZED", got.State)
	}
}

// Subsequent releases read commits since the previous tag, include report
// highlights with deltas from release_report / GetReleasedNumbers, and degrade
// gracefully when qits-projects is unreachable.
func TestChangelogSubsequentReleaseReportHighlightsAndProjectsDown(t *testing.T) {
	_, s, gh := releasing(t)
	reg := newFakeChangelogRegistry(t)
	tok := &fakeTokenSource{}
	// Simulate qits-projects being down: tickets should still render cleanly without titles.
	wireChangelogPublisher(t, s, reg, tok, fakeTicketReader{err: errors.New("projects unreachable")})

	// Release 1 (with step report).
	gh.PushMessage(repo, "ticket/qits-1", "feat(qits-1): initial feature", "a.go")
	v1 := open(t, s, "ticket/qits-1").Request
	if _, err := s.DB.Exec(ctx, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, payload, bytes)
		values ($1, 1, $2, now(), 40, 0, 0, 100, 500, 400, '{}', 0)`, v1.ID, *v1.MergedSha); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v1, requests.VerdictGreen, "")
	evaluate(t, s, v1)
	r1 := get(t, s, v1.ID)
	if r1.State != requests.Finalized || r1.Version == nil {
		t.Fatalf("r1: %s %v", r1.State, r1.Version)
	}

	// Ensure distinct timestamp for Release 2.
	t2 := time.Now().UTC().Add(2 * time.Second)
	s.Clock = func() time.Time { return t2 }

	// Release 2 (with updated step report).
	gh.PushMessage(repo, "ticket/qits-2", "fix(qits-2): fix edge case", "b.go")
	v2 := open(t, s, "ticket/qits-2").Request
	if _, err := s.DB.Exec(ctx, `insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, lines, covered, payload, bytes)
		values ($1, 2, $2, now(), 45, 0, 1, 120, 500, 410, '{}', 0)`, v2.ID, *v2.MergedSha); err != nil {
		t.Fatal(err)
	}
	verdict(t, s, v2, requests.VerdictGreen, "")
	evaluate(t, s, v2)
	r2 := get(t, s, v2.ID)
	if r2.State != requests.Finalized || r2.Version == nil {
		t.Fatalf("r2: %s %v", r2.State, r2.Version)
	}

	if len(reg.uploads) != 2 {
		t.Fatalf("expected 2 uploads, got %d", len(reg.uploads))
	}
	md2 := reg.uploads[1].markdown
	// Release 2 must include qits-2 fix, NOT qits-1 feature from Release 1.
	if !strings.Contains(md2, "fix(qits-2): fix edge case") {
		t.Errorf("r2 missing fix:\n%s", md2)
	}
	if strings.Contains(md2, "feat(qits-1): initial feature") {
		t.Errorf("r2 leaked commit from r1:\n%s", md2)
	}
	// Report highlights must include deltas vs r1.
	if !strings.Contains(md2, "## Report highlights") ||
		!strings.Contains(md2, "- Tests: 45 (1 skipped) (+5 vs "+*r1.Version+")") ||
		!strings.Contains(md2, "- Line coverage: 82.0% (410/500) (+2.0% vs "+*r1.Version+")") {
		t.Errorf("r2 missing report highlights with deltas:\n%s", md2)
	}
	// Projects unreachable degrades gracefully to ID link without title.
	if !strings.Contains(md2, "- [`qits-2`](https://qits.example.test/projects/qits/work/detail/qits-2)\n") {
		t.Errorf("r2 did not degrade gracefully without ticket title:\n%s", md2)
	}
}

// Transient 5xx errors hold the release in StagePublishing with DueAt set and
// do not fire SoftwareRelease; a retry receiving 409 Conflict succeeds
// idempotently and finalizes.
func TestChangelogTransientRetryAnd409Idempotency(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: go, name: qits-ci-service }\n")
	reg := newFakeChangelogRegistry(t)
	reg.status = http.StatusServiceUnavailable
	tok := &fakeTokenSource{}
	wireChangelogPublisher(t, s, reg, tok, nil)

	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	s.Publish = publishing{
		state:  requests.PhasePassed,
		detail: "published",
		published: []publish.Published{
			{ID: "a1", Type: "go", Name: "qits-ci-service", Version: got.Release.Version, Outcome: publish.OutcomePublished},
		},
	}
	forceDue(t, s, v.ID)
	pass(t, s)

	// Held in StagePublishing with DueAt in the future; SoftwareRelease NOT fired yet.
	got = get(t, s, v.ID)
	var dueAt *time.Time
	if err := s.DB.QueryRow(ctx, `select due_at from release_release where request_id = $1`, v.ID).Scan(&dueAt); err != nil {
		t.Fatal(err)
	}
	if got.State != requests.Released || got.Release.Stage != requests.StagePublishing || dueAt == nil || !dueAt.After(time.Now().UTC()) {
		t.Fatalf("expected held in StagePublishing with future DueAt, got state=%s rel=%+v dueAt=%v", got.State, got.Release, dueAt)
	}
	if len(env.Bus.Of(events.NameSoftwareRelease)) != 0 {
		t.Fatalf("SoftwareRelease fired despite transient changelog failure")
	}
	// Token must have been revoked even on failure.
	if len(tok.deleted) != 1 {
		t.Fatalf("expected token deleted on failed attempt, got %v", tok.deleted)
	}

	// On retry, registry answers 409 Conflict (already published) -> treated as success.
	reg.mu.Lock()
	reg.status = http.StatusConflict
	reg.mu.Unlock()
	forceDue(t, s, v.ID)
	pass(t, s)

	got = get(t, s, v.ID)
	if got.State != requests.Finalized {
		t.Fatalf("expected FINALIZED after 409 idempotent retry, got %s %+v", got.State, got.Release)
	}
	if len(env.Bus.Of(events.NameSoftwareRelease)) != 1 {
		t.Fatalf("expected SoftwareRelease after changelog succeeded")
	}
}

// Permanent non-409 4xx refusals log at ERROR and do not wedge main finalization.
func TestChangelogPermanent4xxLogsErrorWithoutWedging(t *testing.T) {
	_, s, gh := releasing(t)
	var logBuf bytes.Buffer
	s.Log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError}))
	reg := newFakeChangelogRegistry(t)
	reg.status = http.StatusForbidden
	tok := &fakeTokenSource{}
	wireChangelogPublisher(t, s, reg, tok, nil)

	v := toReady(t, s, gh)
	got := get(t, s, v.ID)
	if got.State != requests.Finalized {
		t.Fatalf("permanent 403 wedged finalization: state=%s rel=%+v", got.State, got.Release)
	}
	if !strings.Contains(logBuf.String(), "level=ERROR") || !strings.Contains(logBuf.String(), "changelog was refused") {
		t.Fatalf("expected ERROR log for permanent 4xx, got: %q", logBuf.String())
	}
}
